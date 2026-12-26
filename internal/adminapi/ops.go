package adminapi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/placement"
	"github.com/hyperspike/gitdb/internal/transport"
)

// The org, repo and user operations, shared by the REST handlers and the gRPC AdminService
// (grpc.go). Permissions are checked in PostgreSQL, by the admin functions the store calls.

// ListOrgs lists the orgs actor can see.
func (a *API) ListOrgs(ctx context.Context, actor *auth.Principal) ([]Org, error) {
	orgs, err := a.cfg.Store.ListOrgs(ctx, actor)
	if orgs == nil {
		orgs = []Org{}
	}
	return orgs, err
}

// GetOrg returns org name if actor can see it (ListOrgs would list it), or ErrNotFound.
func (a *API) GetOrg(ctx context.Context, actor *auth.Principal, name string) (Org, error) {
	orgs, err := a.ListOrgs(ctx, actor)
	if err != nil {
		return Org{}, err
	}
	for _, o := range orgs {
		if o.Name == name {
			return o, nil
		}
	}
	return Org{}, fmt.Errorf("%w: no org %q", ErrNotFound, name)
}

// CreateOrg creates an org with the default protection level for its repos (standard when
// empty). Site admins only.
func (a *API) CreateOrg(ctx context.Context, actor *auth.Principal, name, level string) (Org, error) {
	if err := checkName("org", name); err != nil {
		return Org{}, err
	}
	if level == "" {
		level = "standard"
	}
	if !slices.Contains([]string{"standard", "restricted", "regulated"}, level) {
		return Org{}, bad("unknown protection level %q", level)
	}
	id, err := a.cfg.Store.CreateOrg(ctx, actor, name, level)
	if err != nil {
		return Org{}, err
	}
	return Org{ID: id, Name: name, DefaultProtectionLevel: level}, nil
}

// EraseUser erases principal id: its name, identities and credentials. Site admins only.
func (a *API) EraseUser(ctx context.Context, actor *auth.Principal, id int64) error {
	if id <= 0 {
		return bad("want a principal id")
	}
	return a.cfg.Store.ErasePrincipal(ctx, actor, id)
}

// EraseOrg starts erasing org; the reconciler finishes it. Site admins only.
func (a *API) EraseOrg(ctx context.Context, actor *auth.Principal, org string) (int64, error) {
	if org == "" {
		return 0, bad("want an org")
	}
	return a.cfg.Store.EraseOrg(ctx, actor, org)
}

// RestorePoint is a named point in PostgreSQL's WAL, and how far archiving had got when it
// was made: it can be restored once WALFile is archived.
type RestorePoint struct {
	LSN      string
	Timeline int32
	WALFile  string
	Created  time.Time
	// Archiving is false with archive_mode off.
	Archiving       bool
	LastArchivedWAL string     // "" before the first
	LastArchivedAt  *time.Time // nil before the first
	ArchiveFailed   int64
}

// WALArchive is how far WAL archiving has got.
type WALArchive struct {
	Archiving       bool
	LastArchivedWAL string
	LastArchivedAt  *time.Time
	ArchiveFailed   int64
	// CurrentWALFile holds the current WAL location ("" on a standby); equal to
	// LastArchivedWAL when everything written is archived.
	CurrentWALFile string
	Now            time.Time
}

// WALArchive says how far WAL archiving has got. Site admins only.
func (a *API) WALArchive(ctx context.Context, actor *auth.Principal) (WALArchive, error) {
	return a.cfg.Store.WALArchive(ctx, actor)
}

// CreateRestorePoint names the current point in gitdb's WAL, so a forge can restore gitdb and
// its own databases to one moment. Site admins only.
func (a *API) CreateRestorePoint(ctx context.Context, actor *auth.Principal, name string) (RestorePoint, error) {
	if name == "" {
		return RestorePoint{}, bad("want a name")
	}
	return a.cfg.Store.CreateRestorePoint(ctx, actor, name)
}

