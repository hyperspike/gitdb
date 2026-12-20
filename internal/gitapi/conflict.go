package gitapi

import (
	"context"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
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

// CheckMergeable implements gitv1.ConflictServiceServer. The answer depends only on the two
// commits, so it is cached by their ids.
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
	key := ids[0] + " " + ids[1]
	if v, ok := c.s.mergeable.get(key); ok {
		return &gitv1.CheckMergeableResponse{Header: r.header(), Mergeable: v.GetMergeable(), TreeId: v.GetTreeId(),
			ConflictedPaths: v.GetConflictedPaths()}, nil
	}
	w, err := c.s.newWork(r)
	if err != nil {
		return nil, err
	}
	defer w.close()
	m, err := w.mergeTree(ctx, "", ids[0], ids[1])
	if err != nil {
		return nil, toStatus(err)
	}
	out := &gitv1.CheckMergeableResponse{Header: r.header(), Mergeable: len(m.conflicts) == 0,
		ConflictedPaths: int32(min(len(m.conflicts), 1<<30))} //nolint:gosec // clamped
	if out.Mergeable {
		out.TreeId = m.tree
	}
	c.s.mergeable.put(key, out)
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
	if err := w.addHunks(ctx, m); err != nil {
		return nil, toStatus(err)
	}
	return &gitv1.ListConflictsResponse{Header: r.header(), MergeBase: base, Conflicts: m.conflicts}, nil
}

// maxHunkFile caps the merged file read for hunks.
const maxHunkFile = 8 << 20

// addHunks fills in the hunks of content conflicts from the merged tree's files.
func (w *work) addHunks(ctx context.Context, m merged) error {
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
	}
	return nil
}
