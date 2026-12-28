package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/keys"
)

// GRPC serves gitdb.admin.v1.AdminService from the same operations as the REST handlers. The
// router registers it on the public API listener; Authenticate is its credential check, which
// answers with gRPC status errors.
type GRPC struct {
	adminv1.UnimplementedAdminServiceServer
	API          *API
	Authenticate func(ctx context.Context) (context.Context, *auth.Principal, error)
}

var _ adminv1.AdminServiceServer = (*GRPC)(nil)

func (g *GRPC) actor(ctx context.Context) (context.Context, *auth.Principal, error) {
	ctx, p, err := g.Authenticate(ctx)
	if err != nil {
		return ctx, nil, err
	}
	if p == nil {
		return ctx, nil, status.Error(codes.Unauthenticated, "authentication required")
	}
	if p.ScopedWithoutCredential() {
		return ctx, nil, status.Error(codes.PermissionDenied, "a scoped credential cannot administer")
	}
	if reason, ro := g.API.readOnly(ctx); ro {
		if m, _ := grpc.Method(ctx); !ReadOnlyAllowedRPC(m[strings.LastIndexByte(m, '/')+1:]) {
			return ctx, nil, status.Error(codes.Unavailable, ReadOnlyMessage(reason))
		}
	}
	return ctx, p, nil
}

// grpcErr maps the API's errors to gRPC codes, as statusOf does to HTTP.
func (g *GRPC) grpcErr(ctx context.Context, method string, err error) error {
	if err == nil {
		return nil
	}
	var he *httpError
	switch {
	case errors.As(err, &he) && he.status == http.StatusBadRequest:
		return status.Error(codes.InvalidArgument, he.msg)
	case errors.As(err, &he):
		return status.Error(codes.Unknown, he.msg)
	case errors.Is(err, ErrForbidden):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, ErrNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, ErrConflict):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, ErrState):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, ErrNoNodes):
		return status.Error(codes.Unavailable, err.Error())
	}
	g.API.cfg.Log.ErrorContext(ctx, "admin grpc", "method", method, "err", err)
	return status.Error(codes.Internal, "internal error")
}

func orgPB(o Org) *adminv1.Org {
	return &adminv1.Org{Id: o.ID, Name: o.Name, DefaultProtectionLevel: o.DefaultProtectionLevel}
}

func repoPB(r Repo) *adminv1.Repo {
	return &adminv1.Repo{Id: r.ID, Path: r.Path, PublicRead: r.PublicRead, ProtectionLevel: r.ProtectionLevel, Generation: r.Generation,
		Wiki: r.Wiki, WikiOf: r.WikiOf}
}

func userPB(u User) *adminv1.User {
	return &adminv1.User{Id: u.ID, Name: u.Name, SiteAdmin: u.SiteAdmin, Disabled: u.Disabled}
}

func repoRef(r *gitv1.Repository) (int64, string, error) {
	switch {
	case r.GetId() > 0:
		return r.GetId(), "", nil
	case r.GetPath() != "":
		return 0, r.GetPath(), nil
	}
	return 0, "", status.Error(codes.InvalidArgument, "repository: an id or an org/name path")
}

// CreateOrg implements adminv1.AdminServiceServer.
func (g *GRPC) CreateOrg(ctx context.Context, req *adminv1.CreateOrgRequest) (*adminv1.CreateOrgResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	o, err := g.API.CreateOrg(ctx, p, req.GetName(), req.GetDefaultProtectionLevel())
	if err != nil {
		return nil, g.grpcErr(ctx, "CreateOrg", err)
	}
	return &adminv1.CreateOrgResponse{Org: orgPB(o)}, nil
}

// GetOrg implements adminv1.AdminServiceServer.
func (g *GRPC) GetOrg(ctx context.Context, req *adminv1.GetOrgRequest) (*adminv1.GetOrgResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	o, err := g.API.GetOrg(ctx, p, req.GetName())
	if err != nil {
		return nil, g.grpcErr(ctx, "GetOrg", err)
	}
	return &adminv1.GetOrgResponse{Org: orgPB(o)}, nil
}