// CreateUser creates a user. Site admins only.
func (a *API) CreateUser(ctx context.Context, actor *auth.Principal, name string, siteAdmin bool) (User, error) {
	if err := checkName("user", name); err != nil {
		return User{}, err
	}
	id, err := a.cfg.Store.CreateUser(ctx, actor, name, siteAdmin)
	if err != nil {
		return User{}, err
	}
	return User{ID: id, Name: name, SiteAdmin: siteAdmin}, nil
}

// GetUser looks a user up by login. Site admins only.
func (a *API) GetUser(ctx context.Context, actor *auth.Principal, name string) (User, error) {
	return a.cfg.Store.GetUser(ctx, actor, name)
}

// ListRepos lists the repos of org actor can see.
func (a *API) ListRepos(ctx context.Context, actor *auth.Principal, org string) ([]Repo, error) {
	o, err := a.cfg.Store.OrgByName(ctx, org)
	if err != nil {
		return nil, err
	}
	repos, err := a.cfg.Store.ListRepos(ctx, actor, o.ID)
	if repos == nil {
		repos = []Repo{}
	}
	return repos, err
}

// CreateRepo allocates the replica set (replication_factor active nodes with a fresh heartbeat,
// spread over zones and hosts, then by free space: design §7, "Placement"), writes the repo and
// replicas rows, then creates the repo on each node. If any node fails, the repo is deleted
// again (ErrNoNodes) and the caller may retry.
func (a *API) CreateRepo(ctx context.Context, actor *auth.Principal, org, name string, public, wiki bool) (Repo, error) {
	o, err := a.cfg.Store.OrgByName(ctx, org)
	if err != nil {
		return Repo{}, err
	}
	if err := checkName("repo", name); err != nil {
		return Repo{}, err
	}
	nodes, err := a.liveNodes(ctx)
	if err != nil {
		return Repo{}, err
	}
	if len(nodes) < a.cfg.Replication {
		return Repo{}, fmt.Errorf("%w: %d live, %d needed", ErrNoNodes, len(nodes), a.cfg.Replication)
	}
	cands := make([]placement.Node, len(nodes))
	for i, n := range nodes {
		cands[i] = n.Placement()
	}
	picked := placement.Pick(cands, nil, a.cfg.Replication)
	chosen := make([]transport.NodeID, len(picked))
	for i, n := range picked {
		chosen[i] = transport.NodeID(n.ID)
	}
	path := o.Name + "/" + name
	id, wid, err := a.cfg.Store.CreateRepo(ctx, actor, o.ID, path, public, wiki, chosen)
	if err != nil {
		return Repo{}, err
	}
	for _, n := range chosen {
		for _, r := range []int64{id, wid} {
			if r == 0 {
				continue
			}
			err := a.createOnNode(ctx, n, transport.RepoID(r))
			if err == nil {
				continue
			}
			a.cfg.Log.WarnContext(ctx, "admin api: create repo on node failed; rolling back", "node", n, "repo", r, "err", err)
			// Deleting the repo deletes its wiki too.
			if derr := a.cfg.Store.DeleteRepo(context.WithoutCancel(ctx), actor, o.ID, id, true); derr != nil {
				a.cfg.Log.ErrorContext(ctx, "admin api: rollback of repo failed", "repo", id, "err", derr)
			}
			return Repo{}, fmt.Errorf("%w: node %s: %v", ErrNoNodes, n, err)
		}
	}
	out := Repo{ID: id, Path: path, PublicRead: public, ProtectionLevel: o.DefaultProtectionLevel}
	if wid != 0 {
		out.Wiki = path + WikiSuffix
	}
	return out, nil
}

// GetRepo returns the repo with id, or (id 0) path "org/name", if actor can see it; ErrNotFound
// otherwise, so a repo's existence doesn't leak.
func (a *API) GetRepo(ctx context.Context, actor *auth.Principal, id int64, path string) (Org, Repo, error) {
	var org int64
	switch {
	case id > 0:
		var err error
		if org, err = a.cfg.Store.RepoOrg(ctx, id); err != nil {
			return Org{}, Repo{}, err
		}
	default:
		name, _, ok := strings.Cut(path, "/")
		if !ok {
			return Org{}, Repo{}, bad("repository path must be org/name")
		}
		o, err := a.cfg.Store.OrgByName(ctx, name)
		if err != nil {
			return Org{}, Repo{}, err
		}
		org = o.ID
	}
	rp, err := a.cfg.Store.GetRepo(ctx, actor, org, id, path)
	if err != nil {
		return Org{}, Repo{}, err
	}
	name, _, _ := strings.Cut(rp.Path, "/")
	o, err := a.cfg.Store.OrgByName(ctx, name)
	return o, rp, err
}

