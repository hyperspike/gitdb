package gitapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"golang.org/x/sync/errgroup"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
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
	cs, err := c.s.readCommitsSigned(ctx, r, ids, req.GetIncludeSignature())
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
	cs, err := c.s.readCommitsSigned(ctx, r, found, req.GetIncludeSignature())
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
	if len(f.GetKeepRefs()) > 0 && !f.GetExcludeAllRefs() {
		return nil, walk{}, status.Error(codes.InvalidArgument, "keep_refs needs exclude_all_refs")
	}
	if len(f.GetKeepRefs()) > 100 {
		return nil, walk{}, status.Error(codes.InvalidArgument, "at most 100 keep_refs")
	}
	for _, k := range f.GetKeepRefs() {
		if !strings.HasPrefix(k, "refs/") || strings.ContainsAny(k, "\x00\n") {
			return nil, walk{}, status.Errorf(codes.InvalidArgument, "keep_refs: %q is not a full ref name or glob", k)
		}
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
	if w.f.GetExcludeAllRefs() {
		// Pseudo-options, so before --end-of-options; the second --not makes start positive.
		// --glob=refs/*, not --all: --all adds HEAD too, which --exclude can't drop, so a
		// kept branch that is HEAD would still exclude itself.
		args = append(args, "--not")
		for _, k := range w.f.GetKeepRefs() {
			args = append(args, "--exclude="+k)
		}
		args = append(args, "--glob=refs/*", "--not")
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
	found, truncated, err := c.s.lastCommitIDs(ctx, r, ids[0], paths)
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

// lastCommits walks history from start once, path-limited to paths, and stops as soon as
// every path has its last commit, or after depth commits that change one of them (0: no
// bound). A directory's last commit is the last one to change anything under it. Paths it
// didn't reach are "".
func (s *Server) lastCommits(ctx context.Context, r *repo, start string, paths [][]byte, depth int) ([]string, bool, error) {
	found := make([]string, len(paths))
	left := len(paths)
	ctx, cancel := context.WithTimeout(ctx, lastCommitBudget)
	defer cancel()
	args := []string{"--literal-pathspecs", "log", "--no-renames", "--no-color", "--format=%x01%H", "--name-only", "-z"}
	if depth > 0 {
		args = append(args, "--max-count="+strconv.Itoa(depth))
	}
	args = append(args, "--end-of-options", start, "--")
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

// combinedDepth bounds lastCommitIDs' combined walk. One walk limited to many paths is the
// cheapest way to answer the paths changed recently, but every commit matches some path of a
// big directory, so the changed-path Bloom filters can't skip any and the walk diffs every
// commit down to the oldest path's last change (9,322 commits for llama.cpp's root, Hagane
// spike 3). Past the bound, each path left gets its own walk, which the filters make cheap.
const combinedDepth = 300

// lastCommitIDs is what git log -1 -- <path> gives for each path ("" when the time budget ran
// out first, with truncated set).
//
// It walks once, limited to all the paths and to combinedDepth commits. That walk simplifies
// history against the paths together: past a merge that kept one parent's version of a path
// but differs from every parent across the set, both sides are walked, and a change the merge
// discarded can be found first. So a path's answer from it stands only when no merge lies
// between start and that answer (rev-list --merges start ^answer^@ is empty), checked once per
// distinct answer. Every other path, unanswered or crossing a merge, is walked on its own, a
// few at a time, within the same budget.
func (s *Server) lastCommitIDs(ctx context.Context, r *repo, start string, paths [][]byte) ([]string, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, lastCommitBudget)
	defer cancel()
	key := lastCommitKey(start, paths)
	if v, ok := s.lastCommitCache.get(key); ok {
		return v, false, nil
	}
	if len(paths) == 1 {
		found, truncated, err := s.lastCommits(ctx, r, start, paths, 0) // exact for one path
		if err == nil && !truncated {
			s.lastCommitCache.put(key, found)
		}
		return found, truncated, err
	}
	found, truncated, err := s.lastCommits(ctx, r, start, paths, combinedDepth)
	if err != nil || truncated {
		return found, truncated, err
	}
	crossed, err := s.crossedMerges(ctx, r, start, found)
	if err != nil {
		return nil, false, err
	}
	var redo []int
	for i, id := range found {
		if id == "" || crossed[id] {
			redo = append(redo, i)
		}
	}
	exact := make([]string, len(redo))
	done := make([]bool, len(redo))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for j, i := range redo {
		p := paths[i]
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
			exact[j], done[j] = strings.TrimSpace(string(out)), true
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, false, err
	}
	for j, i := range redo {
		found[i] = exact[j]
	}
	if slices.Contains(done, false) {
		return found, true, nil
	}
	s.lastCommitCache.put(key, found)
	return found, false, nil
}

// crossedMerges says, for each distinct answer of a combined walk, whether a merge lies
// between start and it, so that the walk may have simplified history differently from the
// path's own walk.
func (s *Server) crossedMerges(ctx context.Context, r *repo, start string, found []string) (map[string]bool, error) {
	var ids []string
	seen := map[string]bool{}
	for _, id := range found {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	crossed := make([]bool, len(ids))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i, id := range ids {
		g.Go(func() error {
			out, err := s.run(gctx, r, "", "rev-list", "--merges", "--max-count=1", "--end-of-options", start, "^"+id+"^@")
			crossed[i] = len(bytes.TrimSpace(out)) > 0
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for i, id := range ids {
		out[id] = crossed[i]
	}
	return out, nil
}

// lastCommitKey is the cache key of an answer: the commit and the paths, which fix it.
func lastCommitKey(start string, paths [][]byte) string {
	h := sha256.New()
	h.Write([]byte(start))
	for _, p := range paths {
		h.Write([]byte{0})
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil))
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

// ListAncestryMerges implements gitv1.CommitServiceServer.
func (c commitServer) ListAncestryMerges(ctx context.Context, req *gitv1.ListAncestryMergesRequest) (*gitv1.ListAncestryMergesResponse, error) {
	limit := int(req.GetMax())
	switch {
	case limit < 0 || limit > 1000:
		return nil, status.Error(codes.InvalidArgument, "max is 0 to 1000")
	case limit == 0:
		limit = 100
	}
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := c.s.commits(ctx, req.GetHeader(), []string{req.GetCommit(), req.GetBranch()}, false)
	if err != nil {
		return nil, err
	}
	resp := &gitv1.ListAncestryMergesResponse{Header: r.header()}
	err = c.s.cfg.Git.Run(ctx, gitexec.Cmd{Dir: r.dir, Class: gitexec.Read, Args: []string{"merge-base", "--is-ancestor", ids[0], ids[1]}})
	switch {
	case gitexec.IsExit(err, 1):
		return resp, nil
	case err != nil:
		return nil, toStatus(err)
	}
	resp.Merged = true
	out, err := c.s.run(ctx, r, "", "rev-list", "--ancestry-path", "--merges", "--reverse", "--end-of-options", ids[0]+".."+ids[1])
	if err != nil {
		return nil, toStatus(err)
	}
	merges := strings.Fields(string(out))
	if len(merges) > limit {
		merges, resp.Truncated = merges[:limit], true
	}
	if resp.Merges, err = c.s.readCommits(ctx, r, merges); err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}

// tagToken is ListTags' page token: the last tag's sort key.
type tagToken struct {
	Order   string `json:"o"`
	Name    string `json:"n"`
	Created int64  `json:"c"`
}

// tagLine is a tag as for-each-ref lists it.
type tagLine struct {
	name, id, typ string
	created       int64
}

func (c commitServer) ListTags(ctx context.Context, req *gitv1.ListTagsRequest) (*gitv1.ListTagsResponse, error) {
	order := req.GetOrder()
	switch order {
	case "":
		order = "name"
	case "name", "created":
	default:
		return nil, status.Error(codes.InvalidArgument, `order must be "", "name" or "created"`)
	}
	if strings.ContainsAny(req.GetContains(), "\x00\n") {
		return nil, status.Error(codes.InvalidArgument, "bad contains")
	}
	var after *tagToken
	if t := req.GetPage().GetToken(); t != "" {
		b, err := base64.RawURLEncoding.DecodeString(t)
		after = &tagToken{}
		if err != nil || json.Unmarshal(b, after) != nil || after.Order != order {
			return nil, status.Error(codes.InvalidArgument, "bad page token")
		}
	}
	size := pageSize(req.GetPage().GetSize())
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var page []tagLine
	more := false
	r, err := c.s.open(ctx, req.GetHeader(), func(r *repo) error {
		// The last --sort is the main key.
		args := []string{"for-each-ref", "--format=%(refname)%00%(objectname)%00%(objecttype)%00%(creatordate:unix)", "--sort=refname"}
		if order == "created" {
			args = append(args, "--sort=-creatordate")
		}
		out, err := c.s.run(ctx, r, "", append(args, "refs/tags/")...)
		if err != nil {
			return err
		}
		for _, l := range strings.Split(string(out), "\n") {
			f := strings.Split(l, "\x00")
			if len(f) != 4 || !isOID(f[1]) {
				continue
			}
			t := tagLine{name: f[0], id: f[1], typ: f[2]}
			t.created, _ = strconv.ParseInt(f[3], 10, 64)
			if !strings.Contains(strings.TrimPrefix(t.name, "refs/tags/"), req.GetContains()) || !t.after(order, after) {
				continue
			}
			if len(page) == size {
				more = true
				break
			}
			page = append(page, t)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	resp := &gitv1.ListTagsResponse{Header: r.header()}
	if more {
		last := page[len(page)-1]
		b, _ := json.Marshal(tagToken{Order: order, Name: last.name, Created: last.created})
		resp.NextPageToken = base64.RawURLEncoding.EncodeToString(b)
	}
	if len(page) == 0 {
		return resp, nil
	}
	// Peel each tag through nested tags, then read the tag objects and the commits.
	var in strings.Builder
	for _, t := range page {
		in.WriteString(t.id + "^{}\n")
	}
	out, err := c.s.run(ctx, r, in.String(), "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, toStatus(err)
	}
	peeled := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(peeled) != len(page) {
		return nil, status.Error(codes.Internal, "cat-file: unexpected output")
	}
	var want []string
	for i, t := range page {
		target, ttyp, _ := strings.Cut(peeled[i], " ")
		tag := &gitv1.Tag{Name: t.name, Id: t.id, Annotated: t.typ == "tag", Created: timestamppb.New(time.Unix(t.created, 0))}
		if isOID(target) {
			tag.TargetId, tag.TargetType = target, objectType(ttyp)
		}
		if tag.Annotated {
			want = append(want, t.id)
		}
		if ttyp == "commit" {
			want = append(want, target)
		}
		resp.Tags = append(resp.Tags, tag)
	}
	objs, err := c.s.readObjects(ctx, r, want, 0)
	if err != nil {
		return nil, toStatus(err)
	}
	tags, commits := map[string]object{}, map[string]*gitv1.Commit{}
	for _, o := range objs {
		switch o.typ {
		case "tag":
			tags[o.id] = o
		case "commit":
			commits[o.id] = parseCommit(o.id, o.data)
		}
	}
	for _, t := range resp.Tags {
		if o, ok := tags[t.Id]; ok {
			t.Tagger, t.Message, t.Signed = parseTag(o.data)
		}
		t.Commit = commits[t.TargetId]
	}
	return resp, nil
}

// after says t sorts after the token's tag.
func (t tagLine) after(order string, k *tagToken) bool {
	if k == nil {
		return true
	}
	if order == "created" && t.created != k.Created {
		return t.created < k.Created
	}
	return t.name > k.Name
}
