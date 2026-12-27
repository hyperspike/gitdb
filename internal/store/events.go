package store

import (
	"context"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/reflog"
	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/store/db"
	"github.com/hyperspike/gitdb/internal/transport"
)

// RefLogChannel is the channel 0026_ref_events notifies on when ref_log rows commit.
const RefLogChannel = "gitdb_ref_log"

// OrgByName implements router.Store.
func (s RouterStore) OrgByName(ctx context.Context, name string) (int64, error) {
	id, err := db.New(s.Pool).GetOrgByName(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, router.ErrNotFound
	}
	return id, err
}

// OrgAdmin implements router.Store with gitdb.is_org_admin, which refuses scoped credentials.
func (s RouterStore) OrgAdmin(ctx context.Context, p *auth.Principal, org int64) (bool, error) {
	var ok bool
	err := s.Pool.QueryRow(ctx, `SELECT gitdb.is_org_admin($1, $2, $3)`, p.ID, cred(p), org).Scan(&ok)
	if isForbidden(err) {
		return false, nil
	}
	return ok, err
}

// EventHorizon implements router.Store.
func (s RouterStore) EventHorizon(ctx context.Context) (uint64, error) {
	var h string
	if err := s.Pool.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text`).Scan(&h); err != nil {
		return 0, err
	}
	return strconv.ParseUint(h, 10, 64)
}

const refEventCols = `seq, repo_id, org_id, generation, txid::text, updates, principal_id, auth_method, committed_at, via, coalesce(idempotency_key, ''), coalesce(acting_for_principal_id, 0)`

// RefEvents implements router.Store. A repo's or an org's rows are read under its org
// context; every org's, through gitdb.ref_events, which checks for a site admin.
func (s RouterStore) RefEvents(ctx context.Context, q router.EventQuery) ([]router.RefEvent, error) {
	lo, hi := strconv.FormatUint(q.Lo, 10), strconv.FormatUint(q.Hi, 10)
	read := func(rows pgx.Rows, err error) ([]router.RefEvent, error) {
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []router.RefEvent
		for rows.Next() {
			var e router.RefEvent
			var repo, gen int64
			var updates []byte
			if err := rows.Scan(&e.Seq, &repo, &e.Org, &gen, &e.TxID, &updates, &e.Principal, &e.AuthMethod, &e.CommittedAt,
				&e.Via, &e.IdempotencyKey, &e.ActingFor); err != nil {
				return nil, err
			}
			e.Repo, e.Generation, e.CommittedAt = transport.RepoID(repo), transport.Generation(gen), e.CommittedAt.UTC()
			if e.Updates, err = reflog.Decode(updates); err != nil {
				return nil, err
			}
			out = append(out, e)
		}
		return out, rows.Err()
	}
	if q.Org == 0 {
		if q.Actor == nil {
			return nil, router.ErrForbidden
		}
		out, err := read(s.Pool.Query(ctx, `SELECT `+refEventCols+` FROM gitdb.ref_events($1, $2, $3::xid8, $4::xid8, $5, $6)`,
			q.Actor.ID, cred(q.Actor), lo, hi, q.After, q.Limit))
		if isForbidden(err) {
			return nil, router.ErrForbidden
		}
		return out, err
	}
	var out []router.RefEvent
	err := SecureTx(ctx, s.Pool, q.Org, func(tx pgx.Tx) error {
		var err error
		// The fence keeps the org's rows; a repo's have an index of their own.
		if q.Repo != 0 {
			out, err = read(tx.Query(ctx, `SELECT `+refEventCols+` FROM ref_log
				WHERE repo_id = $4 AND xid >= $1::xid8 AND xid < $2::xid8 AND seq > $3
				ORDER BY seq LIMIT $5`, lo, hi, q.After, int64(q.Repo), q.Limit))
			return err
		}
		out, err = read(tx.Query(ctx, `SELECT `+refEventCols+` FROM ref_log
			WHERE org_id = $4 AND xid >= $1::xid8 AND xid < $2::xid8 AND seq > $3
			ORDER BY seq LIMIT $5`, lo, hi, q.After, q.Org, q.Limit))
		return err
	})
	return out, err
}

func isForbidden(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}

func isNoData(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "P0002"
}

// SetHead implements router.Store: HEAD moves in a generation of its own (M5.W2), checked
// against the branch's existence and the expected head under the repos row lock, which every
// commit takes, so it is ordered with pushes like any CAS.
func (s RouterStore) SetHead(ctx context.Context, req router.HeadRequest) (transport.Generation, error) {
	var gen int64
	err := SecureTx(ctx, s.Pool, req.Repo.Org, func(tx pgx.Tx) error {
		var head string
		var readOnly bool
		var instance *string
		err := tx.QueryRow(ctx, `SELECT generation, head, read_only, gitdb.instance_read_only() FROM repos WHERE id = $1 FOR UPDATE`,
			int64(req.Repo.ID)).Scan(&gen, &head, &readOnly, &instance)
		if errors.Is(err, pgx.ErrNoRows) {
			return router.ErrNoOrgContext
		}
		if err != nil {
			return err
		}
		switch {
		case readOnly:
			return router.ErrReadOnly
		case instance != nil:
			return &router.InstanceReadOnlyError{Reason: *instance}
		case req.Expected != "" && head != req.Expected:
			return router.ErrHeadMoved
		case head == req.Head:
			return nil
		}
		var cred *int64
		if req.Principal.CredentialID != 0 {
			cred = &req.Principal.CredentialID
		}
		var role *string
		if err := tx.QueryRow(ctx, `SELECT gitdb_effective_role($1, $2, $3)`, req.Principal.ID, cred, int64(req.Repo.ID)).Scan(&role); err != nil {
			return err
		}
		if !req.Authorized {
			if role == nil || req.Principal.CapScope(int64(req.Repo.ID), auth.ParseRole(*role)) < auth.Admin {
				return router.ErrForbidden
			}
			if err := actingForRole(ctx, tx, req.Principal, req.Repo, auth.Admin); err != nil {
				return err
			}
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM refs WHERE repo_id = $1 AND name = $2)`, int64(req.Repo.ID), req.Head).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return router.ErrNoBranch
		}
		if err := tx.QueryRow(ctx, `UPDATE repos SET generation = generation + 1, head = $2 WHERE id = $1 RETURNING generation`,
			int64(req.Repo.ID), req.Head).Scan(&gen); err != nil {
			return err
		}
		updates, err := reflog.Encode([]reflog.Update{{Name: reflog.HeadName, Head: req.Head}})
		if err != nil {
			return err
		}
		var key *string
		if req.IdempotencyKey != "" {
			key = &req.IdempotencyKey
		}
		// No txns row: nothing is prepared or promoted, so there is nothing to sweep. The
		// txid is a fresh one, so the row still names a transaction of its own.
		_, err = tx.Exec(ctx, `INSERT INTO ref_log (repo_id, org_id, generation, txid, updates, principal_id, credential_id, auth_method,
				via, idempotency_key, acting_for_principal_id)
			VALUES ($1, $2, $3, gen_random_uuid(), $4, $5, $6, $7, 'api', $8, $9)`,
			int64(req.Repo.ID), req.Repo.Org, gen, updates, req.Principal.ID, cred, req.Principal.Method, key, actingFor(req.Principal))
		return err
	})
	return transport.Generation(gen), err
}

