package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/ssh"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/transport"
)

// AdminStore is adminapi.Store over PostgreSQL, run as gitdb_router. Every write is a call to
// one of migration 0003's SECURITY DEFINER functions, which check authority and audit.
type AdminStore struct{ Pool *pgxpool.Pool }

var _ adminapi.Store = AdminStore{}

// adminErr maps the definer functions' SQLSTATEs onto the API's errors.
func adminErr(err error) error {
	var pe *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		return adminapi.ErrNotFound
	case errors.As(err, &pe):
		switch pe.Code {
		case "42501":
			return fmt.Errorf("%w: %s", adminapi.ErrForbidden, pe.Message)
		case "P0002":
			return fmt.Errorf("%w: %s", adminapi.ErrNotFound, pe.Message)
		case "23505":
			return adminapi.ErrConflict
		case "55000", "55006": // object_not_in_prerequisite_state, object_in_use
			return fmt.Errorf("%w: %s", adminapi.ErrState, pe.Message)
		case "23514", "23503", "22023", "22P02":
			return fmt.Errorf("%w: %s", adminapi.ErrInvalid, pe.Message)
		}
	}
	return err
}

func cred(p *auth.Principal) *int64 {
	if p.CredentialID == 0 {
		return nil
	}
	return &p.CredentialID
}

func (s AdminStore) scalar(ctx context.Context, sql string, args ...any) (int64, error) {
	var id int64
	return id, adminErr(s.Pool.QueryRow(ctx, sql, args...).Scan(&id))
}

func (s AdminStore) inOrg(ctx context.Context, org int64, fn func(pgx.Tx) error) error {
	return adminErr(SecureTx(ctx, s.Pool, org, fn))
}

// OrgByName implements adminapi.Store.
func (s AdminStore) OrgByName(ctx context.Context, name string) (adminapi.Org, error) {
	o := adminapi.Org{Name: name}
	err := s.Pool.QueryRow(ctx, `SELECT id, default_protection_level FROM orgs WHERE name = $1 AND erased_at IS NULL`, name).
		Scan(&o.ID, &o.DefaultProtectionLevel)
	return o, adminErr(err)
}

// ListOrgs implements adminapi.Store.
func (s AdminStore) ListOrgs(ctx context.Context, actor *auth.Principal) ([]adminapi.Org, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, name, default_protection_level FROM gitdb.admin_list_orgs($1, $2)`, actor.ID, cred(actor))
	if err != nil {
		return nil, adminErr(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.Org, error) {
		var o adminapi.Org
		return o, r.Scan(&o.ID, &o.Name, &o.DefaultProtectionLevel)
	})
	return out, adminErr(err)
}

// CreateOrg implements adminapi.Store.
func (s AdminStore) CreateOrg(ctx context.Context, actor *auth.Principal, name, level string) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_create_org($1, $2, $3, $4)`, actor.ID, cred(actor), name, level)
}

// PrincipalID implements adminapi.Store.
func (s AdminStore) PrincipalID(ctx context.Context, actor *auth.Principal, name string) (int64, error) {
	var id *int64
	if err := s.Pool.QueryRow(ctx, `SELECT gitdb.admin_principal_id($1, $2, $3)`, actor.ID, cred(actor), name).Scan(&id); err != nil {
		return 0, adminErr(err)
	}
	if id == nil {
		return 0, fmt.Errorf("%w: no principal %q", adminapi.ErrNotFound, name)
	}
	return *id, nil
}

// CreateUser implements adminapi.Store.
func (s AdminStore) CreateUser(ctx context.Context, actor *auth.Principal, name string, siteAdmin bool) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_create_user($1, $2, $3, $4)`, actor.ID, cred(actor), name, siteAdmin)
}

// ErasePrincipal implements adminapi.Store.
func (s AdminStore) ErasePrincipal(ctx context.Context, actor *auth.Principal, id int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_erase_principal($1, $2, $3)`, actor.ID, cred(actor), id)
	return adminErr(err)
}