// RenameRepo renames the repo (id, or path) within its org to name; the old path redirects
// for redirect (at most a year). Org admins.
func (a *API) RenameRepo(ctx context.Context, actor *auth.Principal, id int64, path, name string, redirect time.Duration) (Repo, error) {
	o, rp, err := a.GetRepo(ctx, actor, id, path)
	if err != nil {
		return Repo{}, err
	}
	return a.renameRepo1(ctx, actor, o, rp, name, redirect)
}

func (a *API) renameRepo1(ctx context.Context, actor *auth.Principal, o Org, rp Repo, name string, redirect time.Duration) (Repo, error) {
	if err := checkName("repo", name); err != nil {
		return Repo{}, err
	}
	if redirect < 0 || redirect > 366*24*time.Hour {
		return Repo{}, bad("redirect must be between 0 and a year")
	}
	path := o.Name + "/" + name
	if err := a.cfg.Store.RenameRepo(ctx, actor, o.ID, rp.ID, path, redirect); err != nil {
		return Repo{}, err
	}
	rp.Path = path
	return rp, nil
}

// DeleteRepo deletes the repo (id, or path): it can be restored for delete_grace, unless now
// asks for its replicas to be purged at once. Repo admins.
func (a *API) DeleteRepo(ctx context.Context, actor *auth.Principal, id int64, path string, now bool) error {
	o, rp, err := a.GetRepo(ctx, actor, id, path)
	if err != nil {
		return err
	}
	return a.cfg.Store.DeleteRepo(ctx, actor, o.ID, rp.ID, now)
}

// RestoreRepo brings back the deleted repo id of org, under its id, as name (default the name
// it had). Org admins.
func (a *API) RestoreRepo(ctx context.Context, actor *auth.Principal, org string, id int64, name string) (Repo, error) {
	o, err := a.cfg.Store.OrgByName(ctx, org)
	if err != nil {
		return Repo{}, err
	}
	path := ""
	if name != "" {
		if err := checkName("repo", name); err != nil {
			return Repo{}, err
		}
		path = o.Name + "/" + name
	}
	if _, err := a.cfg.Store.RestoreRepo(ctx, actor, o.ID, id, path); err != nil {
		return Repo{}, err
	}
	_, rp, err := a.GetRepo(ctx, actor, id, "")
	return rp, err
}

// ListDeletedRepos lists org's deleted repos, newest first. Org admins.
func (a *API) ListDeletedRepos(ctx context.Context, actor *auth.Principal, org string) ([]DeletedRepo, error) {
	o, err := a.cfg.Store.OrgByName(ctx, org)
	if err != nil {
		return nil, err
	}
	return a.cfg.Store.ListDeletedRepos(ctx, actor, o.ID)
}

// GetIssuer returns the OIDC issuer registered under this URL, if actor can list it.
func (a *API) GetIssuer(ctx context.Context, actor *auth.Principal, issuer string) (Issuer, error) {
	if issuer == "" {
		return Issuer{}, bad("issuer: its URL")
	}
	all, err := a.cfg.Store.ListIssuers(ctx, actor)
	if err != nil {
		return Issuer{}, err
	}
	for _, i := range all {
		if i.Kind == "oidc" && i.Issuer == issuer {
			return i, nil
		}
	}
	return Issuer{}, fmt.Errorf("%w: no issuer %q", ErrNotFound, issuer)
}