// KeyedWrite implements router.Store.
func (s RouterStore) KeyedWrite(ctx context.Context, repo router.Repo, key string) (router.KeyedWrite, bool, error) {
	var w router.KeyedWrite
	var found bool
	err := SecureTx(ctx, s.Pool, repo.Org, func(tx pgx.Tx) error {
		var gen int64
		var raw []byte
		err := tx.QueryRow(ctx, `SELECT generation, updates FROM ref_log WHERE repo_id = $1 AND idempotency_key = $2
			ORDER BY generation DESC LIMIT 1`, int64(repo.ID), key).Scan(&gen, &raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		ups, err := reflog.Decode(raw)
		if err != nil {
			return err
		}
		w.Generation, found = transport.Generation(gen), true
		for _, u := range ups {
			w.Refs = append(w.Refs, u.Name)
		}
		return nil
	})
	return w, found, err
}

// ActingFor implements router.Store (M5.A3).
func (s RouterStore) ActingFor(ctx context.Context, actor *auth.Principal, user string) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `SELECT gitdb.acting_for($1, $2)`, actor.ID, user).Scan(&id)
	switch {
	case isForbidden(err):
		return 0, router.ErrForbidden
	case isNoData(err):
		return 0, router.ErrNotFound
	}
	return id, err
}

// actingFor is ref_log.acting_for_principal_id for p: NULL when it acts for no one.
func actingFor(p *auth.Principal) *int64 {
	if p == nil || p.ActingFor == 0 {
		return nil
	}
	return &p.ActingFor
}

// actingForRole is the commit-time re-check (design §11.4) for the user p acts for, if any:
// the user needs at least need too.
func actingForRole(ctx context.Context, tx pgx.Tx, p *auth.Principal, repo router.Repo, need auth.Role) error {
	if p == nil || p.ActingFor == 0 {
		return nil
	}
	var role *string
	if err := tx.QueryRow(ctx, `SELECT gitdb_effective_role($1, NULL, $2)`, p.ActingFor, int64(repo.ID)).Scan(&role); err != nil {
		return err
	}
	if role == nil || auth.ParseRole(*role) < need {
		return router.ErrForbidden
	}
	return nil
}

// ForgeService implements router.Store (M5.M1): whether p holds act_as, which makes it the
// forge for the reserved ref namespaces.
func (s RouterStore) ForgeService(ctx context.Context, p *auth.Principal) (bool, error) {
	if p == nil {
		return false, nil
	}
	var ok bool
	err := s.Pool.QueryRow(ctx, `SELECT gitdb.has_act_as($1)`, p.ID).Scan(&ok)
	return ok, err
}
