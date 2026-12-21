package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/keys"
)

// work is one call's scratch quarantine (M5.W1): git writes the objects it builds there and
// reads the repo's through an alternate, so the replica itself never changes, and close
// removes everything. Only the objects a write's pack carries ever reach a repo, through the
// push path's Prepare.
type work struct {
	s   *Server
	r   *repo
	tmp string
	q   *gitexec.Quarantine
	// copied are objects the write carries that the work didn't write: another repo's,
	// read through an alternate (UpdateRefs from a source repo, M6.P1).
	copied []string
}

func (s *Server) newWork(r *repo) (*work, error) {
	if s.cfg.ScratchDir == "" {
		return nil, status.Error(codes.Unimplemented, "writes are not enabled on this node")
	}
	tmp, err := os.MkdirTemp(s.cfg.ScratchDir, "w-")
	if err != nil {
		return nil, err
	}
	objs := filepath.Join(tmp, "objects")
	if err := os.MkdirAll(filepath.Join(objs, "pack"), 0o750); err != nil {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	return &work{s: s, r: r, tmp: tmp, q: &gitexec.Quarantine{Dir: objs, Alternates: []string{filepath.Join(r.dir, "objects")}}}, nil
}

func (w *work) close() { _ = os.RemoveAll(w.tmp) }

// git runs git against the quarantine; index uses the work's own index file.
func (w *work) git(ctx context.Context, stdin io.Reader, index bool, args ...string) ([]byte, error) {
	env := w.q.Env()
	if index {
		env = append(env, "GIT_INDEX_FILE="+filepath.Join(w.tmp, "index"))
	}
	return w.s.cfg.Git.Output(ctx, gitexec.Cmd{Dir: w.r.dir, Env: env, Stdin: stdin, Class: gitexec.Read, Args: args})
}

func (w *work) oid(ctx context.Context, stdin io.Reader, index bool, args ...string) (string, error) {
	out, err := w.git(ctx, stdin, index, args...)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(out))
	if !isOID(id) {
		return "", fmt.Errorf("gitapi: git %s printed %q, not an object id", args[0], id)
	}
	return id, nil
}

// newObjects lists the objects the write carries: every loose object in its quarantine, and
// the ones it copies.
func (w *work) newObjects() ([]string, error) {
	ids := append([]string(nil), w.copied...)
	err := filepath.WalkDir(w.q.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != w.q.Dir && len(d.Name()) != 2 {
				return filepath.SkipDir // pack/, info/
			}
			return nil
		}
		id := filepath.Base(filepath.Dir(path)) + d.Name()
		if isOID(id) {
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

// pack writes a pack of ids to out.
func (w *work) pack(ctx context.Context, ids []string, out io.Writer) error {
	return w.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: w.r.dir, Env: w.q.Env(), Class: gitexec.Read,
		Stdin: strings.NewReader(strings.Join(ids, "\n") + "\n"), Stdout: out, Args: []string{"pack-objects", "--stdout", "-q"}})
}

// ident is a signature as a commit header's value: "Name <email> 1700000000 +0000".
func ident(sig *gitv1.Signature, now time.Time) (string, error) {
	if sig == nil {
		return "", invalid("a signature is required")
	}
	for _, b := range [][]byte{sig.GetName(), sig.GetEmail()} {
		if bytes.ContainsAny(b, "<>\n\x00") {
			return "", invalid("signature names and emails can't contain <, >, newlines or NUL")
		}
	}
	if len(bytes.TrimSpace(sig.GetName())) == 0 {
		return "", invalid("signature name is empty")
	}
	when := now
	if sig.GetWhen() != nil {
		when = sig.GetWhen().AsTime()
	}
	tz := sig.GetTimezone()
	if tz == "" {
		tz = "+0000"
	}
	if len(tz) != 5 || (tz[0] != '+' && tz[0] != '-') {
		return "", invalid("timezone %q is not like +0200", tz)
	}
	if _, err := strconv.Atoi(tz[1:]); err != nil {
		return "", invalid("timezone %q is not like +0200", tz)
	}
	return fmt.Sprintf("%s <%s> %d %s", sig.GetName(), sig.GetEmail(), when.Unix(), tz), nil
}

// commit writes a commit object. author and committer are header values (ident).
func (w *work) commit(ctx context.Context, tree string, parents []string, author, committer string, msg []byte) (string, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "tree %s\n", tree)
	for _, p := range parents {
		fmt.Fprintf(&b, "parent %s\n", p)
	}
	fmt.Fprintf(&b, "author %s\ncommitter %s\n\n", author, committer)
	b.Write(msg)
	if len(msg) > 0 && msg[len(msg)-1] != '\n' {
		b.WriteByte('\n')
	}
	obj, err := w.signed(ctx, "commit", b.Bytes())
	if err != nil {
		return "", err
	}
	return w.oid(ctx, bytes.NewReader(obj), false, "hash-object", "-t", "commit", "-w", "--stdin")
}

