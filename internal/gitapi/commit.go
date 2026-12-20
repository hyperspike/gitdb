package gitapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"golang.org/x/sync/errgroup"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

type commitServer struct {
	gitv1.UnimplementedCommitServiceServer
	s *Server
}

// commits resolves revs inside the pin and checks the raw ids after it.
func (s *Server) commits(ctx context.Context, h *gitv1.ReadHeader, revs []string, optional bool) (*repo, []string, error) {
	var res resolved
	r, err := s.open(ctx, h, func(r *repo) error {
		var err error
		res, err = s.resolveCommits(ctx, r, revs, optional)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if err := s.checkReachable(ctx, r, res.raw); err != nil {
		return nil, nil, toStatus(err)
	}
	return r, res.ids, nil
}

func (c commitServer) GetCommit(ctx context.Context, req *gitv1.GetCommitRequest) (*gitv1.GetCommitResponse, error) {
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := c.s.commits(ctx, req.GetHeader(), []string{req.GetRevision()}, false)
	if err != nil {
		return nil, err
	}
	cs, err := c.s.readCommits(ctx, r, ids)
	if err != nil {
		return nil, toStatus(err)
	}
	if len(cs) != 1 {
		return nil, status.Error(codes.NotFound, "commit not found")
	}
	return &gitv1.GetCommitResponse{Header: r.header(), Commit: cs[0]}, nil
}

func (c commitServer) GetCommits(ctx context.Context, req *gitv1.GetCommitsRequest) (*gitv1.GetCommitsResponse, error) {
	if len(req.GetRevisions()) > 1000 {
		return nil, status.Error(codes.InvalidArgument, "at most 1000 revisions")
	}
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := c.s.commits(ctx, req.GetHeader(), req.GetRevisions(), true)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, id := range ids {
		if id != "" {
			found = append(found, id)
		}
	}
	cs, err := c.s.readCommits(ctx, r, found)
	if err != nil {
		return nil, toStatus(err)
	}
	return &gitv1.GetCommitsResponse{Header: r.header(), Commits: cs}, nil
}

// walk is a resolved CommitFilter.
type walk struct {
	f       *gitv1.CommitFilter
	start   string
	exclude []string
}

// resolveWalk resolves a filter's revisions (or takes them from a page token).
func (s *Server) resolveWalk(ctx context.Context, h *gitv1.ReadHeader, f *gitv1.CommitFilter, tok *pageToken) (*repo, walk, error) {
	if f == nil {
		f = &gitv1.CommitFilter{}
	}
	if f.GetFollow() && len(f.GetPaths()) != 1 {
		return nil, walk{}, status.Error(codes.InvalidArgument, "follow needs exactly one path")
	}
	if err := checkPaths(f.GetPaths()); err != nil {
		return nil, walk{}, toStatus(err)
	}
	if bytes.IndexByte(f.GetAuthor(), 0) >= 0 {
		return nil, walk{}, status.Error(codes.InvalidArgument, "author has a NUL byte")
	}
	if tok != nil {
		if len(tok.IDs) != 1 {
			return nil, walk{}, status.Error(codes.InvalidArgument, "bad page token")
		}
		r, err := s.open(ctx, h, nil)
		if err != nil {
			return nil, walk{}, err
		}
		if err := s.checkReachable(ctx, r, append(append([]string(nil), tok.IDs...), tok.Exc...)); err != nil {
			return nil, walk{}, toStatus(err)
		}
		r.atToken(tok)
		return r, walk{f: f, start: tok.IDs[0], exclude: tok.Exc}, nil
	}
	revs := append([]string{f.GetRevision()}, f.GetExclude()...)
	r, ids, err := s.commits(ctx, h, revs, false)
	if err != nil {
		return nil, walk{}, err
	}
	return r, walk{f: f, start: ids[0], exclude: ids[1:]}, nil
}

// logArgs builds git log's arguments for a walk, which list ids only (--format=%H); extra
// options go before the revisions.
func (w walk) logArgs(order string, extra ...string) []string {
	args := append([]string{"--literal-pathspecs", "log", "--no-decorate", "--no-color", "--format=%H"}, extra...)
	switch order {
	case "topo":
		args = append(args, "--topo-order")
	case "", "date":
	}
	if w.f.GetFirstParent() {
		args = append(args, "--first-parent")
	}
	if w.f.GetNoMerges() {
		args = append(args, "--no-merges")
	}
	if a := w.f.GetAuthor(); len(a) > 0 {
		args = append(args, "--fixed-strings", "--author="+string(a))
	}
	if t := w.f.GetAfter(); t != nil {
		args = append(args, "--since="+strconv.FormatInt(t.GetSeconds(), 10))
	}
	if t := w.f.GetBefore(); t != nil {
		args = append(args, "--until="+strconv.FormatInt(t.GetSeconds(), 10))
	}
	if w.f.GetFollow() {
		args = append(args, "--follow")
	}
	args = append(args, "--end-of-options", w.start)
	for _, x := range w.exclude {
		args = append(args, "^"+x)
	}
	args = append(args, "--")
	for _, p := range w.f.GetPaths() {
		args = append(args, string(p))
	}
	return args
}

func (c commitServer) ListCommits(ctx context.Context, req *gitv1.ListCommitsRequest) (*gitv1.ListCommitsResponse, error) {
	if o := req.GetOrder(); o != "" && o != "date" && o != "topo" {
		return nil, status.Error(codes.InvalidArgument, `order must be "", "date" or "topo"`)
	}
	tok, err := decodeToken(req.GetPage().GetToken())
	if err != nil {
		return nil, toStatus(err)
	}
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, w, err := c.s.resolveWalk(ctx, req.GetHeader(), req.GetFilter(), tok)
	if err != nil {
		return nil, err
	}
	size, offset := pageSize(req.GetPage().GetSize()), 0
	if tok != nil {
		offset = tok.Offset
	}
	out, err := c.s.run(ctx, r, "", w.logArgs(req.GetOrder(), "--skip="+strconv.Itoa(offset), "--max-count="+strconv.Itoa(size+1))...)
	if err != nil {
		return nil, toStatus(err)
	}
	ids := strings.Fields(string(out))
	resp := &gitv1.ListCommitsResponse{Header: r.header()}
	if len(ids) > size {
		ids = ids[:size]
		resp.NextPageToken = pageToken{Gen: int64(r.gen), IDs: []string{w.start}, Exc: w.exclude, Offset: offset + size}.encode()
	}
	if resp.Commits, err = c.s.readCommits(ctx, r, ids); err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}

func (c commitServer) CountCommits(ctx context.Context, req *gitv1.CountCommitsRequest) (*gitv1.CountCommitsResponse, error) {
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, w, err := c.s.resolveWalk(ctx, req.GetHeader(), req.GetFilter(), nil)
	if err != nil {
		return nil, err
	}
	limit := req.GetMax()
	if limit <= 0 {
		limit = 100000
	}
	args := w.logArgs("", "--max-count="+strconv.FormatInt(limit, 10))
	var n int64
	err = c.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: args, Stdout: lineCounter{&n}})
	if err != nil {
		return nil, toStatus(err)
	}
	return &gitv1.CountCommitsResponse{Header: r.header(), Count: n, Truncated: n >= limit}, nil
}