// ListOrgs implements adminv1.AdminServiceServer.
func (g *GRPC) ListOrgs(ctx context.Context, _ *adminv1.ListOrgsRequest) (*adminv1.ListOrgsResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	orgs, err := g.API.ListOrgs(ctx, p)
	if err != nil {
		return nil, g.grpcErr(ctx, "ListOrgs", err)
	}
	out := &adminv1.ListOrgsResponse{}
	for _, o := range orgs {
		out.Orgs = append(out.Orgs, orgPB(o))
	}
	return out, nil
}

// CreateRepo implements adminv1.AdminServiceServer.
func (g *GRPC) CreateRepo(ctx context.Context, req *adminv1.CreateRepoRequest) (*adminv1.CreateRepoResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	r, err := g.API.CreateRepo(ctx, p, req.GetOrg(), req.GetName(), req.GetPublicRead(), req.GetWithWiki())
	if err != nil {
		return nil, g.grpcErr(ctx, "CreateRepo", err)
	}
	return &adminv1.CreateRepoResponse{Repo: repoPB(r)}, nil
}

// GetRepo implements adminv1.AdminServiceServer.
func (g *GRPC) GetRepo(ctx context.Context, req *adminv1.GetRepoRequest) (*adminv1.GetRepoResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, path, err := repoRef(req.GetRepository())
	if err != nil {
		return nil, err
	}
	_, r, err := g.API.GetRepo(ctx, p, id, path)
	if err != nil {
		return nil, g.grpcErr(ctx, "GetRepo", err)
	}
	return &adminv1.GetRepoResponse{Repo: repoPB(r)}, nil
}

// ListRepos implements adminv1.AdminServiceServer.
func (g *GRPC) ListRepos(ctx context.Context, req *adminv1.ListReposRequest) (*adminv1.ListReposResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	repos, err := g.API.ListRepos(ctx, p, req.GetOrg())
	if err != nil {
		return nil, g.grpcErr(ctx, "ListRepos", err)
	}
	out := &adminv1.ListReposResponse{}
	for _, r := range repos {
		out.Repos = append(out.Repos, repoPB(r))
	}
	return out, nil
}

// RenameRepo implements adminv1.AdminServiceServer.
func (g *GRPC) RenameRepo(ctx context.Context, req *adminv1.RenameRepoRequest) (*adminv1.RenameRepoResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, path, err := repoRef(req.GetRepository())
	if err != nil {
		return nil, err
	}
	r, err := g.API.RenameRepo(ctx, p, id, path, req.GetName(), req.GetRedirect().AsDuration())
	if err != nil {
		return nil, g.grpcErr(ctx, "RenameRepo", err)
	}
	return &adminv1.RenameRepoResponse{Repo: repoPB(r)}, nil
}

// DeleteRepo implements adminv1.AdminServiceServer.
func (g *GRPC) DeleteRepo(ctx context.Context, req *adminv1.DeleteRepoRequest) (*adminv1.DeleteRepoResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, path, err := repoRef(req.GetRepository())
	if err != nil {
		return nil, err
	}
	if err := g.API.DeleteRepo(ctx, p, id, path, req.GetNow()); err != nil {
		return nil, g.grpcErr(ctx, "DeleteRepo", err)
	}
	return &adminv1.DeleteRepoResponse{}, nil
}

// EraseUser implements adminv1.AdminServiceServer.
func (g *GRPC) EraseUser(ctx context.Context, req *adminv1.EraseUserRequest) (*adminv1.EraseUserResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if err := g.API.EraseUser(ctx, p, req.GetId()); err != nil {
		return nil, g.grpcErr(ctx, "EraseUser", err)
	}
	return &adminv1.EraseUserResponse{}, nil
}

// EraseOrg implements adminv1.AdminServiceServer.
func (g *GRPC) EraseOrg(ctx context.Context, req *adminv1.EraseOrgRequest) (*adminv1.EraseOrgResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, err := g.API.EraseOrg(ctx, p, req.GetOrg())
	if err != nil {
		return nil, g.grpcErr(ctx, "EraseOrg", err)
	}
	return &adminv1.EraseOrgResponse{OrgId: id}, nil
}

// GetWALArchive implements adminv1.AdminServiceServer.
func (g *GRPC) GetWALArchive(ctx context.Context, _ *adminv1.GetWALArchiveRequest) (*adminv1.GetWALArchiveResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	w, err := g.API.WALArchive(ctx, p)
	if err != nil {
		return nil, g.grpcErr(ctx, "GetWALArchive", err)
	}
	out := &adminv1.GetWALArchiveResponse{Archiving: w.Archiving, LastArchivedWal: w.LastArchivedWAL,
		ArchiveFailed: w.ArchiveFailed, CurrentWalFile: w.CurrentWALFile, Now: timestamppb.New(w.Now)}
	if w.LastArchivedAt != nil {
		out.LastArchivedAt = timestamppb.New(*w.LastArchivedAt)
	}
	return out, nil
}

