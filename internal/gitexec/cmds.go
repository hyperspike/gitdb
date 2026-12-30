package gitexec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Ref is one ref and the object it points at, as hex.
type Ref struct {
	Name, OID string
}

// RefUpdate is one command of an update-ref transaction. An empty Old means the ref must not
// exist; an empty New deletes it.
type RefUpdate struct {
	Name, Old, New string
}

// Quarantine directs object writes to Dir while reading existing objects from Alternates
// (design §5.1 step 4).
type Quarantine struct {
	Dir        string
	Alternates []string
}

func (q *Quarantine) env() []string {
	if q == nil {
		return nil
	}
	env := []string{"GIT_OBJECT_DIRECTORY=" + q.Dir}
	if len(q.Alternates) > 0 {
		env = append(env, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+strings.Join(q.Alternates, ":"))
	}
	return env
}

// Init creates a bare reftable repo at dir.
func (r *Runner) Init(ctx context.Context, dir, objectFormat string) error {
	return r.Run(ctx, Cmd{Args: []string{"init", "-q", "--bare", "--ref-format=reftable", "--initial-branch=main", "--object-format=" + objectFormat, dir}})
}

// Head returns the ref HEAD points to, e.g. "refs/heads/main".
func (r *Runner) Head(ctx context.Context, repo string) (string, error) {
	out, err := r.Output(ctx, Cmd{Dir: repo, Args: []string{"symbolic-ref", "HEAD"}})
	return strings.TrimSpace(string(out)), err
}

// SetHead points HEAD at ref, which need not exist yet.
func (r *Runner) SetHead(ctx context.Context, repo, ref string) error {
	return r.Run(ctx, Cmd{Dir: repo, Args: []string{"symbolic-ref", "HEAD", ref}})
}

// Env returns the environment that points git at the quarantine.
func (q *Quarantine) Env() []string { return q.env() }

// ConfigSet sets a repo config key.
func (r *Runner) ConfigSet(ctx context.Context, repo, key, value string) error {
	return r.Run(ctx, Cmd{Dir: repo, Args: []string{"config", key, value}})
}

// ConfigGet reads a config key as git sees it from repo (with origin when showOrigin).
func (r *Runner) ConfigGet(ctx context.Context, repo, key string, showOrigin bool) (string, error) {
	args := []string{"config"}
	if showOrigin {
		args = append(args, "--show-origin")
	}
	out, err := r.Output(ctx, Cmd{Dir: repo, Args: append(args, "--get", key)})
	return strings.TrimSpace(string(out)), err
}

// IndexPack reads a pack from in into the quarantine with --strict --fix-thin and returns
// the pack's checksum (the name index-pack gives it).
func (r *Runner) IndexPack(ctx context.Context, repo string, q *Quarantine, in io.Reader, maxInput int64) (string, error) {
	args := []string{"index-pack", "--strict", "--fix-thin", "--stdin"}
	if maxInput > 0 {
		args = append(args, "--max-input-size="+strconv.FormatInt(maxInput, 10))
	}
	out, err := r.Output(ctx, Cmd{Dir: repo, Env: q.env(), Args: args, Stdin: in, Class: Bulk})
	if err != nil {
		return "", err
	}
	// "pack\t<hash>\n" (or "keep\t<hash>\n").
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return "", fmt.Errorf("gitexec: unexpected index-pack output %q", out)
	}
	return f[1], nil
}

// CheckConnectivity verifies every object reachable from tips exists, stopping at objects
// reachable from the repo's existing refs. It is git receive-pack's own check (design §5.1).
func (r *Runner) CheckConnectivity(ctx context.Context, repo string, q *Quarantine, tips []string) error {
	if len(tips) == 0 {
		return nil
	}
	in := strings.Join(tips, "\n") + "\n"
	return r.Run(ctx, Cmd{Dir: repo, Env: q.env(), Class: Bulk, Stdin: strings.NewReader(in),
		Args: []string{"rev-list", "--objects", "--stdin", "--not", "--all", "--alternate-refs", "--quiet"}})
}

// UpdateRefs applies updates in one transaction (start/prepare/commit). With reftable this is
// atomic: either every ref moves or none does.
func (r *Runner) UpdateRefs(ctx context.Context, repo string, updates []RefUpdate, zero string) error {
	var b strings.Builder
	b.WriteString("start\n")
	for _, u := range updates {
		switch {
		case u.New == "" || u.New == zero:
			fmt.Fprintf(&b, "delete %s %s\n", u.Name, orZero(u.Old, zero))
		case u.Old == "" || u.Old == zero:
			fmt.Fprintf(&b, "create %s %s\n", u.Name, u.New)
		default:
			fmt.Fprintf(&b, "update %s %s %s\n", u.Name, u.New, u.Old)
		}
	}
	b.WriteString("prepare\ncommit\n")
	return r.Run(ctx, Cmd{Dir: repo, Stdin: strings.NewReader(b.String()), Args: []string{"update-ref", "--stdin"}})
}