// EraseOrg implements adminapi.Store.
func (s AdminStore) EraseOrg(ctx context.Context, actor *auth.Principal, org string) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_erase_org($1, $2, $3)`, actor.ID, cred(actor), org)
}

// WALArchive implements adminapi.Store.
func (s AdminStore) WALArchive(ctx context.Context, actor *auth.Principal) (adminapi.WALArchive, error) {
	var (
		w         adminapi.WALArchive
		wal, curr *string
	)
	err := s.Pool.QueryRow(ctx, `SELECT archiving, last_archived_wal, last_archived_at, archive_failed,
		  current_wal_file, now_ FROM gitdb.admin_wal_archive($1, $2)`,
		actor.ID, cred(actor)).Scan(&w.Archiving, &wal, &w.LastArchivedAt, &w.ArchiveFailed, &curr, &w.Now)
	if wal != nil {
		w.LastArchivedWAL = *wal
	}
	if curr != nil {
		w.CurrentWALFile = *curr
	}
	return w, adminErr(err)
}

// CreateRestorePoint implements adminapi.Store.
func (s AdminStore) CreateRestorePoint(ctx context.Context, actor *auth.Principal, name string) (adminapi.RestorePoint, error) {
	var (
		rp  adminapi.RestorePoint
		wal *string
	)
	err := s.Pool.QueryRow(ctx, `SELECT lsn, timeline, wal_file, created_at, archiving, last_archived_wal,
		  last_archived_at, archive_failed FROM gitdb.admin_create_restore_point($1, $2, $3)`,
		actor.ID, cred(actor), name).Scan(&rp.LSN, &rp.Timeline, &rp.WALFile, &rp.Created, &rp.Archiving,
		&wal, &rp.LastArchivedAt, &rp.ArchiveFailed)
	if wal != nil {
		rp.LastArchivedWAL = *wal
	}
	return rp, adminErr(err)
}

// GetUser implements adminapi.Store.
func (s AdminStore) GetUser(ctx context.Context, actor *auth.Principal, name string) (adminapi.User, error) {
	var u adminapi.User
	err := s.Pool.QueryRow(ctx, `SELECT id, name, site_admin, disabled FROM gitdb.admin_get_user($1, $2, $3)`,
		actor.ID, cred(actor), name).Scan(&u.ID, &u.Name, &u.SiteAdmin, &u.Disabled)
	return u, adminErr(err)
}

// CreateServiceAccount implements adminapi.Store.
func (s AdminStore) CreateServiceAccount(ctx context.Context, actor *auth.Principal, org int64, name string) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_create_service_account($1, $2, $3, $4)`, actor.ID, cred(actor), org, name)
}

// SetActAs implements adminapi.Store.
func (s AdminStore) SetActAs(ctx context.Context, actor *auth.Principal, name string, enabled bool) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_set_act_as($1, $2, $3, $4)`, actor.ID, cred(actor), name, enabled)
}

// SetServiceSiteAdmin implements adminapi.Store.
func (s AdminStore) SetServiceSiteAdmin(ctx context.Context, actor *auth.Principal, name string, enabled bool) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_set_service_site_admin($1, $2, $3, $4)`, actor.ID, cred(actor), name, enabled)
}

// CreateToken implements adminapi.Store.
func (s AdminStore) CreateToken(ctx context.Context, actor *auth.Principal, principal int64, lookup []byte, expires time.Time, scope json.RawMessage, desc string) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_create_token($1, $2, $3, $4, $5, $6, $7)`,
		actor.ID, cred(actor), principal, lookup, expires, string(scope), desc)
}

// RevokeToken implements adminapi.Store.
func (s AdminStore) RevokeToken(ctx context.Context, actor *auth.Principal, credential int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_revoke_token($1, $2, $3)`, actor.ID, cred(actor), credential)
	return adminErr(err)
}

// CreateGrant implements adminapi.Store. It runs in the org's context so a repo grant can see
// its repo.
func (s AdminStore) CreateGrant(ctx context.Context, actor *auth.Principal, org, principal int64, repo *int64, role string) (int64, error) {
	var id int64
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT gitdb.admin_create_grant($1, $2, $3, $4, $5, $6)`,
			actor.ID, cred(actor), principal, org, repo, role).Scan(&id)
	})
	return id, err
}

// DeleteGrant implements adminapi.Store. The function checks the actor is an admin of the
// grant's own org; a repo grant is found only under its repo's org context.
func (s AdminStore) DeleteGrant(ctx context.Context, actor *auth.Principal, org, grant int64) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_delete_grant($1, $2, $3)`, actor.ID, cred(actor), grant)
		return err
	})
}