// CreateRestorePoint implements adminv1.AdminServiceServer.
func (g *GRPC) CreateRestorePoint(ctx context.Context, req *adminv1.CreateRestorePointRequest) (*adminv1.CreateRestorePointResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	rp, err := g.API.CreateRestorePoint(ctx, p, req.GetName())
	if err != nil {
		return nil, g.grpcErr(ctx, "CreateRestorePoint", err)
	}
	out := &adminv1.CreateRestorePointResponse{Lsn: rp.LSN, Timeline: rp.Timeline, WalFile: rp.WALFile,
		CreatedAt: timestamppb.New(rp.Created), Archiving: rp.Archiving, LastArchivedWal: rp.LastArchivedWAL,
		ArchiveFailed: rp.ArchiveFailed}
	if rp.LastArchivedAt != nil {
		out.LastArchivedAt = timestamppb.New(*rp.LastArchivedAt)
	}
	return out, nil
}

// CreateUser implements adminv1.AdminServiceServer.
func (g *GRPC) CreateUser(ctx context.Context, req *adminv1.CreateUserRequest) (*adminv1.CreateUserResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	u, err := g.API.CreateUser(ctx, p, req.GetName(), req.GetSiteAdmin())
	if err != nil {
		return nil, g.grpcErr(ctx, "CreateUser", err)
	}
	return &adminv1.CreateUserResponse{User: userPB(u)}, nil
}

// GetUser implements adminv1.AdminServiceServer.
func (g *GRPC) GetUser(ctx context.Context, req *adminv1.GetUserRequest) (*adminv1.GetUserResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	u, err := g.API.GetUser(ctx, p, req.GetName())
	if err != nil {
		return nil, g.grpcErr(ctx, "GetUser", err)
	}
	return &adminv1.GetUserResponse{User: userPB(u)}, nil
}

func issuerPB(i Issuer) *adminv1.Issuer {
	return &adminv1.Issuer{Id: i.ID, Issuer: i.Issuer, Audience: i.Audience, Login: i.Login,
		UserTokens: i.UserTokens, AutoProvision: i.AutoProvision, Disabled: i.Disabled, JwksUrl: i.JWKSURL, CaPem: i.CAPEM}
}

// GetIssuer implements adminv1.AdminServiceServer.
func (g *GRPC) GetIssuer(ctx context.Context, req *adminv1.GetIssuerRequest) (*adminv1.GetIssuerResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	i, err := g.API.GetIssuer(ctx, p, req.GetIssuer())
	if err != nil {
		return nil, g.grpcErr(ctx, "GetIssuer", err)
	}
	return &adminv1.GetIssuerResponse{Issuer: issuerPB(i)}, nil
}

// LinkIdentity implements adminv1.AdminServiceServer.
func (g *GRPC) LinkIdentity(ctx context.Context, req *adminv1.LinkIdentityRequest) (*adminv1.LinkIdentityResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if err := g.API.LinkIdentity(ctx, p, req.GetUser(), req.GetIssuer(), req.GetSubject()); err != nil {
		return nil, g.grpcErr(ctx, "LinkIdentity", err)
	}
	return &adminv1.LinkIdentityResponse{Identity: &adminv1.Identity{User: req.GetUser(), Issuer: req.GetIssuer(), Subject: req.GetSubject()}}, nil
}

// UnlinkIdentity implements adminv1.AdminServiceServer.
func (g *GRPC) UnlinkIdentity(ctx context.Context, req *adminv1.UnlinkIdentityRequest) (*adminv1.UnlinkIdentityResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if err := g.API.UnlinkIdentity(ctx, p, req.GetIssuer(), req.GetSubject()); err != nil {
		return nil, g.grpcErr(ctx, "UnlinkIdentity", err)
	}
	return &adminv1.UnlinkIdentityResponse{}, nil
}