func orZero(s, zero string) string {
	if s == "" {
		return zero
	}
	return s
}

// ForEachRef lists every ref.
func (r *Runner) ForEachRef(ctx context.Context, repo string) ([]Ref, error) {
	out, err := r.Output(ctx, Cmd{Dir: repo, Args: []string{"for-each-ref", "--format=%(objectname) %(refname)"}})
	if err != nil {
		return nil, err
	}
	var refs []Ref
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		oid, name, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			return nil, fmt.Errorf("gitexec: unexpected for-each-ref line %q", sc.Text())
		}
		refs = append(refs, Ref{Name: name, OID: oid})
	}
	return refs, sc.Err()
}

// Missing returns which of oids the repo (or the quarantine) doesn't have.
func (r *Runner) Missing(ctx context.Context, repo string, q *Quarantine, oids []string) ([]string, error) {
	if len(oids) == 0 {
		return nil, nil
	}
	out, err := r.Output(ctx, Cmd{Dir: repo, Env: q.env(), Stdin: strings.NewReader(strings.Join(oids, "\n") + "\n"),
		Args: []string{"cat-file", "--batch-check=%(objectname)"}})
	if err != nil {
		return nil, err
	}
	var missing []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if oid, ok := strings.CutSuffix(sc.Text(), " missing"); ok {
			missing = append(missing, oid)
		}
	}
	return missing, sc.Err()
}

// UploadPack runs git upload-pack --stateless-rpc for one HTTP request (design §6). With
// advertise it writes the ref advertisement (v0) or capabilities (v2) instead.
func (r *Runner) UploadPack(ctx context.Context, repo, gitProtocol string, advertise bool, in io.Reader, out io.Writer) error {
	args := []string{"upload-pack", "--stateless-rpc", "--strict"}
	if advertise {
		args = append(args, "--advertise-refs")
	}
	var env []string
	if gitProtocol != "" {
		env = append(env, "GIT_PROTOCOL="+gitProtocol)
	}
	return r.Run(ctx, Cmd{Dir: repo, Env: env, Stdin: in, Stdout: out, Class: Bulk, Config: uploadFilters, Args: append(args, ".")})
}

// uploadFilters let a client make a partial clone (Hagane's repo-mount design, B1):
// blob:none, blob:limit and tree:<depth>. The rest stay off: sparse:oid makes the server
// read a sparse-checkout file from the repo and match every path in it, and combine would
// let a client ask for one through it. A client asking for one of those gets git's own
// refusal.
var uploadFilters = [][2]string{
	{"uploadpack.allowFilter", "true"},
	{"uploadpackfilter.allow", "false"},
	{"uploadpackfilter.blob:none.allow", "true"},
	{"uploadpackfilter.blob:limit.allow", "true"},
	{"uploadpackfilter.tree.allow", "true"},
}

// StatefulUploadPack runs one git upload-pack for a whole SSH session (M3.S1): the ref
// advertisement and every negotiation round on one connection, as sshd would run it. It serves
// protocol v0 (and v1) only; the caller splits v2 into stateless exchanges.
func (r *Runner) StatefulUploadPack(ctx context.Context, repo, gitProtocol string, in io.Reader, out io.Writer) error {
	var env []string
	if gitProtocol != "" {
		env = append(env, "GIT_PROTOCOL="+gitProtocol)
	}
	return r.Run(ctx, Cmd{Dir: repo, Env: env, Stdin: in, Stdout: out, Class: Bulk, Config: uploadFilters, Args: []string{"upload-pack", "--strict", "."}})
}

// InternalUploadPack serves a node-to-node fetch (design §7): upload-pack v0 with
// uploadpack.allowAnySHA1InWant, so a healing node can ask for the exact tips PostgreSQL names
// even when they are no longer (or not yet) this node's ref tips. Client reads never get this:
// repos keep it off so promoted but uncommitted objects can't be fetched (F5).
func (r *Runner) InternalUploadPack(ctx context.Context, repo string, in io.Reader, out io.Writer) error {
	return r.Run(ctx, Cmd{Dir: repo, Stdin: in, Stdout: out, Class: Bulk,
		Args: []string{"-c", "uploadpack.allowAnySHA1InWant=true", "upload-pack", "--stateless-rpc", "--strict", "."}})
}

// IsExit reports whether err is a git process that exited with code.
func IsExit(err error, code int) bool {
	var e *Error
	return errors.As(err, &e) && e.ExitCode == code
}