// lineCounter counts newlines written to it.
type lineCounter struct{ n *int64 }

func (l lineCounter) Write(p []byte) (int, error) {
	*l.n += int64(bytes.Count(p, []byte("\n")))
	return len(p), nil
}

func (c commitServer) IsAncestor(ctx context.Context, req *gitv1.IsAncestorRequest) (*gitv1.IsAncestorResponse, error) {
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := c.s.commits(ctx, req.GetHeader(), []string{req.GetAncestor(), req.GetDescendant()}, false)
	if err != nil {
		return nil, err
	}
	err = c.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: []string{"merge-base", "--is-ancestor", ids[0], ids[1]}})
	switch {
	case err == nil:
		return &gitv1.IsAncestorResponse{Header: r.header(), Ancestor: true}, nil
	case gitexec.IsExit(err, 1):
		return &gitv1.IsAncestorResponse{Header: r.header()}, nil
	}
	return nil, toStatus(err)
}

func (c commitServer) MergeBase(ctx context.Context, req *gitv1.MergeBaseRequest) (*gitv1.MergeBaseResponse, error) {
	if n := len(req.GetRevisions()); n < 2 || n > 100 {
		return nil, status.Error(codes.InvalidArgument, "give 2 to 100 revisions")
	}
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := c.s.commits(ctx, req.GetHeader(), req.GetRevisions(), false)
	if err != nil {
		return nil, err
	}
	base, err := c.s.mergeBase(ctx, r, ids...)
	if err != nil {
		return nil, toStatus(err)
	}
	return &gitv1.MergeBaseResponse{Header: r.header(), Id: base}, nil
}