// ForkRepo implements adminv1.AdminServiceServer.
func (g *GRPC) ForkRepo(ctx context.Context, req *adminv1.ForkRepoRequest) (*adminv1.ForkRepoResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, path, err := repoRef(req.GetRepository())
	if err != nil {
		return nil, err
	}
	fp, src, err := g.API.ForkRepo(ctx, p, id, path, req.GetOrg(), req.GetName())
	if err != nil {
		return nil, g.grpcErr(ctx, "ForkRepo", err)
	}
	return &adminv1.ForkRepoResponse{Repo: repoPB(fp.Repo), ForkedFrom: src.Path, Pool: fp.Pool}, nil
}

// DetachFork implements adminv1.AdminServiceServer.
func (g *GRPC) DetachFork(ctx context.Context, req *adminv1.DetachForkRequest) (*adminv1.DetachForkResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, path, err := repoRef(req.GetRepository())
	if err != nil {
		return nil, err
	}
	if err := g.API.DetachFork(ctx, p, id, path); err != nil {
		return nil, g.grpcErr(ctx, "DetachFork", err)
	}
	return &adminv1.DetachForkResponse{}, nil
}

func transferPB(t Transfer) *adminv1.Transfer {
	out := &adminv1.Transfer{RepoId: t.RepoID, FromOrg: t.FromOrg, ToOrg: t.ToOrg, FromPath: t.FromPath, ToPath: t.ToPath,
		OfferedAt: timestamppb.New(t.OfferedAt), ExpiresAt: timestamppb.New(t.ExpiresAt), LastError: t.LastError}
	if t.AcceptedAt != nil {
		out.AcceptedAt = timestamppb.New(*t.AcceptedAt)
	}
	return out
}

// OfferTransfer implements adminv1.AdminServiceServer.
func (g *GRPC) OfferTransfer(ctx context.Context, req *adminv1.OfferTransferRequest) (*adminv1.OfferTransferResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, path, err := repoRef(req.GetRepository())
	if err != nil {
		return nil, err
	}
	t, err := g.API.OfferTransfer(ctx, p, id, path, req.GetToOrg(), req.GetName(), req.GetExpires().AsDuration())
	if err != nil {
		return nil, g.grpcErr(ctx, "OfferTransfer", err)
	}
	return &adminv1.OfferTransferResponse{Transfer: transferPB(t)}, nil
}

// ListTransfers implements adminv1.AdminServiceServer.
func (g *GRPC) ListTransfers(ctx context.Context, req *adminv1.ListTransfersRequest) (*adminv1.ListTransfersResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	ts, err := g.API.ListTransfers(ctx, p, req.GetOrg())
	if err != nil {
		return nil, g.grpcErr(ctx, "ListTransfers", err)
	}
	out := &adminv1.ListTransfersResponse{}
	for _, t := range ts {
		out.Transfers = append(out.Transfers, transferPB(t))
	}
	return out, nil
}

// AcceptTransfer implements adminv1.AdminServiceServer.
func (g *GRPC) AcceptTransfer(ctx context.Context, req *adminv1.AcceptTransferRequest) (*adminv1.AcceptTransferResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetRepoId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "repo_id: the transferred repo's id")
	}
	if err := g.API.AcceptTransfer(ctx, p, req.GetOrg(), req.GetRepoId()); err != nil {
		return nil, g.grpcErr(ctx, "AcceptTransfer", err)
	}
	return &adminv1.AcceptTransferResponse{}, nil
}

// CancelTransfer implements adminv1.AdminServiceServer.
func (g *GRPC) CancelTransfer(ctx context.Context, req *adminv1.CancelTransferRequest) (*adminv1.CancelTransferResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetRepoId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "repo_id: the transferred repo's id")
	}
	if err := g.API.CancelTransfer(ctx, p, req.GetOrg(), req.GetRepoId()); err != nil {
		return nil, g.grpcErr(ctx, "CancelTransfer", err)
	}
	return &adminv1.CancelTransferResponse{}, nil
}

// RestoreRepo implements adminv1.AdminServiceServer.
func (g *GRPC) RestoreRepo(ctx context.Context, req *adminv1.RestoreRepoRequest) (*adminv1.RestoreRepoResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if req.GetRepoId() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "repo_id: the deleted repo's id")
	}
	r, err := g.API.RestoreRepo(ctx, p, req.GetOrg(), req.GetRepoId(), req.GetName())
	if err != nil {
		return nil, g.grpcErr(ctx, "RestoreRepo", err)
	}
	return &adminv1.RestoreRepoResponse{Repo: repoPB(r)}, nil
}

