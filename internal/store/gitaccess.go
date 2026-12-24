package store

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/router"
	"github.com/hyperspike/gitdb/internal/transport"
)

// GitAccessChannel is the channel 0044_git_access notifies on when git_access rows commit.
const GitAccessChannel = "gitdb_git_access"

// GitAccessListener LISTENs on gitdb_git_access and calls Wake for each notification, and on
// every (re)connect (M5.E2), as RefLogListener does for ref_log.
type GitAccessListener RefLogListener

// Run listens until ctx ends.
func (l *GitAccessListener) Run(ctx context.Context) error {
	return listenLoop(ctx, l.Pool, l.Log, GitAccessChannel, 0, "git_access listener: connection lost; git access streams poll until it is back",
		nil, l.Wake, func(string) { l.Wake() })
}

// gitAccessRow is a record as jsonb_to_recordset reads it: one statement inserts the batch.
// COPY would be cheaper, but PostgreSQL refuses COPY FROM into a table with row security.
type gitAccessRow struct {
	At          time.Time `json:"at"`
	Org         *int64    `json:"org_id"`
	Repo        *int64    `json:"repo_id"`
	RepoPath    string    `json:"repo_path"`
	Principal   *int64    `json:"principal_id"`
	Credential  *int64    `json:"credential_id"`
	AuthMethod  string    `json:"auth_method"`
	ActingFor   *int64    `json:"acting_for_principal_id"`
	Transport   string    `json:"transport"`
	Service     string    `json:"service"`
	Kind        string    `json:"kind"`
	Wants       int32     `json:"wants"`
	Haves       int32     `json:"haves"`
	Shallow     bool      `json:"shallow"`
	Filter      bool      `json:"filter"`
	BytesIn     int64     `json:"bytes_in"`
	BytesOut    int64     `json:"bytes_out"`
	DurationUS  int64     `json:"duration_us"`
	Outcome     string    `json:"outcome"`
	Reason      string    `json:"reason"`
	Detail      string    `json:"detail"`
	Ref         string    `json:"ref"`
	ClientIP    string    `json:"client_ip"`
	UserAgent   string    `json:"user_agent"`
	GitProtocol string    `json:"git_protocol"`
	Node        string    `json:"node"`
	TraceID     string    `json:"trace_id"`
}

func nonZero(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}

// RecordGitAccess implements router.Store.
func (s RouterStore) RecordGitAccess(ctx context.Context, recs []router.GitAccess) error {
	if len(recs) == 0 {
		return nil
	}
	rows := make([]gitAccessRow, len(recs))
	for i, r := range recs {
		rows[i] = gitAccessRow{At: r.At, Org: nonZero(r.Org), Repo: nonZero(int64(r.Repo)), RepoPath: r.RepoPath,
			Principal: nonZero(r.Principal), Credential: nonZero(r.Credential), AuthMethod: r.AuthMethod, ActingFor: nonZero(r.ActingFor),
			Transport: r.Transport, Service: r.Service, Kind: r.Kind, Wants: r.Wants, Haves: r.Haves, Shallow: r.Shallow, Filter: r.Filter,
			BytesIn: r.BytesIn, BytesOut: r.BytesOut, DurationUS: r.Duration.Microseconds(), Outcome: r.Outcome, Reason: r.Reason,
			Detail: r.Detail, Ref: r.Ref, ClientIP: r.ClientIP, UserAgent: r.UserAgent, GitProtocol: r.GitProtocol, Node: r.Node, TraceID: r.TraceID}
	}
	b, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `INSERT INTO git_access (at, org_id, repo_id, repo_path, principal_id, credential_id, auth_method,
			acting_for_principal_id, transport, service, kind, wants, haves, shallow, filter, bytes_in, bytes_out, duration_us,
			outcome, reason, detail, ref, client_ip, user_agent, git_protocol, node, trace_id)
		SELECT at, org_id, repo_id, repo_path, principal_id, credential_id, auth_method,
			acting_for_principal_id, transport, service, kind, wants, haves, shallow, filter, bytes_in, bytes_out, duration_us,
			outcome, reason, detail, ref, client_ip, user_agent, git_protocol, node, trace_id
		  FROM jsonb_to_recordset($1::jsonb) AS x(at timestamptz, org_id bigint, repo_id bigint, repo_path text, principal_id bigint,
			credential_id bigint, auth_method text, acting_for_principal_id bigint, transport text, service text, kind text, wants int,
			haves int, shallow boolean, filter boolean, bytes_in bigint, bytes_out bigint, duration_us bigint, outcome text, reason text,
			detail text, ref text, client_ip text, user_agent text, git_protocol text, node text, trace_id text)`, b)
	return err
}

// gitAccessCols are git_access's columns in readGitAccess's order.
const gitAccessCols = `id, at, coalesce(org_id, 0), coalesce(repo_id, 0), repo_path, coalesce(principal_id, 0), coalesce(credential_id, 0),
	auth_method, coalesce(acting_for_principal_id, 0), transport, service, kind, wants, haves, shallow, filter, bytes_in, bytes_out,
	duration_us, outcome, reason, detail, ref, client_ip, user_agent, git_protocol, node, trace_id`