// mergeBase is git merge-base of ids, or "" for unrelated histories.
func (s *Server) mergeBase(ctx context.Context, r *repo, ids ...string) (string, error) {
	out, err := s.run(ctx, r, "", append([]string{"merge-base", "--end-of-options"}, ids...)...)
	if gitexec.IsExit(err, 1) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// lastCommitBudget bounds LastCommitForPaths' history walk.
const lastCommitBudget = 10 * time.Second

func (c commitServer) LastCommitForPaths(ctx context.Context, req *gitv1.LastCommitForPathsRequest) (*gitv1.LastCommitForPathsResponse, error) {
	paths := req.GetPaths()
	if len(paths) == 0 || len(paths) > 1000 {
		return nil, status.Error(codes.InvalidArgument, "give 1 to 1000 paths")
	}
	if err := checkPaths(paths); err != nil {
		return nil, toStatus(err)
	}
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := c.s.commits(ctx, req.GetHeader(), []string{req.GetRevision()}, false)
	if err != nil {
		return nil, err
	}
	found, truncated, err := c.s.lastCommits(ctx, r, ids[0], paths)
	if err == nil && !truncated {
		found, truncated, err = c.s.exactLastCommits(ctx, r, ids[0], paths, found)
	}
	if err != nil {
		return nil, toStatus(err)
	}
	var want []string
	seen := map[string]bool{}
	for _, id := range found {
		if id != "" && !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	cs, err := c.s.readCommits(ctx, r, want)
	if err != nil {
		return nil, toStatus(err)
	}
	byID := make(map[string]*gitv1.Commit, len(cs))
	for _, cm := range cs {
		byID[cm.GetId()] = cm
	}
	resp := &gitv1.LastCommitForPathsResponse{Header: r.header(), Truncated: truncated}
	for i, p := range paths {
		if cm := byID[found[i]]; cm != nil {
			resp.Commits = append(resp.Commits, &gitv1.PathCommit{Path: p, Commit: cm})
		}
	}
	return resp, nil
}

// lastCommits walks history from start once, path-limited to paths (which the commit-graph's
// changed-path Bloom filters make cheap, design §8.1), and stops as soon as every path has
// its last commit. A directory's last commit is the last one to change anything under it.
func (s *Server) lastCommits(ctx context.Context, r *repo, start string, paths [][]byte) ([]string, bool, error) {
	found := make([]string, len(paths))
	left := len(paths)
	ctx, cancel := context.WithTimeout(ctx, lastCommitBudget)
	defer cancel()
	args := []string{"--literal-pathspecs", "log", "--no-renames", "--no-color", "--format=%x01%H", "--name-only", "-z", "--end-of-options", start, "--"}
	for _, p := range paths {
		if len(p) == 0 {
			args = args[:len(args)-1] // the root: every commit changes it
			break
		}
		args = append(args, string(p))
	}
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		err := s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: args, Stdout: pw})
		_ = pw.CloseWithError(err)
		errc <- err
	}()
	stopped := false
	buf := make([]byte, 0, 64<<10)
	chunk := make([]byte, 64<<10)
	var commit string
	match := func(file []byte) {
		for i, p := range paths {
			if found[i] != "" {
				continue
			}
			if len(p) == 0 || bytes.Equal(file, p) || (bytes.HasPrefix(file, p) && file[len(p)] == '/') {
				found[i] = commit
				left--
			}
		}
	}
	for left > 0 {
		n, rerr := pr.Read(chunk)
		buf = append(buf, chunk[:n]...)
		for {
			i := bytes.IndexByte(buf, 0)
			if i < 0 {
				break
			}
			tok := buf[:i]
			buf = buf[i+1:]
			if len(tok) > 0 && tok[0] == '\n' {
				tok = tok[1:]
			}
			if len(tok) > 0 && tok[0] == 1 {
				commit = string(tok[1:])
				if len(paths) == 1 && len(paths[0]) == 0 {
					match(nil)
				}
				continue
			}
			if len(tok) > 0 {
				match(tok)
			}
		}
		if rerr != nil {
			break
		}
	}
	if left == 0 {
		stopped = true
		cancel()
	}
	_ = pr.Close()
	err := <-errc
	switch {
	case stopped, err == nil:
		return found, false, nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return found, true, nil
	}
	return found, false, err
}

