package gitapi

import (
	"context"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// ConflictService (M5.W4): merge-tree --write-tree in a scratch quarantine, so a check
// writes nothing to the replica.
type conflictServer struct {
	gitv1.UnimplementedConflictServiceServer
	s *Server
}

// merge resolves target and source and merges them in a scratch quarantine; call close.
func (s *Server) merge(ctx context.Context, h *gitv1.ReadHeader, target, source string) (*repo, []string, *work, merged, error) {
	r, ids, err := s.commits(ctx, h, []string{target, source}, false)
	if err != nil {
		return nil, nil, nil, merged{}, err
	}
	w, err := s.newWork(r)
	if err != nil {
		return nil, nil, nil, merged{}, err
	}
	m, err := w.mergeTree(ctx, "", ids[0], ids[1])
	if err != nil {
		w.close()
		return nil, nil, nil, merged{}, toStatus(err)
	}
	return r, ids, w, m, nil
}

// CheckMergeable implements gitv1.ConflictServiceServer.
func (c conflictServer) CheckMergeable(ctx context.Context, req *gitv1.CheckMergeableRequest) (*gitv1.CheckMergeableResponse, error) {
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, err := c.s.commits(ctx, req.GetHeader(), []string{req.GetTarget(), req.GetSource()}, false)
	if err != nil {
		return nil, err
	}
	m, err := c.s.checkMergeable(ctx, r, ids[0], ids[1])
	if err != nil {
		return nil, toStatus(err)
	}
	return &gitv1.CheckMergeableResponse{Header: r.header(), Mergeable: m.GetMergeable(), TreeId: m.GetTreeId(),
		ConflictedPaths: m.GetConflictedPaths()}, nil
}

// checkMergeable merges source into target, both commit ids, in a scratch quarantine. The
// answer depends only on the two commits, so it is cached by their ids. The result has no
// header.
func (s *Server) checkMergeable(ctx context.Context, r *repo, target, source string) (*gitv1.CheckMergeableResponse, error) {
	key := target + " " + source
	if v, ok := s.mergeable.get(key); ok {
		return v, nil
	}
	w, err := s.newWork(r)
	if err != nil {
		return nil, err
	}
	defer w.close()
	m, err := w.mergeTree(ctx, "", target, source)
	if err != nil {
		return nil, err
	}
	out := &gitv1.CheckMergeableResponse{Mergeable: len(m.conflicts) == 0,
		ConflictedPaths: int32(min(len(m.conflicts), 1<<30))} //nolint:gosec // clamped
	if out.Mergeable {
		out.TreeId = m.tree
	}
	s.mergeable.put(key, out)
	return out, nil
}

// ListConflicts implements gitv1.ConflictServiceServer.
func (c conflictServer) ListConflicts(ctx context.Context, req *gitv1.ListConflictsRequest) (*gitv1.ListConflictsResponse, error) {
	ctx, done, err := c.s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	r, ids, w, m, err := c.s.merge(ctx, req.GetHeader(), req.GetTarget(), req.GetSource())
	if err != nil {
		return nil, err
	}
	defer w.close()
	base, err := c.s.mergeBase(ctx, r, ids...)
	if err != nil {
		return nil, toStatus(err)
	}
	if err := w.addHunks(ctx, m, req.GetIncludeMerged()); err != nil {
		return nil, toStatus(err)
	}
	return &gitv1.ListConflictsResponse{Header: r.header(), MergeBase: base, Conflicts: m.conflicts}, nil
}

// maxHunkFile caps the merged file read for hunks.
const maxHunkFile = 8 << 20

// maxMerged caps Conflict.merged.
const maxMerged = 1 << 20

// addHunks fills in the hunks of content conflicts from the merged tree's files, and with
// withMerged the files themselves.
func (w *work) addHunks(ctx context.Context, m merged, withMerged bool) error {
	for _, c := range m.conflicts {
		if c.GetType() != gitv1.Conflict_TYPE_CONTENT && c.GetType() != gitv1.Conflict_TYPE_ADD_ADD {
			continue
		}
		data, err := w.git(ctx, nil, false, "cat-file", "blob", m.tree+":"+string(c.GetPath()))
		if err != nil {
			continue // not a blob in the merged tree (a rename moved it): no hunks
		}
		if len(data) <= maxHunkFile {
			c.Hunks = hunks(data)
		}
		if withMerged {
			if len(data) <= maxMerged {
				c.Merged = data
			} else {
				c.MergedTooLarge = true
			}
		}
	}
	return nil
}