// ListNodes implements adminapi.Store.
func (s AdminStore) ListNodes(ctx context.Context) ([]adminapi.Node, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, state, (extract(epoch FROM now() - last_heartbeat) * 1e6)::bigint,
		capacity_bytes - used_bytes, zone, host FROM nodes`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.Node, error) {
		var n adminapi.Node
		var id string
		var ageMicros int64
		err := r.Scan(&id, &n.State, &ageMicros, &n.FreeBytes, &n.Zone, &n.Host)
		n.ID, n.HeartbeatAge = transport.NodeID(id), time.Duration(ageMicros)*time.Microsecond
		return n, err
	})
}

// CreateRepo implements adminapi.Store: the repo row through the definer function, and its
// replicas, in one transaction.
// With wiki, it also creates "<path>.wiki" on the same nodes and links it (M6.A1), in the
// same transaction.
func (s AdminStore) CreateRepo(ctx context.Context, actor *auth.Principal, org int64, path string, public, wiki bool, nodes []transport.NodeID) (int64, int64, error) {
	var id, wid int64
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		create := func(path string) (int64, error) {
			var id int64
			if err := tx.QueryRow(ctx, `SELECT gitdb.admin_create_repo($1, $2, $3, $4, $5)`,
				actor.ID, cred(actor), org, path, public).Scan(&id); err != nil {
				return 0, err
			}
			for _, n := range nodes {
				if _, err := tx.Exec(ctx, `INSERT INTO replicas (repo_id, node_id, state) VALUES ($1, $2, 'healthy')`, id, string(n)); err != nil {
					return 0, err
				}
			}
			return id, nil
		}
		var err error
		if id, err = create(path); err != nil || !wiki {
			return err
		}
		if wid, err = create(path + adminapi.WikiSuffix); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `SELECT gitdb.admin_link_wiki($1, $2, $3, $4)`, actor.ID, cred(actor), id, wid)
		return err
	})
	return id, wid, err
}

// wikiOf returns repo's live wiki (0 for none), and whether repo is itself a wiki.
func wikiOf(ctx context.Context, tx pgx.Tx, repo int64) (wiki int64, isWiki bool, err error) {
	if err := tx.QueryRow(ctx, `SELECT wiki_of IS NOT NULL FROM repos WHERE id = $1`, repo).Scan(&isWiki); err != nil {
		return 0, false, err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM repos WHERE wiki_of = $1 AND deleted_at IS NULL`, repo).Scan(&wiki)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, isWiki, nil
	}
	return wiki, isWiki, err
}

var errWikiAlone = fmt.Errorf("%w: a wiki moves with its repo: rename or transfer the repo", adminapi.ErrInvalid)

