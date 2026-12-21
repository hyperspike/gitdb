package router

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/auth"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

// Mirrors (M6.X1). Fetch is an API write whose compute node fetches from the remote: what it
// fetched lands through the push path like any write. Push runs on a current replica and
// changes nothing here, so it skips the push path.
type mirrorServer struct {
	gitv1.UnimplementedMirrorServiceServer
	r *Router
}

const mirrorPrefix = "/gitdb.git.v1.MirrorService/"

// FetchMirror implements gitv1.MirrorServiceServer.
func (s mirrorServer) FetchMirror(ctx context.Context, req *gitv1.FetchMirrorRequest) (*gitv1.FetchMirrorResponse, error) {
	res, out, err := s.r.writeCall(ctx, mirrorPrefix+"FetchMirror", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MirrorFetch{MirrorFetch: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.FetchMirrorResponse{Header: out, Changes: res.GetChanges(), Rejected: res.GetRejected()}, nil
}

// PushMirror implements gitv1.MirrorServiceServer.
func (s mirrorServer) PushMirror(ctx context.Context, req *gitv1.PushMirrorRequest) (resp *gitv1.PushMirrorResponse, err error) {
	start := time.Now()
	defer func() { s.r.observeAPI(ctx, mirrorPrefix+"PushMirror", start, err, "") }()
	ctx, p, err := s.r.apiAuthenticate(ctx)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, status.Error(codes.Unauthenticated, "credentials required")
	}
	ctx, repo, role, err := s.r.apiRepoRole(ctx, p, req.GetRepository(), auth.Admin)
	if err != nil {
		return nil, err
	}
	w := &write{r: s.r, repo: repo, p: p, role: role}
	hdr := &nodev1.ComputeHeader{RepoId: int64(repo.ID), ObjectFormat: repo.ObjectFormat, Head: repo.Head, OrgId: repo.Org,
		Op: &nodev1.ComputeHeader_MirrorPush{MirrorPush: req}}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res, _, err := w.compute(ctx, hdr)
	if err != nil {
		return nil, err
	}
	return &gitv1.PushMirrorResponse{Generation: res.GetGeneration(), Updates: res.GetPushed()}, nil
}
