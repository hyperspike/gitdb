package adminapi

import (
	"context"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/auth"
)

// repoOf resolves a gRPC request's repository to its org and repo.
func (g *GRPC) repoOf(ctx context.Context, p *auth.Principal, ref *gitv1.Repository) (Org, Repo, error) {
	id, path, err := repoRef(ref)
	if err != nil {
		return Org{}, Repo{}, err
	}
	return g.API.GetRepo(ctx, p, id, path)
}

// SetRepoProtection implements adminv1.AdminServiceServer.
func (g *GRPC) SetRepoProtection(ctx context.Context, req *adminv1.SetRepoProtectionRequest) (*adminv1.SetRepoProtectionResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	o, r, err := g.repoOf(ctx, p, req.GetRepository())
	if err != nil {
		return nil, g.grpcErr(ctx, "SetRepoProtection", err)
	}
	if _, err := g.API.cfg.Store.SetProtection(ctx, p, o.ID, r.ID, req.GetLevel()); err != nil {
		return nil, g.grpcErr(ctx, "SetRepoProtection", err)
	}
	_, r, err = g.API.GetRepo(ctx, p, r.ID, "")
	if err != nil {
		return nil, g.grpcErr(ctx, "SetRepoProtection", err)
	}
	return &adminv1.SetRepoProtectionResponse{Repo: repoPB(r)}, nil
}

// ListSecretFindings implements adminv1.AdminServiceServer.
func (g *GRPC) ListSecretFindings(ctx context.Context, req *adminv1.ListSecretFindingsRequest) (*adminv1.ListSecretFindingsResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	o, r, err := g.repoOf(ctx, p, req.GetRepository())
	if err != nil {
		return nil, g.grpcErr(ctx, "ListSecretFindings", err)
	}
	fs, err := g.API.cfg.Store.ListSecretFindings(ctx, p, o.ID, &r.ID, req.GetState())
	if err != nil {
		return nil, g.grpcErr(ctx, "ListSecretFindings", err)
	}
	out := &adminv1.ListSecretFindingsResponse{Findings: make([]*adminv1.SecretFinding, len(fs))}
	for i, f := range fs {
		out.Findings[i] = &adminv1.SecretFinding{Id: f.ID, RuleId: f.RuleID, Category: f.Category, Path: f.Path,
			Line: int32(min(f.Line, 1<<30)), Commit: f.Commit, State: f.State, BypassReason: f.BypassReason, // #nosec G115 -- capped
			Pusher: f.Pusher, CreatedAt: timestamppb.New(f.CreatedAt)}
	}
	return out, nil
}

// ResolveSecretFinding implements adminv1.AdminServiceServer.
func (g *GRPC) ResolveSecretFinding(ctx context.Context, req *adminv1.ResolveSecretFindingRequest) (*adminv1.ResolveSecretFindingResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	o, r, err := g.repoOf(ctx, p, req.GetRepository())
	if err != nil {
		return nil, g.grpcErr(ctx, "ResolveSecretFinding", err)
	}
	// The finding must be this repo's: the store checks only its org.
	fs, err := g.API.cfg.Store.ListSecretFindings(ctx, p, o.ID, &r.ID, "")
	if err != nil {
		return nil, g.grpcErr(ctx, "ResolveSecretFinding", err)
	}
	found := false
	for _, f := range fs {
		found = found || f.ID == req.GetId()
	}
	if !found {
		return nil, status.Error(codes.NotFound, "no such finding in this repository")
	}
	if err := g.API.cfg.Store.ResolveSecretFinding(ctx, p, o.ID, req.GetId(), req.GetState()); err != nil {
		return nil, g.grpcErr(ctx, "ResolveSecretFinding", err)
	}
	return &adminv1.ResolveSecretFindingResponse{}, nil
}

// CreateBypassApproval implements adminv1.AdminServiceServer.
func (g *GRPC) CreateBypassApproval(ctx context.Context, req *adminv1.CreateBypassApprovalRequest) (*adminv1.CreateBypassApprovalResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	o, r, err := g.repoOf(ctx, p, req.GetRepository())
	if err != nil {
		return nil, g.grpcErr(ctx, "CreateBypassApproval", err)
	}
	ttl := 24 * time.Hour
	if d := req.GetExpiresIn(); d != nil {
		if ttl = d.AsDuration(); ttl <= 0 {
			return nil, status.Error(codes.InvalidArgument, "expires_in must be positive")
		}
	}
	id, expires, err := g.API.CreateBypassApproval(ctx, p, o.ID, r.ID, req.GetNote(), ttl)
	if err != nil {
		return nil, g.grpcErr(ctx, "CreateBypassApproval", err)
	}
	return &adminv1.CreateBypassApprovalResponse{Id: id, ExpiresAt: timestamppb.New(expires), PushOption: BypassApprovalOption + id}, nil
}