// LinkIdentity links (issuer, subject), the issuer named by its URL, to user. Site admins.
func (a *API) LinkIdentity(ctx context.Context, actor *auth.Principal, user, issuer, subject string) error {
	if user == "" || subject == "" {
		return bad("want user, issuer and subject")
	}
	iss, err := a.GetIssuer(ctx, actor, issuer)
	if err != nil {
		return err
	}
	pid, err := a.cfg.Store.PrincipalID(ctx, actor, user)
	if err != nil {
		return err
	}
	return a.cfg.Store.LinkIdentity(ctx, actor, pid, iss.ID, subject)
}

// UnlinkIdentity removes the link of (issuer, subject), the issuer named by its URL. Site
// admins.
func (a *API) UnlinkIdentity(ctx context.Context, actor *auth.Principal, issuer, subject string) error {
	if subject == "" {
		return bad("want issuer and subject")
	}
	iss, err := a.GetIssuer(ctx, actor, issuer)
	if err != nil {
		return err
	}
	return a.cfg.Store.UnlinkIdentity(ctx, actor, iss.ID, subject)
}

// offer offers rp, in o, to the org toOrg as name (default its own) for ttl (default 7 days,
// between a minute and 30 days); it returns the path in toOrg and the ttl. The repo is
// read-only until the transfer finishes or is cancelled. Admins of o.
func (a *API) offer(ctx context.Context, actor *auth.Principal, o Org, rp Repo, toOrg, name string, ttl time.Duration) (string, time.Duration, error) {
	if name == "" {
		name = strings.TrimPrefix(rp.Path, o.Name+"/")
	}
	if err := checkName("org", toOrg); err != nil {
		return "", 0, err
	}
	if err := checkName("repo", name); err != nil {
		return "", 0, err
	}
	if ttl == 0 {
		ttl = 7 * 24 * time.Hour
	}
	if ttl < time.Minute || ttl > 30*24*time.Hour {
		return "", 0, bad("expiry must be between a minute and 30 days")
	}
	path := toOrg + "/" + name
	return path, ttl, a.cfg.Store.OfferTransfer(ctx, actor, o.ID, rp.ID, path, ttl)
}

// OfferTransfer offers the repo (id, or path) to toOrg, as name, for ttl (see offer), and
// returns the pending transfer.
func (a *API) OfferTransfer(ctx context.Context, actor *auth.Principal, id int64, path, toOrg, name string, ttl time.Duration) (Transfer, error) {
	o, rp, err := a.GetRepo(ctx, actor, id, path)
	if err != nil {
		return Transfer{}, err
	}
	if _, _, err := a.offer(ctx, actor, o, rp, toOrg, name, ttl); err != nil {
		return Transfer{}, err
	}
	ts, err := a.cfg.Store.ListTransfers(ctx, actor, o.ID)
	if err != nil {
		return Transfer{}, err
	}
	for _, t := range ts {
		if t.RepoID == rp.ID {
			return t, nil
		}
	}
	return Transfer{}, fmt.Errorf("transfer of repo %d not listed after offering it", rp.ID)
}

// ListTransfers lists org's pending transfers, either way. Org admins.
func (a *API) ListTransfers(ctx context.Context, actor *auth.Principal, org string) ([]Transfer, error) {
	o, err := a.cfg.Store.OrgByName(ctx, org)
	if err != nil {
		return nil, err
	}
	return a.cfg.Store.ListTransfers(ctx, actor, o.ID)
}

// AcceptTransfer accepts the transfer of repo into org, the receiving org. Its admins.
func (a *API) AcceptTransfer(ctx context.Context, actor *auth.Principal, org string, repo int64) error {
	o, err := a.cfg.Store.OrgByName(ctx, org)
	if err != nil {
		return err
	}
	return a.cfg.Store.AcceptTransfer(ctx, actor, o.ID, repo)
}

// CancelTransfer withdraws or declines the transfer of repo, from either org. Its admins.
func (a *API) CancelTransfer(ctx context.Context, actor *auth.Principal, org string, repo int64) error {
	o, err := a.cfg.Store.OrgByName(ctx, org)
	if err != nil {
		return err
	}
	return a.cfg.Store.CancelTransfer(ctx, actor, o.ID, repo)
}