// exactLastCommits makes lastCommits' answers what git log -1 -- <path> gives for each path.
// One walk limited to many paths simplifies history against all of them together: a merge
// that kept one parent's version of a path, but differs from every parent across the set,
// has both sides walked, and a discarded change on the other side can be found first. So
// where the walk crossed a merge, each path is walked on its own, a few at a time, within the
// same budget. A walk with one path, or with no merge between start and the commits it found,
// is already exact. Paths still unanswered when the budget runs out are left out (truncated).
func (s *Server) exactLastCommits(ctx context.Context, r *repo, start string, paths [][]byte, found []string) ([]string, bool, error) {
	if len(paths) <= 1 {
		return found, false, nil
	}
	args := []string{"rev-list", "--merges", "--max-count=1", "--end-of-options", start}
	seen := map[string]bool{}
	complete := true
	for _, id := range found {
		if id == "" {
			complete = false // walked to the roots: the whole history is in range
		} else if !seen[id] {
			seen[id] = true
		}
	}
	if complete {
		for id := range seen {
			args = append(args, "^"+id+"^@") // not reachable from any found commit's parents
		}
	}
	out, err := s.run(ctx, r, "", args...)
	if err != nil {
		return nil, false, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return found, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, lastCommitBudget)
	defer cancel()
	exact := make([]string, len(paths))
	done := make([]bool, len(paths))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, p := range paths {
		g.Go(func() error {
			args := []string{"--literal-pathspecs", "log", "-1", "--format=%H", "--end-of-options", start}
			if len(p) > 0 {
				args = append(args, "--", string(p))
			}
			out, err := s.run(gctx, r, "", args...)
			if err != nil {
				if gctx.Err() != nil {
					return nil // out of budget: this path stays unanswered
				}
				return err
			}
			exact[i], done[i] = strings.TrimSpace(string(out)), true
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	truncated := slices.Contains(done, false)
	return exact, truncated, nil
}

func (c commitServer) GetTag(ctx context.Context, req *gitv1.GetTagRequest) (*gitv1.GetTagResponse, error) {
	name := req.GetName()
	if !strings.HasPrefix(name, "refs/") {
		name = "refs/tags/" + name
	}
	if !strings.HasPrefix(name, "refs/tags/") || !validRefName(name) {
		return nil, status.Error(codes.InvalidArgument, "bad tag name")
	}
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var out []byte
	r, err := c.s.open(ctx, req.GetHeader(), func(r *repo) error {
		var err error
		out, err = c.s.run(ctx, r, name+"\n"+name+"^{}\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
		return err
	})
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 2 {
		return nil, status.Error(codes.Internal, "cat-file: unexpected output")
	}
	id, typ, _ := strings.Cut(lines[0], " ")
	target, ttyp, _ := strings.Cut(lines[1], " ")
	if !isOID(id) || !isOID(target) {
		return nil, status.Errorf(codes.NotFound, "tag %q", req.GetName())
	}
	resp := &gitv1.GetTagResponse{Header: r.header(), Name: name, Id: id, TargetId: target, TargetType: objectType(ttyp)}
	want := []string{}
	if typ == "tag" {
		resp.Annotated = true
		want = append(want, id)
	}
	if ttyp == "commit" {
		want = append(want, target)
	}
	objs, err := c.s.readObjects(ctx, r, want, 0)
	if err != nil {
		return nil, toStatus(err)
	}
	for _, o := range objs {
		switch o.typ {
		case "tag":
			resp.Tagger, resp.Message, resp.Signed = parseTag(o.data)
		case "commit":
			resp.Commit = parseCommit(o.id, o.data)
		}
	}
	return resp, nil
}

// checkPaths refuses paths git can't take as arguments, or that climb out of the tree.
func checkPaths(paths [][]byte) error {
	for _, p := range paths {
		if bytes.IndexByte(p, 0) >= 0 {
			return invalid("a path has a NUL byte")
		}
		if bytes.HasPrefix(p, []byte("/")) || bytes.HasSuffix(p, []byte("/")) {
			return invalid("paths are relative, without a trailing slash: %q", p)
		}
		for _, part := range bytes.Split(p, []byte("/")) {
			if len(p) > 0 && (len(part) == 0 || string(part) == "." || string(part) == "..") {
				return invalid("bad path %q", p)
			}
		}
	}
	return nil
}