// UnreachableWant returns a want that upload-pack must refuse, or "" if every one is allowed:
// a commit reachable from some ref passes; anything else (an object that isn't a commit, a
// missing object, or a commit no ref reaches) does not. This is upload-pack's own rule for
// v0 with uploadpack.allowReachableSHA1InWant, which protocol v2 doesn't apply (design §6).
// Callers pass only the wants that aren't ref tips.
func (r *Runner) UnreachableWant(ctx context.Context, repo string, oids []string) (string, error) {
	if len(oids) == 0 {
		return "", nil
	}
	out, err := r.Output(ctx, Cmd{Dir: repo, Stdin: strings.NewReader(strings.Join(oids, "\n") + "\n"),
		Args: []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"}})
	if err != nil {
		return "", err
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		oid, typ, _ := strings.Cut(sc.Text(), " ")
		if typ != "commit" {
			return oid, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	for start := 0; start < len(oids); start += 1000 {
		chunk := oids[start:min(start+1000, len(oids))]
		args := append(append([]string{"rev-list", "--max-count=1"}, chunk...), "--not", "--all")
		out, err := r.Output(ctx, Cmd{Dir: repo, Args: args})
		if err != nil {
			return "", err
		}
		if s := strings.TrimSpace(string(out)); s != "" {
			return s, nil
		}
	}
	return "", nil
}

// UnreachableObject is UnreachableWant for a fetch, where a partial clone asks for the blobs
// and trees it left out by id (Hagane's repo-mount design, B1). A want of any type passes
// when some ref reaches it; a missing object, or one no ref reaches, does not. Commits go
// through UnreachableWant. Other objects are looked for first in the trees of heads (a lazy
// fetch usually wants a file at a branch tip), then in everything the refs reach, walked
// with the reachability bitmaps; each walk stops at the last want it finds.
func (r *Runner) UnreachableObject(ctx context.Context, repo string, oids, heads []string) (string, error) {
	if len(oids) == 0 {
		return "", nil
	}
	out, err := r.Output(ctx, Cmd{Dir: repo, Stdin: strings.NewReader(strings.Join(oids, "\n") + "\n"),
		Args: []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"}})
	if err != nil {
		return "", err
	}
	var commits []string
	pending := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		oid, typ, _ := strings.Cut(sc.Text(), " ")
		switch typ {
		case "commit":
			commits = append(commits, oid)
		case "tree", "blob", "tag":
			pending[oid] = true
		default: // "missing", or an id git didn't take
			return oid, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if bad, err := r.UnreachableWant(ctx, repo, commits); err != nil || bad != "" {
		return bad, err
	}
	if len(pending) == 0 {
		return "", nil
	}
	if len(heads) > 0 {
		if err := r.findObjects(ctx, repo, pending, strings.NewReader(strings.Join(heads, "\n")+"\n"),
			"rev-list", "--objects", "--no-object-names", "--no-walk", "--stdin"); err != nil {
			return "", err
		}
	}
	if len(pending) > 0 {
		if err := r.findObjects(ctx, repo, pending, nil,
			"rev-list", "--objects", "--no-object-names", "--use-bitmap-index", "--all"); err != nil {
			return "", err
		}
	}
	for oid := range pending {
		return oid, nil
	}
	return "", nil
}

// findObjects runs a git command that lists object ids, one a line, and deletes each it
// lists from pending, stopping git once pending is empty.
func (r *Runner) findObjects(ctx context.Context, repo string, pending map[string]bool, stdin io.Reader, args ...string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := r.Run(ctx, Cmd{Dir: repo, Stdin: stdin, Stdout: pw, Args: args})
		pw.CloseWithError(err)
		done <- err
	}()
	sc := bufio.NewScanner(pr)
	for sc.Scan() && len(pending) > 0 {
		delete(pending, sc.Text())
	}
	scanErr := sc.Err()
	stopped := len(pending) == 0
	cancel()
	_ = pr.Close() // so git, if it is still writing, gets EPIPE rather than blocking
	err := <-done
	if stopped {
		return nil // every want was found; git's exit after the cancel doesn't matter
	}
	if err != nil {
		return err
	}
	return scanErr
}

// IsAncestor reports whether old is an ancestor of new (a fast-forward), reading objects from
// the quarantine and the repo: git merge-base --is-ancestor (design §11.3).
func (r *Runner) IsAncestor(ctx context.Context, repo string, q *Quarantine, oldOID, newOID string) (bool, error) {
	err := r.Run(ctx, Cmd{Dir: repo, Env: q.env(), Args: []string{"merge-base", "--is-ancestor", oldOID, newOID}})
	switch {
	case err == nil:
		return true, nil
	case IsExit(err, 1):
		return false, nil
	}
	return false, err
}