// DeleteRepo implements adminapi.Store.
// A repo's wiki is deleted with it; a wiki alone, which turns the wiki off.
func (s AdminStore) DeleteRepo(ctx context.Context, actor *auth.Principal, org, repo int64, now bool) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		wiki, _, err := wikiOf(ctx, tx, repo)
		if err != nil {
			return err
		}
		for _, id := range []int64{wiki, repo} { // the wiki first: its access is the repo's
			if id == 0 {
				continue
			}
			if _, err := tx.Exec(ctx, `SELECT gitdb.admin_delete_repo($1, $2, $3, $4)`, actor.ID, cred(actor), id, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// RestoreRepo implements adminapi.Store.
// The wiki deleted with the repo comes back with it, beside its (new) path; a wiki alone
// comes back beside its repo, which must be live.
func (s AdminStore) RestoreRepo(ctx context.Context, actor *auth.Principal, org, repo int64, path string) (string, error) {
	var out string
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		var deleted time.Time
		var parent *string
		var parentLive *bool
		err := tx.QueryRow(ctx, `SELECT r.deleted_at, p.path, p.deleted_at IS NULL FROM repos r LEFT JOIN repos p ON p.id = r.wiki_of
			WHERE r.id = $1 AND r.deleted_at IS NOT NULL`, repo).Scan(&deleted, &parent, &parentLive)
		if err != nil {
			return fmt.Errorf("%w: no deleted repo %d", adminapi.ErrNotFound, repo)
		}
		if parent != nil {
			if !*parentLive {
				return fmt.Errorf("%w: restore the wiki's repo first", adminapi.ErrState)
			}
			if path != "" && path != *parent+adminapi.WikiSuffix {
				return errWikiAlone
			}
			path = *parent + adminapi.WikiSuffix
		}
		if err := tx.QueryRow(ctx, `SELECT gitdb.admin_restore_repo($1, $2, $3, $4)`, actor.ID, cred(actor), repo, path).Scan(&out); err != nil {
			return err
		}
		// The wiki deleted with the repo (in the same transaction) comes back beside it.
		var wiki int64
		err = tx.QueryRow(ctx, `SELECT id FROM repos WHERE wiki_of = $1 AND deleted_at = $2`, repo, deleted).Scan(&wiki)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		var wp string
		return tx.QueryRow(ctx, `SELECT gitdb.admin_restore_repo($1, $2, $3, $4)`, actor.ID, cred(actor), wiki, out+adminapi.WikiSuffix).Scan(&wp)
	})
	return out, err
}

// ListDeletedRepos implements adminapi.Store.
func (s AdminStore) ListDeletedRepos(ctx context.Context, actor *auth.Principal, org int64) ([]adminapi.DeletedRepo, error) {
	var out []adminapi.DeletedRepo
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, path, deleted_at, restorable FROM gitdb.admin_list_deleted_repos($1, $2, $3)`,
			actor.ID, cred(actor), org)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.DeletedRepo, error) {
			var d adminapi.DeletedRepo
			return d, r.Scan(&d.ID, &d.Path, &d.DeletedAt, &d.Restorable)
		})
		return err
	})
	return out, err
}

// RenameRepo implements adminapi.Store.
func (s AdminStore) RenameRepo(ctx context.Context, actor *auth.Principal, org, repo int64, path string, redirect time.Duration) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		wiki, isWiki, err := wikiOf(ctx, tx, repo)
		if err != nil {
			return err
		}
		if isWiki {
			return errWikiAlone
		}
		if _, err := tx.Exec(ctx, `SELECT gitdb.admin_rename_repo($1, $2, $3, $4, make_interval(secs => $5))`,
			actor.ID, cred(actor), repo, path, redirect.Seconds()); err != nil || wiki == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `SELECT gitdb.admin_rename_repo($1, $2, $3, $4, make_interval(secs => $5))`,
			actor.ID, cred(actor), wiki, path+adminapi.WikiSuffix, redirect.Seconds())
		return err
	})
}

// OfferTransfer implements adminapi.Store.
func (s AdminStore) OfferTransfer(ctx context.Context, actor *auth.Principal, org, repo int64, toPath string, ttl time.Duration) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		wiki, isWiki, err := wikiOf(ctx, tx, repo)
		if err != nil {
			return err
		}
		if isWiki {
			return errWikiAlone
		}
		if _, err := tx.Exec(ctx, `SELECT gitdb.admin_offer_repo_transfer($1, $2, $3, $4, make_interval(secs => $5))`,
			actor.ID, cred(actor), repo, toPath, ttl.Seconds()); err != nil || wiki == 0 {
			return err
		}
		_, err = tx.Exec(ctx, `SELECT gitdb.admin_offer_repo_transfer($1, $2, $3, $4, make_interval(secs => $5))`,
			actor.ID, cred(actor), wiki, toPath+adminapi.WikiSuffix, ttl.Seconds())
		return err
	})
}

// AcceptTransfer implements adminapi.Store.
func (s AdminStore) AcceptTransfer(ctx context.Context, actor *auth.Principal, org, repo int64) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		// The wiki's transfer, offered with the repo's; looked up first (cancelling removes
		// the repo's), but the repo's call decides whether the caller may.
		wiki, _ := wikiTransfer(ctx, tx, actor, repo)
		if _, err := tx.Exec(ctx, `SELECT gitdb.admin_accept_repo_transfer($1, $2, $3)`, actor.ID, cred(actor), repo); err != nil || wiki == 0 {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_accept_repo_transfer($1, $2, $3)`, actor.ID, cred(actor), wiki)
		return err
	})
}

