package gitapi

import (
	"bytes"
	"context"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
)

// ViewService (M5.R3, Hagane spike 3): one call per page's first paint. Each view resolves
// its revisions once, under one pin, and then runs its parts concurrently on object ids, so
// every part answers for the same generation and commits.
type viewServer struct {
	gitv1.UnimplementedViewServiceServer
	s *Server
}

const (
	defaultReadme   = 512 << 10
	defaultBlobView = 1 << 20
	maxBlobView     = 4 << 20
	maxCount        = 100000
	defaultCommits  = 250
	maxCommits      = 1000
)

// commitSet reads ids' commits once each, in first-seen order, skipping "".
func (s *Server) commitSet(ctx context.Context, r *repo, ids ...string) ([]*gitv1.Commit, error) {
	var want []string
	seen := map[string]bool{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			want = append(want, id)
		}
	}
	return s.readCommits(ctx, r, want)
}

// readmeRank orders a directory's README candidates; -1 is not a README.
func readmeRank(name []byte) int {
	n := strings.ToLower(string(name))
	switch {
	case n == "readme.md":
		return 0
	case n == "readme":
		return 1
	case strings.HasPrefix(n, "readme."):
		return 2
	}
	return -1
}

// findReadme picks the directory's README among its entries (files and symlinks aren't:
// only regular and executable files).
func findReadme(entries []*gitv1.TreeEntry) *gitv1.TreeEntry {
	var best *gitv1.TreeEntry
	bestRank := 99
	for _, e := range entries {
		if !isBlob(e) || (e.GetMode() != gitv1.EntryMode_ENTRY_MODE_FILE && e.GetMode() != gitv1.EntryMode_ENTRY_MODE_EXECUTABLE) {
			continue
		}
		p := e.GetPath()
		name := p[bytes.LastIndexByte(p, '/')+1:]
		rank := readmeRank(name)
		if rank < 0 {
			continue
		}
		if rank < bestRank || (rank == bestRank && bytes.Compare(p, best.GetPath()) < 0) {
			best, bestRank = e, rank
		}
	}
	return best
}