// ListDeletedRepos implements adminv1.AdminServiceServer.
func (g *GRPC) ListDeletedRepos(ctx context.Context, req *adminv1.ListDeletedReposRequest) (*adminv1.ListDeletedReposResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	ds, err := g.API.ListDeletedRepos(ctx, p, req.GetOrg())
	if err != nil {
		return nil, g.grpcErr(ctx, "ListDeletedRepos", err)
	}
	out := &adminv1.ListDeletedReposResponse{}
	for _, d := range ds {
		out.Repos = append(out.Repos, &adminv1.DeletedRepo{Id: d.ID, Path: d.Path, DeletedAt: timestamppb.New(d.DeletedAt), Restorable: d.Restorable})
	}
	return out, nil
}

// ListSigningKeys implements adminv1.AdminServiceServer (M6.G1).
func (g *GRPC) ListSigningKeys(ctx context.Context, req *adminv1.ListSigningKeysRequest) (*adminv1.ListSigningKeysResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	s := g.API.cfg.Signer
	if s == nil {
		return &adminv1.ListSigningKeysResponse{}, nil
	}
	names := map[int64]string{}
	var orgs []int64
	if req.GetOrg() != "" {
		o, err := g.API.cfg.Store.OrgByName(ctx, req.GetOrg())
		if err != nil {
			return nil, g.grpcErr(ctx, "ListSigningKeys", err)
		}
		orgs, names[o.ID] = []int64{o.ID}, o.Name
	} else {
		if orgs, err = s.Orgs(ctx); err != nil {
			return nil, g.grpcErr(ctx, "ListSigningKeys", err)
		}
		visible, err := g.API.cfg.Store.ListOrgs(ctx, p)
		if err != nil {
			return nil, g.grpcErr(ctx, "ListSigningKeys", err)
		}
		for _, o := range visible {
			names[o.ID] = o.Name
		}
	}
	out := &adminv1.ListSigningKeysResponse{Signing: true}
	for _, org := range append([]int64{0}, orgs...) {
		ks, err := s.Keys(ctx, org)
		if err != nil {
			g.API.cfg.Log.WarnContext(ctx, "admin: list signing keys", "org", org, "err", err)
			return nil, status.Error(codes.Unavailable, "the signing keys can't be read; retry")
		}
		for _, k := range ks {
			pub, err := ssh.NewPublicKey(k.Public)
			if err != nil {
				return nil, g.grpcErr(ctx, "ListSigningKeys", err)
			}
			pb := signingKeyPB(k, pub, names[k.Org])
			pb.OpenpgpPublicKey = g.API.pgpKey(ctx, s, k, names[k.Org])
			out.Keys = append(out.Keys, pb)
		}
	}
	return out, nil
}

func signingKeyPB(k keys.SigningKey, pub ssh.PublicKey, org string) *adminv1.SigningKey {
	ak, _ := keys.SSHAuthorizedKey(k)
	return &adminv1.SigningKey{Name: k.Name, OrgId: k.Org, Org: org, Version: int32(k.Version), // #nosec G115 -- key versions
		PublicKey: ak, Fingerprint: ssh.FingerprintSHA256(pub), Created: timestamppb.New(k.Created),
		OpenpgpFingerprint: keys.PGPFingerprint(k)}
}

// pgpKey is k's certified OpenPGP public key, or empty when this router's signer can't
// certify it (its token may not sign).
func (a *API) pgpKey(ctx context.Context, s keys.Signer, k keys.SigningKey, org string) string {
	uid := "gitdb"
	if k.Org != 0 {
		if org == "" {
			org = fmt.Sprintf("org %d", k.Org)
		}
		uid = "gitdb (" + org + ")"
	}
	id := fmt.Sprintf("%s/%d/%s", k.Name, k.Version, uid)
	if v, ok := a.pgpKeys.Load(id); ok {
		return v.(string)
	}
	b, err := keys.PGPPublicKey(ctx, s, k, uid)
	if err != nil {
		a.cfg.Log.DebugContext(ctx, "admin: can't certify the OpenPGP signing key", "key", id, "err", err)
		return ""
	}
	a.pgpKeys.Store(id, string(b))
	return string(b)
}