// signed adds the server's signature to an object a write makes (M6.G1), signed with the
// repo's org's key or the instance key, in the SSH format: a commit gets a gpgsig header
// after its other headers, a tag the armored signature after its message, as git writes
// them. Without a Signer the object stays unsigned; when signing fails the write fails
// UNAVAILABLE, or with SigningBestEffort goes on unsigned.
func (w *work) signed(ctx context.Context, typ string, obj []byte) ([]byte, error) {
	s := w.s.cfg.Signer
	mode := w.r.signingMode
	if mode == "" && w.s.cfg.SigningBestEffort {
		mode = "best_effort"
	}
	if s == nil || mode == "off" {
		return obj, nil
	}
	var armored []byte
	var err error
	format := w.r.signingFormat
	if format == "" {
		format = w.s.cfg.SigningFormat
	}
	if format == "openpgp" {
		armored, _, err = keys.PGPSign(ctx, s, w.r.org, obj, time.Now())
	} else {
		armored, _, err = keys.SSHSign(ctx, s, w.r.org, obj)
	}
	if err != nil {
		if mode == "best_effort" {
			w.s.cfg.Log.WarnContext(ctx, "gitapi: writing unsigned", "repo", w.r.id, "org", w.r.org, "err", err)
			if w.s.cfg.OnUnsigned != nil {
				w.s.cfg.OnUnsigned()
			}
			return obj, nil
		}
		return nil, status.Errorf(codes.Unavailable, "signing is unavailable, retry: %v", err)
	}
	if typ == "tag" {
		return append(obj, armored...), nil
	}
	end := bytes.Index(obj, []byte("\n\n")) // the end of the headers
	if end < 0 {
		return nil, fmt.Errorf("gitapi: a commit without a blank line")
	}
	var b bytes.Buffer
	b.Write(obj[:end+1])
	b.WriteString("gpgsig ")
	b.Write(bytes.ReplaceAll(bytes.TrimSuffix(armored, []byte("\n")), []byte("\n"), []byte("\n ")))
	b.WriteByte('\n')
	b.Write(obj[end+1:])
	return b.Bytes(), nil
}

// rawCommit is what a replayed commit keeps: its author line, message, tree and parents.
type rawCommit struct {
	tree, author string
	parents      []string
	msg          []byte
}

func (w *work) readCommit(ctx context.Context, id string) (rawCommit, error) {
	out, err := w.git(ctx, nil, false, "cat-file", "commit", id)
	if err != nil {
		return rawCommit{}, err
	}
	var c rawCommit
	head, msg, _ := bytes.Cut(out, []byte("\n\n"))
	c.msg = msg
	for line := range bytes.SplitSeq(head, []byte("\n")) {
		k, v, _ := bytes.Cut(line, []byte(" "))
		switch string(k) {
		case "tree":
			c.tree = string(v)
		case "parent":
			c.parents = append(c.parents, string(v))
		case "author":
			c.author = string(v)
		}
	}
	return c, nil
}

// treeOf is a commit's tree.
func (w *work) treeOf(ctx context.Context, commit string) (string, error) {
	return w.oid(ctx, nil, false, "rev-parse", "--verify", "--end-of-options", commit+"^{tree}")
}

// merged is merge-tree's outcome: the merged tree (with conflict markers in conflicted
// files) and the conflicts, none when clean.
type merged struct {
	tree      string
	conflicts []*gitv1.Conflict
}

// mergeTree merges theirs into ours with merge-tree --write-tree; base overrides the merge
// base (for cherry-pick, revert and rebase steps). Unrelated histories are a precondition
// failure.
func (w *work) mergeTree(ctx context.Context, base, ours, theirs string) (merged, error) {
	args := []string{"merge-tree", "--write-tree", "-z"}
	if base != "" {
		args = append(args, "--merge-base="+base)
	}
	out, err := w.git(ctx, nil, false, append(args, "--end-of-options", ours, theirs)...)
	if err != nil && !gitexec.IsExit(err, 1) {
		if strings.Contains(err.Error(), "unrelated histories") {
			return merged{}, precondition("%s and %s have no common history", ours, theirs)
		}
		return merged{}, err
	}
	return parseMergeTree(out, err != nil)
}