func (v viewServer) GetTreeView(ctx context.Context, req *gitv1.GetTreeViewRequest) (*gitv1.GetTreeViewResponse, error) {
	tok, err := decodeToken(req.GetPage().GetToken())
	if err != nil {
		return nil, toStatus(err)
	}
	s := v.s
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var r *repo
	var commit string
	if tok != nil {
		if len(tok.IDs) != 1 {
			return nil, status.Error(codes.InvalidArgument, "bad page token")
		}
		if r, err = s.open(ctx, req.GetHeader(), nil); err != nil {
			return nil, err
		}
		if err := s.checkReachable(ctx, r, tok.IDs); err != nil {
			return nil, toStatus(err)
		}
		r.atToken(tok)
		commit = tok.IDs[0]
	} else {
		var ids []string
		if r, ids, err = s.commits(ctx, req.GetHeader(), []string{req.GetRevision()}, false); err != nil {
			return nil, err
		}
		commit = ids[0]
	}
	path := req.GetPath()
	dir, err := s.pathEntry(ctx, r, commit, path)
	if err != nil {
		return nil, toStatus(err)
	}
	if dir.GetType() != gitv1.ObjectType_OBJECT_TYPE_TREE {
		return nil, status.Errorf(codes.InvalidArgument, "%q is not a directory", path)
	}
	args := []string{"--literal-pathspecs", "ls-tree", "-z", "-l", "--full-tree", "--end-of-options", commit}
	if len(path) > 0 {
		args = append(args, "--", string(path)+"/")
	}
	out, err := s.run(ctx, r, "", args...)
	if err != nil {
		return nil, toStatus(err)
	}
	all, err := parseLsTree(out)
	if err != nil {
		return nil, toStatus(err)
	}
	sort.SliceStable(all, func(i, j int) bool {
		di := all[i].GetType() == gitv1.ObjectType_OBJECT_TYPE_TREE
		dj := all[j].GetType() == gitv1.ObjectType_OBJECT_TYPE_TREE
		if di != dj {
			return di
		}
		return bytes.Compare(all[i].GetPath(), all[j].GetPath()) < 0
	})
	offset := 0
	if tok != nil {
		offset = tok.Offset
	}
	size := pageSize(req.GetPage().GetSize())
	page := []*gitv1.TreeEntry{}
	resp := &gitv1.GetTreeViewResponse{Header: r.header(), TreeId: dir.GetId(), TotalEntries: int32(min(len(all), 1<<30))} //nolint:gosec // clamped
	if offset < len(all) {
		end := min(offset+size, len(all))
		page = all[offset:end]
		if end < len(all) {
			resp.NextPageToken = pageToken{Gen: int64(r.gen), IDs: []string{commit}, Offset: end}.encode()
		}
	}

	// The parts, concurrently: last commits (the path's own with the entries'), the README,
	// the count.
	g, gctx := errgroup.WithContext(ctx)
	var found []string
	resp.PathCommitId = commit
	if len(path) > 0 || (!req.GetSkipLastCommits() && len(page) > 0) {
		g.Go(func() error {
			var paths [][]byte
			if !req.GetSkipLastCommits() {
				for _, e := range page {
					paths = append(paths, e.GetPath())
				}
			}
			if len(path) > 0 {
				paths = append(paths, path)
			}
			ids, truncated, err := s.lastCommitIDs(gctx, r, commit, paths)
			if err != nil {
				return err
			}
			if len(path) > 0 {
				resp.PathCommitId = ids[len(ids)-1]
				ids = ids[:len(ids)-1]
			}
			found, resp.LastCommitsTruncated = ids, truncated
			return nil
		})
	}
	if e := findReadme(all); e != nil && !req.GetSkipReadme() {
		limit := req.GetReadmeLimit()
		if limit <= 0 {
			limit = defaultReadme
		}
		g.Go(func() error {
			objs, err := s.readObjects(gctx, r, []string{e.GetId()}, limit)
			if err != nil {
				return err
			}
			if len(objs) == 1 && objs[0].typ == "blob" {
				o := objs[0]
				resp.Readme = &gitv1.Blob{Path: e.GetPath(), Info: blobInfo(commit, e, o.data), Data: o.data, Truncated: int64(len(o.data)) < o.size}
			}
			return nil
		})
	}
	if req.GetCountCommits() {
		g.Go(func() error {
			args := []string{"--literal-pathspecs", "rev-list", "--count", "--max-count=" + strconv.Itoa(maxCount), "--end-of-options", commit}
			if len(path) > 0 {
				args = append(args, "--", string(path))
			}
			out, err := s.run(gctx, r, "", args...)
			if err != nil {
				return err
			}
			n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
			if err != nil {
				return err
			}
			resp.CommitCount, resp.CommitCountTruncated = n, n >= maxCount
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, toStatus(err)
	}
	resp.Entries = make([]*gitv1.ViewTreeEntry, len(page))
	for i, e := range page {
		resp.Entries[i] = &gitv1.ViewTreeEntry{Entry: e}
		if i < len(found) {
			resp.Entries[i].LastCommitId = found[i]
		}
	}
	cs, err := s.commitSet(ctx, r, append([]string{commit, resp.GetPathCommitId()}, found...)...)
	if err != nil {
		return nil, toStatus(err)
	}
	named := map[string]bool{resp.GetPathCommitId(): true}
	for _, id := range found {
		named[id] = true
	}
	for _, c := range cs {
		if c.GetId() == commit {
			resp.Commit = c
		}
		if named[c.GetId()] {
			resp.Commits = append(resp.Commits, c)
		}
	}
	return resp, nil
}

// textLines counts a text's lines: newline-terminated ones, plus a last one without.
func textLines(data []byte) int32 {
	n := bytes.Count(data, []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return int32(min(n, 1<<30)) //nolint:gosec // clamped
}

func (v viewServer) GetBlobView(ctx context.Context, req *gitv1.GetBlobViewRequest) (*gitv1.GetBlobViewResponse, error) {
	s := v.s
	limit := req.GetLimit()
	switch {
	case limit <= 0:
		limit = defaultBlobView
	case limit > maxBlobView:
		limit = maxBlobView
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, commit, e, err := s.commitAndPath(ctx, req.GetHeader(), req.GetRevision(), req.GetPath())
	if err != nil {
		return nil, err
	}
	if !isBlob(e) {
		return nil, status.Errorf(codes.InvalidArgument, "%q is not a file", req.GetPath())
	}
	resp := &gitv1.GetBlobViewResponse{Header: r.header(), CommitId: commit, Language: languageOf(e.GetPath())}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		objs, err := s.readObjects(gctx, r, []string{e.GetId()}, limit)
		if err != nil {
			return err
		}
		if len(objs) != 1 || objs[0].typ != "blob" {
			return notFound("path %q", req.GetPath())
		}
		o := objs[0]
		resp.Info, resp.Data, resp.Truncated = blobInfo(commit, e, o.data), o.data, int64(len(o.data)) < o.size
		if !resp.Truncated && !resp.Info.GetBinary() {
			resp.Lines = textLines(o.data)
		}
		return nil
	})
	if !req.GetSkipLastCommit() {
		g.Go(func() error {
			ids, _, err := s.lastCommitIDs(gctx, r, commit, [][]byte{e.GetPath()})
			if err != nil || ids[0] == "" {
				return err
			}
			cs, err := s.readCommits(gctx, r, ids)
			if err == nil && len(cs) == 1 {
				resp.LastCommit = cs[0]
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}

func (v viewServer) GetCompareView(ctx context.Context, req *gitv1.GetCompareViewRequest) (*gitv1.GetCompareViewResponse, error) {
	s := v.s
	n := int(req.GetMaxCommits())
	switch {
	case n <= 0:
		n = defaultCommits
	case n > maxCommits:
		n = maxCommits
	}
	if _, err := diffOpts(req.GetOptions()); err != nil {
		return nil, toStatus(err)
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := s.commits(ctx, req.GetHeader(), []string{req.GetBase(), req.GetHead()}, false)
	if err != nil {
		return nil, err
	}
	base, head := ids[0], ids[1]
	mb, err := s.mergeBase(ctx, r, base, head)
	if err != nil {
		return nil, toStatus(err)
	}
	if mb == "" && req.GetMergeBase() {
		return nil, status.Error(codes.FailedPrecondition, "base and head share no history")
	}
	resp := &gitv1.GetCompareViewResponse{Header: r.header(), BaseId: base, HeadId: head, MergeBaseId: mb}
	from := base
	if req.GetMergeBase() {
		from = mb
	}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		out, err := s.run(gctx, r, "", "rev-list", "--left-right", "--count", "--end-of-options", base+"..."+head)
		if err != nil {
			return err
		}
		f := strings.Fields(string(out))
		if len(f) != 2 {
			return invalid("rev-list --count printed %q", out)
		}
		behind, _ := strconv.Atoi(f[0])
		ahead, _ := strconv.Atoi(f[1])
		resp.Behind, resp.Ahead = int32(min(behind, 1<<30)), int32(min(ahead, 1<<30)) //nolint:gosec // clamped
		return nil
	})
	g.Go(func() error {
		out, err := s.run(gctx, r, "", "rev-list", "--max-count="+strconv.Itoa(n+1), "--end-of-options", head, "^"+base)
		if err != nil {
			return err
		}
		list := strings.Fields(string(out))
		if len(list) > n {
			list, resp.CommitsTruncated = list[:n], true
		}
		resp.Commits, err = s.readCommits(gctx, r, list)
		return err
	})
	g.Go(func() error {
		files, err := s.diffFiles(gctx, diffRange{r: r, base: from, head: head}, req.GetOptions())
		if err != nil {
			return err
		}
		resp.Files, resp.Additions, resp.Deletions = fileStats(files)
		return nil
	})
	if req.GetCheckMergeable() {
		g.Go(func() error {
			m, err := s.checkMergeable(gctx, r, base, head)
			if err != nil {
				return err
			}
			resp.Mergeable = &gitv1.MergeStatus{Mergeable: m.GetMergeable(), TreeId: m.GetTreeId(), ConflictedPaths: m.GetConflictedPaths()}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, toStatus(err)
	}
	return resp, nil
}
