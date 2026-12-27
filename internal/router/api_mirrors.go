package router

import (
	"context"
	"errors"
	"io"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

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

// maxMirrorTimeout caps FetchMirrorRequest.timeout: txns.open_for's limit (0042). A node's
// mirror_max_timeout is usually lower.
const maxMirrorTimeout = 24 * time.Hour

// importOpen is importAllowed as an API status.
func (r *Router) importOpen(ctx context.Context, repo Repo, p *auth.Principal) error {
	ok, err := r.importAllowed(ctx, repo, p)
	switch {
	case err != nil:
		r.cfg.Log.WarnContext(ctx, "api: authorize import", "err", err)
		return status.Error(codes.Unavailable, "authorization is unavailable; retry")
	case !ok:
		return status.Error(codes.PermissionDenied, "the authorization provider doesn't allow an import into this repository")
	}
	return nil
}

// GetImportScan implements gitv1.MirrorServiceServer.
func (s mirrorServer) GetImportScan(ctx context.Context, req *gitv1.GetImportScanRequest) (resp *gitv1.GetImportScanResponse, err error) {
	start := time.Now()
	defer func() { s.r.observeAPI(ctx, mirrorPrefix+"GetImportScan", start, err, "") }()
	ctx, p, err := s.r.apiAuthenticate(ctx)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, status.Error(codes.Unauthenticated, "credentials required")
	}
	ctx, repo, err := s.r.apiRepo(ctx, p, req.GetRepository(), auth.Write)
	if err != nil {
		return nil, err
	}
	if err := s.r.importOpen(ctx, repo, p); err != nil {
		return nil, err
	}
	sc, err := s.r.cfg.Store.ImportScan(ctx, repo)
	if err != nil {
		return nil, s.r.apiInternal(ctx, "import scan", err)
	}
	resp = &gitv1.GetImportScanResponse{State: gitv1.GetImportScanResponse_STATE_DONE, LiveTokens: sc.LiveTokens}
	switch {
	case sc.Jobs == 0:
		resp.State = gitv1.GetImportScanResponse_STATE_NONE
	case sc.Pending > 0:
		resp.State, resp.Attempts, resp.LastError = gitv1.GetImportScanResponse_STATE_PENDING, sc.Attempts, sc.LastError
		resp.NextAttempt = timestamppb.New(sc.NextAttempt)
	}
	for _, x := range sc.Rules {
		resp.Rules = append(resp.Rules, &gitv1.ImportScanRule{RuleId: x.Rule, Category: x.Category, Findings: x.Findings})
		resp.Findings += x.Findings
	}
	return resp, nil
}

// FetchMirror implements gitv1.MirrorServiceServer.
func (s mirrorServer) FetchMirror(ctx context.Context, req *gitv1.FetchMirrorRequest) (*gitv1.FetchMirrorResponse, error) {
	res, out, err := s.r.writeCall(ctx, mirrorPrefix+"FetchMirror", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MirrorFetch{MirrorFetch: req}}, nil)
	if err != nil {
		return nil, err
	}
	return &gitv1.FetchMirrorResponse{Header: out, Changes: res.GetChanges(), Rejected: res.GetRejected()}, nil
}

// ImportBundle implements gitv1.MirrorServiceServer: FetchMirror with import_history whose
// pack and refs come from the bundle the caller streams, which the router forwards to the
// compute node as content, ended by last.
func (s mirrorServer) ImportBundle(st grpc.ClientStreamingServer[gitv1.ImportBundleRequest, gitv1.ImportBundleResponse]) error {
	m, err := st.Recv()
	if err != nil {
		return err
	}
	if m.GetHeader() == nil {
		return status.Error(codes.InvalidArgument, "the first message must carry the header")
	}
	req := &gitv1.ImportBundleRequest{Header: m.GetHeader(), Timeout: m.GetTimeout()}
	res, out, err := s.r.writeCall(st.Context(), mirrorPrefix+"ImportBundle", req.GetHeader(),
		&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_ImportBundle{ImportBundle: req}}, bundleContents(m.GetData(), st.Recv))
	if err != nil {
		return err
	}
	return st.SendAndClose(&gitv1.ImportBundleResponse{Header: out, Changes: res.GetChanges(), Rejected: res.GetRejected()})
}

// bundleContents forwards first and then each later message's data, and last when the
// caller's stream ends.
func bundleContents(first []byte, recv func() (*gitv1.ImportBundleRequest, error)) func(send func(*gitv1.FileContent) error) error {
	return func(send func(*gitv1.FileContent) error) error {
		if len(first) > 0 {
			if err := send(&gitv1.FileContent{Data: first}); err != nil {
				return err
			}
		}
		for {
			m, err := recv()
			if errors.Is(err, io.EOF) {
				return send(&gitv1.FileContent{Last: true})
			}
			if err != nil {
				return err
			}
			if m.GetHeader() != nil || m.GetTimeout() != nil {
				return status.Error(codes.InvalidArgument, "only the first message carries the header and timeout")
			}
			if len(m.GetData()) == 0 {
				continue
			}
			if err := send(&gitv1.FileContent{Data: m.GetData()}); err != nil {
				return err
			}
		}
	}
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
