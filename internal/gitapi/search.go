package gitapi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

// M6.R1: Grep, CheckAttributes and GetBundle.

const (
	// grepBudget bounds one Grep; what it found by then is answered, truncated.
	grepBudget = 10 * time.Second
	// grepLineMax cuts a matching line.
	grepLineMax = 1024
	// grepBatch is the matches per message.
	grepBatch = 100
)

// Grep implements gitv1.TreeServiceServer.
func (t treeServer) Grep(req *gitv1.GrepRequest, stream grpc.ServerStreamingServer[gitv1.GrepResponse]) error {
	limit := int(req.GetMaxMatches())
	switch {
	case limit < 0 || limit > 10000:
		return status.Error(codes.InvalidArgument, "max_matches is 0 to 10000")
	case limit == 0:
		limit = 1000
	}
	pat := req.GetPattern()
	switch {
	case len(pat) == 0:
		return status.Error(codes.InvalidArgument, "pattern is required")
	case len(pat) > 4096:
		return status.Error(codes.InvalidArgument, "pattern is over 4096 bytes")
	case bytes.ContainsAny(pat, "\x00\n"):
		return status.Error(codes.InvalidArgument, "pattern has a NUL or newline")
	}
	if err := checkPaths(req.GetPaths()); err != nil {
		return toStatus(err)
	}
	ctx, done, err := t.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	r, ids, err := t.s.commits(ctx, req.GetHeader(), []string{req.GetRevision()}, false)
	if err != nil {
		return err
	}
	commit := ids[0]
	args := []string{"--literal-pathspecs", "grep", "-z", "-n", "--column", "-I", "--no-color", "--no-textconv"}
	if req.GetFixedStrings() {
		args = append(args, "-F")
	} else {
		args = append(args, "-E")
	}
	if req.GetIgnoreCase() {
		args = append(args, "-i")
	}
	args = append(args, "-e", string(pat), commit, "--")
	for _, p := range req.GetPaths() {
		args = append(args, string(p))
	}

	gctx, cancel := context.WithTimeout(ctx, grepBudget)
	defer cancel()
	g := &grepParser{prefix: []byte(commit + ":"), limit: limit, stop: cancel}
	msg := &gitv1.GrepResponse{Header: r.header(), CommitId: commit}
	g.each = func(m *gitv1.GrepMatch) error {
		msg.Matches = append(msg.Matches, m)
		if len(msg.Matches) < grepBatch {
			return nil
		}
		err := stream.Send(msg)
		msg = &gitv1.GrepResponse{}
		return err
	}
	err = t.s.cfg.Git.Run(gctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: args, Stdout: g})
	switch {
	case g.err != nil:
		return toStatus(g.err)
	case g.full:
		msg.Truncated = true // we stopped git
	case err == nil, gitexec.IsExit(err, 1): // 1: no match
	case ctx.Err() == nil && gctx.Err() != nil:
		msg.Truncated = true // the time cap
	case gitexec.IsExit(err, 128) && strings.Contains(err.Error(), "fatal: -e option"):
		// git names the pattern so when it doesn't compile, whatever the regex library says.
		return status.Error(codes.InvalidArgument, "bad pattern")
	default:
		return toStatus(err)
	}
	if err := g.flush(); err != nil {
		return toStatus(err)
	}
	return stream.Send(msg)
}

// grepParser parses git grep -z -n --column output, "<rev>:<path>\0<line>\0<column>\0<text>\n",
// calling each per match up to limit, then stop.
type grepParser struct {
	prefix []byte
	limit  int
	n      int
	full   bool
	stop   func()
	each   func(*gitv1.GrepMatch) error
	buf    []byte
	err    error
}

func (g *grepParser) Write(p []byte) (int, error) {
	if g.full || g.err != nil {
		return len(p), nil // drain until git sees the cancel
	}
	g.buf = append(g.buf, p...)
	for {
		i := bytes.IndexByte(g.buf, '\n')
		if i < 0 {
			break
		}
		line := g.buf[:i]
		g.buf = g.buf[i+1:]
		if err := g.line(line); err != nil {
			g.err = err
			g.stop()
			return len(p), nil
		}
		if g.full {
			g.stop()
			return len(p), nil
		}
	}
	return len(p), nil
}