// RotateSigningKey implements adminv1.AdminServiceServer (M6.G1).
func (g *GRPC) RotateSigningKey(ctx context.Context, req *adminv1.RotateSigningKeyRequest) (*adminv1.RotateSigningKeyResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	ka, ok := g.API.cfg.Signer.(keys.KeyAdmin)
	if !ok {
		return nil, status.Error(codes.FailedPrecondition, "this router has no signing_keys to rotate")
	}
	var org int64
	if req.GetOrg() != "" {
		o, err := g.API.cfg.Store.OrgByName(ctx, req.GetOrg())
		if err != nil {
			return nil, g.grpcErr(ctx, "RotateSigningKey", err)
		}
		org = o.ID
	}
	if err := g.API.cfg.Store.AuthorizeSigningKey(ctx, p, org); err != nil {
		return nil, g.grpcErr(ctx, "RotateSigningKey", err)
	}
	k, err := ka.RotateKey(ctx, org)
	if err != nil {
		g.API.cfg.Log.WarnContext(ctx, "admin: rotate signing key", "org", org, "err", err)
		return nil, status.Error(codes.Unavailable, "the signing key can't be rotated; check the routers' signing token may create and rotate keys, and retry")
	}
	pub, err := ssh.NewPublicKey(k.Public)
	if err != nil {
		return nil, g.grpcErr(ctx, "RotateSigningKey", err)
	}
	return &adminv1.RotateSigningKeyResponse{Key: signingKeyPB(k, pub, req.GetOrg())}, nil
}

// SetOrgSigningMode implements adminv1.AdminServiceServer (M6.G1).
func (g *GRPC) SetOrgSigningMode(ctx context.Context, req *adminv1.SetOrgSigningModeRequest) (*adminv1.SetOrgSigningModeResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	switch req.GetMode() {
	case "", "required", "best_effort", "off":
	default:
		return nil, status.Errorf(codes.InvalidArgument, "mode %q: want required, best_effort, off or empty", req.GetMode())
	}
	o, err := g.API.cfg.Store.OrgByName(ctx, req.GetOrg())
	if err != nil {
		return nil, g.grpcErr(ctx, "SetOrgSigningMode", err)
	}
	if err := g.API.cfg.Store.SetOrgSigningMode(ctx, p, o.ID, req.GetMode()); err != nil {
		return nil, g.grpcErr(ctx, "SetOrgSigningMode", err)
	}
	return &adminv1.SetOrgSigningModeResponse{}, nil
}

// SetOrgSigningFormat implements adminv1.AdminServiceServer (M6.G1).
func (g *GRPC) SetOrgSigningFormat(ctx context.Context, req *adminv1.SetOrgSigningFormatRequest) (*adminv1.SetOrgSigningFormatResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	switch req.GetFormat() {
	case "", "ssh", "openpgp":
	default:
		return nil, status.Errorf(codes.InvalidArgument, "format %q: want ssh, openpgp or empty", req.GetFormat())
	}
	o, err := g.API.cfg.Store.OrgByName(ctx, req.GetOrg())
	if err != nil {
		return nil, g.grpcErr(ctx, "SetOrgSigningFormat", err)
	}
	if err := g.API.cfg.Store.SetOrgSigningFormat(ctx, p, o.ID, req.GetFormat()); err != nil {
		return nil, g.grpcErr(ctx, "SetOrgSigningFormat", err)
	}
	return &adminv1.SetOrgSigningFormatResponse{}, nil
}

func scopePB(raw []byte) *adminv1.CredentialScope {
	var s tokenScope
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &s)
	}
	return &adminv1.CredentialScope{RepositoryIds: s.Repos, MaxRole: s.MaxRole, RefPatterns: s.RefPatterns}
}

func sshKeyPB(k SSHKey) *adminv1.SSHKey {
	out := &adminv1.SSHKey{Id: k.ID, PublicKey: k.PublicKey, Fingerprint: k.Fingerprint, Scope: scopePB(k.Scope),
		Description: k.Description, CreatedAt: timestamppb.New(k.CreatedAt)}
	if k.LastUsedAt != nil {
		out.LastUsedAt = timestamppb.New(*k.LastUsedAt)
	}
	return out
}