func readGitAccess(rows pgx.Rows, err error) ([]router.GitAccess, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []router.GitAccess
	for rows.Next() {
		var a router.GitAccess
		var repo, us int64
		if err := rows.Scan(&a.ID, &a.At, &a.Org, &repo, &a.RepoPath, &a.Principal, &a.Credential, &a.AuthMethod, &a.ActingFor,
			&a.Transport, &a.Service, &a.Kind, &a.Wants, &a.Haves, &a.Shallow, &a.Filter, &a.BytesIn, &a.BytesOut, &us,
			&a.Outcome, &a.Reason, &a.Detail, &a.Ref, &a.ClientIP, &a.UserAgent, &a.GitProtocol, &a.Node, &a.TraceID); err != nil {
			return nil, err
		}
		a.Repo, a.Duration, a.At = transport.RepoID(repo), time.Duration(us)*time.Microsecond, a.At.UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

// GitAccessEvents implements router.Store, as RefEvents does for ref_log.
func (s RouterStore) GitAccessEvents(ctx context.Context, q router.EventQuery) ([]router.GitAccess, error) {
	lo, hi := strconv.FormatUint(q.Lo, 10), strconv.FormatUint(q.Hi, 10)
	if q.Org == 0 {
		if q.Actor == nil {
			return nil, router.ErrForbidden
		}
		out, err := readGitAccess(s.Pool.Query(ctx, `SELECT `+gitAccessCols+` FROM gitdb.git_access_events($1, $2, $3::xid8, $4::xid8, $5, $6)`,
			q.Actor.ID, cred(q.Actor), lo, hi, q.After, q.Limit))
		if isForbidden(err) {
			return nil, router.ErrForbidden
		}
		return out, err
	}
	var out []router.GitAccess
	err := SecureTx(ctx, s.Pool, q.Org, func(tx pgx.Tx) error {
		var err error
		if q.Repo != 0 {
			out, err = readGitAccess(tx.Query(ctx, `SELECT `+gitAccessCols+` FROM git_access
				WHERE repo_id = $4 AND xid >= $1::xid8 AND xid < $2::xid8 AND id > $3
				ORDER BY id LIMIT $5`, lo, hi, q.After, int64(q.Repo), q.Limit))
			return err
		}
		out, err = readGitAccess(tx.Query(ctx, `SELECT `+gitAccessCols+` FROM git_access
			WHERE org_id = $4 AND xid >= $1::xid8 AND xid < $2::xid8 AND id > $3
			ORDER BY id LIMIT $5`, lo, hi, q.After, q.Org, q.Limit))
		return err
	})
	return out, err
}

// GitAccessPruned implements router.Store.
func (s RouterStore) GitAccessPruned(ctx context.Context) (uint64, error) {
	var x string
	if err := s.Pool.QueryRow(ctx, `SELECT xid::text FROM git_access_pruned`).Scan(&x); err != nil {
		return 0, err
	}
	return strconv.ParseUint(x, 10, 64)
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// ListGitAccess implements router.Store.
func (s RouterStore) ListGitAccess(ctx context.Context, q router.GitAccessQuery) ([]router.GitAccess, error) {
	principal, since, until, outcome, before := nonZero(q.Principal), nullTime(q.Since), nullTime(q.Until), nullString(q.Outcome), nonZero(q.Before)
	if q.Org == 0 {
		if q.Actor == nil {
			return nil, router.ErrForbidden
		}
		out, err := readGitAccess(s.Pool.Query(ctx, `SELECT `+gitAccessCols+` FROM gitdb.git_access_list($1, $2, $3, $4, $5, $6, $7, $8)`,
			q.Actor.ID, cred(q.Actor), principal, since, until, outcome, before, q.Limit))
		if isForbidden(err) {
			return nil, router.ErrForbidden
		}
		return out, err
	}
	var out []router.GitAccess
	err := SecureTx(ctx, s.Pool, q.Org, func(tx pgx.Tx) error {
		scope, id := "org_id", q.Org
		if q.Repo != 0 {
			scope, id = "repo_id", int64(q.Repo)
		}
		var err error
		out, err = readGitAccess(tx.Query(ctx, `SELECT `+gitAccessCols+` FROM git_access
			WHERE `+scope+` = $1
			  AND ($2::bigint IS NULL OR principal_id = $2)
			  AND ($3::timestamptz IS NULL OR at >= $3)
			  AND ($4::timestamptz IS NULL OR at < $4)
			  AND ($5::text IS NULL OR outcome = $5)
			  AND ($6::bigint IS NULL OR id < $6)
			ORDER BY id DESC LIMIT $7`, id, principal, since, until, outcome, before, q.Limit))
		return err
	})
	return out, err
}

// PruneGitAccess implements reconciler.Store: it deletes up to limit git_access rows older
// than age by PostgreSQL's clock, oldest first, and raises git_access_pruned past their xids.
func (s ReconcilerStore) PruneGitAccess(ctx context.Context, age time.Duration, limit int) (int64, error) {
	var n int64
	err := s.Pool.QueryRow(ctx, `WITH gone AS (
			DELETE FROM git_access WHERE id IN (
				SELECT id FROM git_access WHERE at < now() - $1::interval ORDER BY at LIMIT $2)
			RETURNING xid),
		mark AS (
			UPDATE git_access_pruned p SET xid = g.xid
			  FROM (SELECT xid FROM gone ORDER BY xid DESC LIMIT 1) g
			 WHERE g.xid > p.xid)
		SELECT count(*) FROM gone`, age, limit).Scan(&n)
	return n, err
}