func (g *grepParser) line(b []byte) error {
	f := bytes.SplitN(b, []byte{0}, 4)
	if len(f) != 4 || !bytes.HasPrefix(f[0], g.prefix) {
		return errors.New("gitapi: git grep: unexpected output")
	}
	ln, err1 := strconv.ParseInt(string(f[1]), 10, 32)
	col, err2 := strconv.ParseInt(string(f[2]), 10, 32)
	if err := errors.Join(err1, err2); err != nil {
		return errors.New("gitapi: git grep: unexpected output")
	}
	m := &gitv1.GrepMatch{Path: bytes.Clone(f[0][len(g.prefix):]), LineNumber: int32(ln), Column: int32(col)}
	text := f[3]
	if len(text) > grepLineMax {
		text, m.LineTruncated = text[:grepLineMax], true
	}
	m.Line = bytes.Clone(text)
	if err := g.each(m); err != nil {
		return err
	}
	if g.n++; g.n >= g.limit {
		g.full = true
	}
	return nil
}

// flush is the end of output: a last line without its newline counts too.
func (g *grepParser) flush() error {
	if g.full || g.err != nil || len(bytes.TrimSpace(g.buf)) == 0 {
		return g.err
	}
	return g.line(g.buf)
}

// attrName is a gitattributes attribute name.
var attrName = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*$`)

// CheckAttributes implements gitv1.TreeServiceServer.
func (t treeServer) CheckAttributes(ctx context.Context, req *gitv1.CheckAttributesRequest) (*gitv1.CheckAttributesResponse, error) {
	paths, attrs := req.GetPaths(), req.GetAttributes()
	switch {
	case len(paths) == 0 || len(paths) > 1000:
		return nil, status.Error(codes.InvalidArgument, "give 1 to 1000 paths")
	case len(attrs) > 100:
		return nil, status.Error(codes.InvalidArgument, "at most 100 attributes")
	}
	for _, a := range attrs {
		if !attrName.MatchString(a) || len(a) > 256 {
			return nil, status.Errorf(codes.InvalidArgument, "bad attribute name %q", a)
		}
	}
	if err := checkPaths(paths); err != nil {
		return nil, toStatus(err)
	}
	ctx, done, err := t.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := t.s.commits(ctx, req.GetHeader(), []string{req.GetRevision()}, false)
	if err != nil {
		return nil, err
	}
	args := []string{"check-attr", "--source=" + ids[0], "-z", "--stdin"}
	if len(attrs) == 0 {
		args = append(args, "-a")
	} else {
		args = append(append(args, attrs...), "--")
	}
	var in bytes.Buffer
	for _, p := range paths {
		in.Write(p)
		in.WriteByte(0)
	}
	out, err := t.s.cfg.Git.Output(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: args, Stdin: &in})
	if err != nil {
		return nil, toStatus(err)
	}
	resp := &gitv1.CheckAttributesResponse{Header: r.header(), CommitId: ids[0]}
	f := bytes.Split(out, []byte{0})
	for i := 0; i+2 < len(f); i += 3 {
		if v := string(f[i+2]); v != "unspecified" {
			resp.Attributes = append(resp.Attributes, &gitv1.PathAttribute{Path: bytes.Clone(f[i]), Name: string(f[i+1]), Value: v})
		}
	}
	return resp, nil
}

// GetBundle implements gitv1.ArchiveServiceServer. The bundle is built into the archive
// cache under a key of its refs, read under the pin; its own header is checked against them
// after, so a ref that moved during the build can't leave a bundle under the wrong key.
func (a archiveServer) GetBundle(req *gitv1.GetBundleRequest, stream grpc.ServerStreamingServer[gitv1.GetBundleResponse]) error {
	prefixes := req.GetPrefixes()
	if len(prefixes) == 0 {
		prefixes = []string{"refs/heads/", "refs/tags/"}
	}
	if len(prefixes) > 100 {
		return status.Error(codes.InvalidArgument, "at most 100 prefixes")
	}
	for _, p := range prefixes {
		if !strings.HasPrefix(p, "refs/") || strings.ContainsAny(p, "\x00\n*?[\\") {
			return status.Errorf(codes.InvalidArgument, "bad prefix %q", p)
		}
	}
	if a.s.archives == nil {
		return status.Error(codes.Unimplemented, "bundles need the node's archive cache")
	}
	ctx, done, err := a.s.begin(stream.Context())
	if err != nil {
		return err
	}
	defer done()
	var heads []byte
	r, err := a.s.open(ctx, req.GetHeader(), func(r *repo) error {
		var err error
		heads, err = a.s.run(ctx, r, "", append([]string{"for-each-ref", "--format=%(objectname) %(refname)", "--end-of-options"}, prefixes...)...)
		return err
	})
	if err != nil {
		return err
	}
	refs := parseHeads(heads)
	if len(refs) == 0 {
		return status.Error(codes.FailedPrecondition, "no refs to bundle")
	}
	sum := sha256.Sum256(append([]byte(r.format+"\x00"), heads...))
	key := hex.EncodeToString(sum[:]) + ".bundle"
	f, ok := a.s.archives.get(key)
	if !ok {
		var names strings.Builder
		for _, ref := range refs {
			names.WriteString(ref.GetName() + "\n")
		}
		err := a.s.archives.put(key, func(w io.Writer) error {
			tmp, ok := w.(*os.File)
			if !ok {
				return errors.New("gitapi: bundle: the cache didn't give a file")
			}
			if err := a.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Stdout: w,
				Stdin: strings.NewReader(names.String()), Args: []string{"bundle", "create", "-q", "-", "--stdin"}}); err != nil {
				return err
			}
			got, err := bundleHeads(tmp.Name())
			if err != nil {
				return err
			}
			if !sameRefs(got, refs) {
				return status.Error(codes.Unavailable, "refs moved while bundling; retry")
			}
			return nil
		})
		if err != nil {
			return toStatus(err)
		}
		if f, ok = a.s.archives.get(key); !ok {
			return status.Error(codes.Unavailable, "bundle evicted as it was built; retry")
		}
	}
	defer func() { _ = f.Close() }()
	first := true
	cw := &chunker{w: func(p []byte) error {
		m := &gitv1.GetBundleResponse{Data: p}
		if first {
			m.Header, m.Refs, first = r.header(), refs, false
		}
		return stream.Send(m)
	}}
	if _, err := io.Copy(cw, f); err != nil {
		return toStatus(err)
	}
	return cw.flush()
}

// parseHeads parses "<oid> <refname>" lines.
func parseHeads(b []byte) []*gitv1.Ref {
	var refs []*gitv1.Ref
	for line := range strings.SplitSeq(string(b), "\n") {
		if oid, name, ok := strings.Cut(line, " "); ok && isOID(oid) {
			refs = append(refs, &gitv1.Ref{Name: name, Target: oid})
		}
	}
	return refs
}

// bundleHeads reads a bundle file's refs from its header: after the signature and any
// capabilities or prerequisites, "<oid> <refname>" lines up to a blank line.
func bundleHeads(path string) ([]*gitv1.Ref, error) {
	f, err := os.Open(path) // #nosec G304 -- the cache's own temp file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "# v") || !strings.HasSuffix(sc.Text(), " git bundle") {
		return nil, errors.New("gitapi: bundle: no signature")
	}
	var refs []*gitv1.Ref
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			return refs, nil
		case strings.HasPrefix(line, "@"), strings.HasPrefix(line, "-"):
		default:
			oid, name, ok := strings.Cut(line, " ")
			if !ok || !isOID(oid) {
				return nil, errors.New("gitapi: bundle: bad header line")
			}
			refs = append(refs, &gitv1.Ref{Name: name, Target: oid})
		}
	}
	return nil, errors.Join(sc.Err(), errors.New("gitapi: bundle: header doesn't end"))
}

func sameRefs(a, b []*gitv1.Ref) bool {
	if len(a) != len(b) {
		return false
	}
	m := make(map[string]string, len(a))
	for _, r := range a {
		m[r.GetName()] = r.GetTarget()
	}
	for _, r := range b {
		if t, ok := m[r.GetName()]; !ok || t != r.GetTarget() {
			return false
		}
	}
	return true
}