// CancelTransfer implements adminapi.Store.
func (s AdminStore) CancelTransfer(ctx context.Context, actor *auth.Principal, org, repo int64) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		// The wiki's transfer, offered with the repo's; looked up first (cancelling removes
		// the repo's), but the repo's call decides whether the caller may.
		wiki, _ := wikiTransfer(ctx, tx, actor, repo)
		if _, err := tx.Exec(ctx, `SELECT gitdb.admin_cancel_repo_transfer($1, $2, $3)`, actor.ID, cred(actor), repo); err != nil || wiki == 0 {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_cancel_repo_transfer($1, $2, $3)`, actor.ID, cred(actor), wiki)
		return err
	})
}

// wikiTransfer finds the pending transfer of repo's wiki, offered with it: the one to repo's
// to_path + ".wiki", in the same direction. The receiving org can't see the giving org's
// repos, so it goes by the transfers both orgs see.
// It runs in a savepoint, so its failure doesn't abort tx.
func wikiTransfer(ctx context.Context, tx pgx.Tx, actor *auth.Principal, repo int64) (wiki int64, err error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		if err != nil {
			_ = sp.Rollback(ctx)
		} else {
			err = sp.Commit(ctx)
		}
	}()
	err = sp.QueryRow(ctx, `SELECT w.repo_id FROM gitdb.org_repo_transfers($1, $2) t
		JOIN gitdb.org_repo_transfers($1, $2) w ON w.to_path = t.to_path || '.wiki' AND w.from_org = t.from_org AND w.to_org = t.to_org
		WHERE t.repo_id = $3 AND w.accepted_at IS NULL`, actor.ID, cred(actor), repo).Scan(&wiki)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return wiki, err
}

// ListTransfers implements adminapi.Store.
func (s AdminStore) ListTransfers(ctx context.Context, actor *auth.Principal, org int64) ([]adminapi.Transfer, error) {
	var out []adminapi.Transfer
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT repo_id, from_org, to_org, coalesce(from_path, ''), to_path, offered_at, expires_at,
			accepted_at, coalesce(last_error, '') FROM gitdb.org_repo_transfers($1, $2)`, actor.ID, cred(actor))
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.Transfer, error) {
			var t adminapi.Transfer
			err := r.Scan(&t.RepoID, &t.FromOrg, &t.ToOrg, &t.FromPath, &t.ToPath, &t.OfferedAt, &t.ExpiresAt, &t.AcceptedAt, &t.LastError)
			return t, err
		})
		return err
	})
	return out, err
}

// ListRepos implements adminapi.Store: the org's repos the actor can at least read.
func (s AdminStore) ListRepos(ctx context.Context, actor *auth.Principal, org int64) ([]adminapi.Repo, error) {
	return s.visibleRepos(ctx, actor, org, 0, "")
}

// GetRepo implements adminapi.Store: the repo with this id or path, when actor can see it as
// ListRepos would list it; ErrNotFound otherwise.
func (s AdminStore) GetRepo(ctx context.Context, actor *auth.Principal, org, id int64, path string) (adminapi.Repo, error) {
	rs, err := s.visibleRepos(ctx, actor, org, id, path)
	if err != nil {
		return adminapi.Repo{}, err
	}
	if len(rs) == 0 {
		return adminapi.Repo{}, fmt.Errorf("%w: no repo", adminapi.ErrNotFound)
	}
	return rs[0], nil
}