// AddSSHKey implements adminv1.AdminServiceServer.
func (g *GRPC) AddSSHKey(ctx context.Context, req *adminv1.AddSSHKeyRequest) (*adminv1.AddSSHKeyResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	var scope *tokenScope
	if s := req.GetScope(); s != nil {
		scope = &tokenScope{Repos: s.GetRepositoryIds(), MaxRole: s.GetMaxRole(), RefPatterns: s.GetRefPatterns()}
	}
	k, err := g.API.AddSSHKey(ctx, p, req.GetPrincipal(), req.GetPublicKey(), scope, req.GetDescription())
	if err != nil {
		return nil, g.grpcErr(ctx, "AddSSHKey", err)
	}
	return &adminv1.AddSSHKeyResponse{Key: sshKeyPB(k)}, nil
}

// ListSSHKeys implements adminv1.AdminServiceServer.
func (g *GRPC) ListSSHKeys(ctx context.Context, req *adminv1.ListSSHKeysRequest) (*adminv1.ListSSHKeysResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := g.API.ListSSHKeys(ctx, p, req.GetPrincipal())
	if err != nil {
		return nil, g.grpcErr(ctx, "ListSSHKeys", err)
	}
	out := &adminv1.ListSSHKeysResponse{Keys: make([]*adminv1.SSHKey, 0, len(keys))}
	for _, k := range keys {
		out.Keys = append(out.Keys, sshKeyPB(k))
	}
	return out, nil
}

// AddSSHCA implements adminv1.AdminServiceServer.
func (g *GRPC) AddSSHCA(ctx context.Context, req *adminv1.AddSSHCARequest) (*adminv1.AddSSHCAResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	id, fp, err := g.API.AddSSHCA(ctx, p, req.GetPublicKey(), req.GetPrincipalPattern(), req.GetOrg())
	if err != nil {
		return nil, g.grpcErr(ctx, "AddSSHCA", err)
	}
	return &adminv1.AddSSHCAResponse{Id: id, Fingerprint: fp}, nil
}

// DisableSSHCA implements adminv1.AdminServiceServer.
func (g *GRPC) DisableSSHCA(ctx context.Context, req *adminv1.DisableSSHCARequest) (*adminv1.DisableSSHCAResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if err := g.API.DisableSSHCA(ctx, p, req.GetId()); err != nil {
		return nil, g.grpcErr(ctx, "DisableSSHCA", err)
	}
	return &adminv1.DisableSSHCAResponse{}, nil
}

// RevokeSSHKey implements adminv1.AdminServiceServer.
func (g *GRPC) RevokeSSHKey(ctx context.Context, req *adminv1.RevokeSSHKeyRequest) (*adminv1.RevokeSSHKeyResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	if err := g.API.RevokeSSHKey(ctx, p, req.GetId()); err != nil {
		return nil, g.grpcErr(ctx, "RevokeSSHKey", err)
	}
	return &adminv1.RevokeSSHKeyResponse{}, nil
}

func instancePB(m Instance) *adminv1.InstanceMode {
	out := &adminv1.InstanceMode{ReadOnly: m.ReadOnly, Reason: m.Reason, Source: m.Source, SetBy: m.SetBy}
	if !m.Since.IsZero() {
		out.Since = timestamppb.New(m.Since)
	}
	return out
}

// SetReadOnly implements adminv1.AdminServiceServer.
func (g *GRPC) SetReadOnly(ctx context.Context, req *adminv1.SetReadOnlyRequest) (*adminv1.SetReadOnlyResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	m, err := g.API.SetReadOnly(ctx, p, req.GetReadOnly(), req.GetReason(), req.GetSource(), req.GetForce())
	if err != nil {
		return nil, g.grpcErr(ctx, "SetReadOnly", err)
	}
	return &adminv1.SetReadOnlyResponse{Mode: instancePB(m)}, nil
}

// GetVersion implements adminv1.AdminServiceServer.
func (g *GRPC) GetVersion(ctx context.Context, _ *adminv1.GetVersionRequest) (*adminv1.GetVersionResponse, error) {
	ctx, p, err := g.actor(ctx)
	if err != nil {
		return nil, err
	}
	v, err := g.API.Version(ctx, p)
	if err != nil {
		return nil, g.grpcErr(ctx, "GetVersion", err)
	}
	return &adminv1.GetVersionResponse{Version: v.Version, Revision: v.Revision, BinarySchemaVersion: v.BinarySchema,
		SchemaVersion: v.SchemaVersion, MinBinary: v.MinBinary, Mode: instancePB(v.Instance)}, nil
}