// parseMergeTree parses merge-tree -z output: "<tree>\0", then when conflicted, entries
// "<mode> <oid> <stage>\t<path>\0", an empty field, and messages
// "<n>\0<path>\0...<type>\0<message>\0".
func parseMergeTree(out []byte, conflicted bool) (merged, error) {
	fields := bytes.Split(out, []byte{0})
	if len(fields) == 0 || !isOID(string(fields[0])) {
		return merged{}, fmt.Errorf("gitapi: unexpected merge-tree output %q", out[:min(len(out), 80)])
	}
	m := merged{tree: string(fields[0])}
	if !conflicted {
		return m, nil
	}
	byPath := map[string]*gitv1.Conflict{}
	var order []string
	i := 1
	for ; i < len(fields) && len(fields[i]) > 0; i++ {
		meta, path, ok := bytes.Cut(fields[i], []byte("\t"))
		f := strings.Fields(string(meta))
		if !ok || len(f) != 3 {
			return merged{}, fmt.Errorf("gitapi: bad merge-tree entry %q", fields[i])
		}
		mode, _ := strconv.ParseInt(f[0], 8, 32)
		side := &gitv1.ConflictSide{Id: f[1], Mode: int32(mode)}
		c := byPath[string(path)]
		if c == nil {
			c = &gitv1.Conflict{Path: path, Base: &gitv1.ConflictSide{}, Ours: &gitv1.ConflictSide{}, Theirs: &gitv1.ConflictSide{}}
			byPath[string(path)] = c
			order = append(order, string(path))
		}
		switch f[2] {
		case "1":
			c.Base = side
		case "2":
			c.Ours = side
		case "3":
			c.Theirs = side
		}
	}
	// Messages: attach each CONFLICT message to its paths.
	for i++; i < len(fields) && len(fields[i]) > 0; {
		n, err := strconv.Atoi(string(fields[i]))
		if err != nil || i+n+2 >= len(fields) {
			break
		}
		paths := fields[i+1 : i+1+n]
		typ, msg := string(fields[i+1+n]), fields[i+2+n]
		i += n + 3
		if !strings.HasPrefix(typ, "CONFLICT") {
			continue
		}
		for _, p := range paths {
			if c := byPath[string(p)]; c != nil {
				if c.Type == gitv1.Conflict_TYPE_UNSPECIFIED {
					c.Type = conflictType(typ, c)
				}
				c.Message = append(c.Message, bytes.TrimSpace(msg)...)
			}
		}
	}
	for _, p := range order {
		c := byPath[p]
		if c.Type == gitv1.Conflict_TYPE_UNSPECIFIED {
			c.Type = gitv1.Conflict_TYPE_OTHER
		}
		m.conflicts = append(m.conflicts, c)
	}
	return m, nil
}

func conflictType(typ string, c *gitv1.Conflict) gitv1.Conflict_Type {
	switch {
	case strings.Contains(typ, "(contents)") && c.GetBase().GetId() == "":
		return gitv1.Conflict_TYPE_ADD_ADD
	case strings.Contains(typ, "(contents)"):
		return gitv1.Conflict_TYPE_CONTENT
	case strings.Contains(typ, "add/add"):
		return gitv1.Conflict_TYPE_ADD_ADD
	case strings.Contains(typ, "binary"):
		return gitv1.Conflict_TYPE_BINARY
	case strings.Contains(typ, "modify/delete"):
		return gitv1.Conflict_TYPE_MODIFY_DELETE
	case strings.Contains(typ, "file/directory"), strings.Contains(typ, "directory/file"):
		return gitv1.Conflict_TYPE_FILE_DIRECTORY
	case strings.Contains(typ, "rename"):
		return gitv1.Conflict_TYPE_RENAME
	}
	return gitv1.Conflict_TYPE_OTHER
}

// maxHunks caps the hunks per conflict.
const maxHunks = 100

// hunks parses the conflict markers of a merged file: the regions between "<<<<<<<" and
// ">>>>>>>", with start_line counted in ours.
func hunks(data []byte) []*gitv1.ConflictHunk {
	var out []*gitv1.ConflictHunk
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	line := 0 // lines of ours so far
	var cur *gitv1.ConflictHunk
	state := 0 // 0 outside, 1 ours, 2 base (diff3), 3 theirs
	for sc.Scan() {
		t := sc.Bytes()
		switch {
		case state == 0 && bytes.HasPrefix(t, []byte("<<<<<<< ")) || state == 0 && string(t) == "<<<<<<<":
			cur, state = &gitv1.ConflictHunk{StartLine: int32(min(line+1, 1<<30))}, 1 //nolint:gosec // clamped
		case state == 1 && bytes.HasPrefix(t, []byte("|||||||")):
			state = 2
		case (state == 1 || state == 2) && string(t) == "=======":
			state = 3
		case state == 3 && (bytes.HasPrefix(t, []byte(">>>>>>> ")) || string(t) == ">>>>>>>"):
			if len(out) < maxHunks {
				out = append(out, cur)
			}
			state = 0
		case state == 1:
			cur.Ours = append(cur.Ours, bytes.Clone(t))
			line++
		case state == 3:
			cur.Theirs = append(cur.Theirs, bytes.Clone(t))
		case state == 0:
			line++
		}
	}
	return out
}