// RepoOrg implements adminapi.Store: the org of live repo id, or ErrNotFound.
func (s AdminStore) RepoOrg(ctx context.Context, id int64) (int64, error) {
	var org *int64
	if err := s.Pool.QueryRow(ctx, `SELECT gitdb.repo_org($1)`, id).Scan(&org); err != nil {
		return 0, adminErr(err)
	}
	if org == nil {
		return 0, fmt.Errorf("%w: no repo %d", adminapi.ErrNotFound, id)
	}
	return *org, nil
}

// visibleRepos lists org's repos actor can see, limited to one id or path when given.
func (s AdminStore) visibleRepos(ctx context.Context, actor *auth.Principal, org, id int64, path string) ([]adminapi.Repo, error) {
	// An org admin (site admins included) sees every repo; anyone else, those they can read.
	// is_org_admin refuses scoped credentials, which then fall back to the per-repo check.
	var orgAdmin bool
	if err := s.Pool.QueryRow(ctx, `SELECT gitdb.is_org_admin($1, $2, $3)`, actor.ID, cred(actor), org).Scan(&orgAdmin); err != nil {
		if !errors.Is(adminErr(err), adminapi.ErrForbidden) {
			return nil, adminErr(err)
		}
	}
	var out []adminapi.Repo
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id, path, public_read, protection_level, generation, coalesce(wiki_of, 0),
			coalesce((SELECT w.path FROM repos w WHERE w.wiki_of = repos.id AND w.deleted_at IS NULL), '') FROM repos
			WHERE deleted_at IS NULL AND ($3 OR gitdb_effective_role($1, $2, id) IS NOT NULL)
			  AND ($4 = 0 OR id = $4) AND ($5 = '' OR path = $5) ORDER BY path`, actor.ID, cred(actor), orgAdmin, id, path)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.Repo, error) {
			var x adminapi.Repo
			return x, r.Scan(&x.ID, &x.Path, &x.PublicRead, &x.ProtectionLevel, &x.Generation, &x.WikiOf, &x.Wiki)
		})
		return err
	})
	return out, err
}

// RepoByPath implements adminapi.Store.
func (s AdminStore) RepoByPath(ctx context.Context, org int64, path string) (adminapi.Repo, error) {
	var x adminapi.Repo
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT id, path, public_read, protection_level, generation FROM repos
			WHERE path = $1 AND deleted_at IS NULL`, path).Scan(&x.ID, &x.Path, &x.PublicRead, &x.ProtectionLevel, &x.Generation)
	})
	return x, err
}

// SetProtection implements adminapi.Store.
func (s AdminStore) SetProtection(ctx context.Context, actor *auth.Principal, org, repo int64, level string) (string, error) {
	var res string
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT gitdb.admin_set_protection($1, $2, $3, $4)`, actor.ID, cred(actor), repo, level).Scan(&res)
	})
	return res, err
}

// AddSSHKey implements adminapi.Store.
func (s AdminStore) AddSSHKey(ctx context.Context, actor *auth.Principal, principal int64, lookup, publicKey []byte, scope json.RawMessage, desc string) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_add_ssh_key($1, $2, $3, $4, $5, $6, $7)`,
		actor.ID, cred(actor), principal, lookup, publicKey, string(scope), desc)
}

// ListSSHKeys implements adminapi.Store.
func (s AdminStore) ListSSHKeys(ctx context.Context, actor *auth.Principal, principal int64) ([]adminapi.SSHKey, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, public_key, scope, coalesce(description, ''), created_at, last_used_at
		FROM gitdb.admin_list_ssh_keys($1, $2, $3)`, actor.ID, cred(actor), principal)
	if err != nil {
		return nil, adminErr(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.SSHKey, error) {
		var (
			k     adminapi.SSHKey
			blob  []byte
			scope []byte
		)
		if err := r.Scan(&k.ID, &blob, &scope, &k.Description, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return k, err
		}
		k.Scope = scope
		if pk, err := ssh.ParsePublicKey(blob); err == nil {
			k.PublicKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pk)))
			k.Fingerprint = ssh.FingerprintSHA256(pk)
		}
		return k, nil
	})
	return out, adminErr(err)
}

// AddSSHCA implements adminapi.Store.
func (s AdminStore) AddSSHCA(ctx context.Context, actor *auth.Principal, fingerprint string, key []byte, pattern string, org *int64) (int64, error) {
	var pat *string
	if pattern != "" {
		pat = &pattern
	}
	return s.scalar(ctx, `SELECT gitdb.admin_add_ssh_ca($1, $2, $3, $4, $5, $6)`, actor.ID, cred(actor), fingerprint, key, pat, org)
}

// RevokeSSHCert implements adminapi.Store.
func (s AdminStore) RevokeSSHCert(ctx context.Context, actor *auth.Principal, issuer int64, keyID *string, serial *int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_revoke_ssh_cert($1, $2, $3, $4, $5)`, actor.ID, cred(actor), issuer, keyID, serial)
	return adminErr(err)
}

// ListMembers implements adminapi.Store.
func (s AdminStore) ListMembers(ctx context.Context, actor *auth.Principal, org int64) ([]adminapi.Member, error) {
	rows, err := s.Pool.Query(ctx, `SELECT name, source, created_at FROM gitdb.admin_list_members($1, $2, $3)`, actor.ID, cred(actor), org)
	if err != nil {
		return nil, adminErr(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.Member, error) {
		var m adminapi.Member
		return m, r.Scan(&m.Name, &m.Source, &m.CreatedAt)
	})
	return out, adminErr(err)
}

// AddMember implements adminapi.Store.
func (s AdminStore) AddMember(ctx context.Context, actor *auth.Principal, org, principal int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_add_member($1, $2, $3, $4)`, actor.ID, cred(actor), org, principal)
	return adminErr(err)
}

// RemoveMember implements adminapi.Store.
func (s AdminStore) RemoveMember(ctx context.Context, actor *auth.Principal, org, principal int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_remove_member($1, $2, $3, $4)`, actor.ID, cred(actor), org, principal)
	return adminErr(err)
}

// CreateRefRule implements adminapi.Store.
func (s AdminStore) CreateRefRule(ctx context.Context, actor *auth.Principal, org int64, repo *int64, r adminapi.RefRule) (int64, error) {
	var id int64
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT gitdb.admin_create_ref_rule($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
			actor.ID, cred(actor), org, repo, r.Pattern, r.BlockForce, r.BlockDelete, r.MinRole, r.AdminBypass).Scan(&id)
	})
	return id, err
}

// ListRefRules implements adminapi.Store.
func (s AdminStore) ListRefRules(ctx context.Context, actor *auth.Principal, org int64, repo *int64) ([]adminapi.RefRule, error) {
	var out []adminapi.RefRule
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT r.id, coalesce(p.path, ''), coalesce(r.repo_id, 0), r.pattern, r.block_force,
			r.block_delete, r.min_role, r.admin_bypass
			FROM gitdb.admin_list_ref_rules($1, $2, $3, $4) r LEFT JOIN repos p ON p.id = r.repo_id ORDER BY r.id`,
			actor.ID, cred(actor), org, repo)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.RefRule, error) {
			var x adminapi.RefRule
			return x, r.Scan(&x.ID, &x.Repo, &x.RepoID, &x.Pattern, &x.BlockForce, &x.BlockDelete, &x.MinRole, &x.AdminBypass)
		})
		return err
	})
	return out, err
}

// DeleteRefRule implements adminapi.Store.
func (s AdminStore) DeleteRefRule(ctx context.Context, actor *auth.Principal, org, rule int64) error {
	return s.inOrg(ctx, org, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT gitdb.admin_delete_ref_rule($1, $2, $3, $4)`, actor.ID, cred(actor), org, rule)
		return err
	})
}

// AddOIDCIssuer implements adminapi.Store.
func (s AdminStore) AddOIDCIssuer(ctx context.Context, actor *auth.Principal, in adminapi.OIDCIssuerInput, org *int64) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_add_oidc_issuer($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		actor.ID, cred(actor), in.Issuer, in.Audience, org, in.Login, in.AutoProvision, in.UserTokens, in.JWKSURL, in.CAPEM)
}

// SetIssuerFetch implements adminapi.Store.
func (s AdminStore) SetIssuerFetch(ctx context.Context, actor *auth.Principal, id int64, jwksURL, caPEM string) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_set_issuer_fetch($1, $2, $3, $4, $5)`, actor.ID, cred(actor), id, jwksURL, caPEM)
	return adminErr(err)
}

// ListIssuers implements adminapi.Store.
func (s AdminStore) ListIssuers(ctx context.Context, actor *auth.Principal) ([]adminapi.Issuer, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, kind, issuer, coalesce(audience, ''), coalesce(org, ''), login, auto_provision,
		coalesce(principal_pattern, ''), disabled, user_tokens, coalesce(jwks_url, ''), coalesce(ca_pem, '')
		FROM gitdb.admin_list_issuers($1, $2)`, actor.ID, cred(actor))
	if err != nil {
		return nil, adminErr(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.Issuer, error) {
		var i adminapi.Issuer
		return i, r.Scan(&i.ID, &i.Kind, &i.Issuer, &i.Audience, &i.Org, &i.Login, &i.AutoProvision, &i.PrincipalPattern, &i.Disabled, &i.UserTokens, &i.JWKSURL, &i.CAPEM)
	})
	return out, adminErr(err)
}

// DisableIssuer implements adminapi.Store.
func (s AdminStore) DisableIssuer(ctx context.Context, actor *auth.Principal, id int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_disable_issuer($1, $2, $3)`, actor.ID, cred(actor), id)
	return adminErr(err)
}

// AddTrustPolicy implements adminapi.Store.
func (s AdminStore) AddTrustPolicy(ctx context.Context, actor *auth.Principal, issuer int64, claims map[string]string, principal int64, scope json.RawMessage, desc string) (int64, error) {
	c, err := json.Marshal(claims)
	if err != nil {
		return 0, err
	}
	var d *string
	if desc != "" {
		d = &desc
	}
	return s.scalar(ctx, `SELECT gitdb.admin_add_trust_policy($1, $2, $3, $4, $5, $6, $7)`,
		actor.ID, cred(actor), issuer, c, principal, []byte(scope), d)
}

// ListTrustPolicies implements adminapi.Store.
func (s AdminStore) ListTrustPolicies(ctx context.Context, actor *auth.Principal, org int64) ([]adminapi.TrustPolicy, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, issuer, claims, principal, scope, coalesce(description, ''), disabled, created_at
		FROM gitdb.admin_list_trust_policies($1, $2, $3)`, actor.ID, cred(actor), org)
	if err != nil {
		return nil, adminErr(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.TrustPolicy, error) {
		var (
			t      adminapi.TrustPolicy
			claims []byte
			scope  []byte
		)
		if err := r.Scan(&t.ID, &t.Issuer, &claims, &t.ServiceAccount, &scope, &t.Description, &t.Disabled, &t.CreatedAt); err != nil {
			return t, err
		}
		t.Scope = scope
		return t, json.Unmarshal(claims, &t.Claims)
	})
	return out, adminErr(err)
}

// DisableTrustPolicy implements adminapi.Store. org is the URL's; the function checks the
// actor administers the policy's own org.
func (s AdminStore) DisableTrustPolicy(ctx context.Context, actor *auth.Principal, _ int64, id int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_disable_trust_policy($1, $2, $3)`, actor.ID, cred(actor), id)
	return adminErr(err)
}

// SetOrgSigningMode implements adminapi.Store.
func (s AdminStore) SetOrgSigningMode(ctx context.Context, actor *auth.Principal, org int64, mode string) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_set_org_signing_mode($1, $2, $3, $4)`, actor.ID, cred(actor), org, mode)
	return adminErr(err)
}

// AuthorizeSigningKey implements adminapi.Store.
func (s AdminStore) AuthorizeSigningKey(ctx context.Context, actor *auth.Principal, org int64) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_authorize_signing_key($1, $2, $3)`, actor.ID, cred(actor), org)
	return adminErr(err)
}

// SetOrgSigningFormat implements adminapi.Store.
func (s AdminStore) SetOrgSigningFormat(ctx context.Context, actor *auth.Principal, org int64, format string) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_set_org_signing_format($1, $2, $3, $4)`, actor.ID, cred(actor), org, format)
	return adminErr(err)
}
