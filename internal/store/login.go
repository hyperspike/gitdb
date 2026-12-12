package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hyperspike/gitdb/internal/adminapi"
	"github.com/hyperspike/gitdb/internal/auth"
)

// LoginIssuers implements adminapi.LoginStore.
func (s AdminStore) LoginIssuers(ctx context.Context) ([]adminapi.LoginIssuer, error) {
	rows, err := s.Pool.Query(ctx, `SELECT issuer_id, issuer, audience FROM gitdb.lookup_login_issuers()`)
	if err != nil {
		return nil, adminErr(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.LoginIssuer, error) {
		var i adminapi.LoginIssuer
		return i, r.Scan(&i.ID, &i.Issuer, &i.ClientID)
	})
	return out, adminErr(err)
}

// LoginSession implements adminapi.LoginStore.
func (s AdminStore) LoginSession(ctx context.Context, issuer int64, subject, username string, groups []string, lookup []byte, expires time.Time) (string, error) {
	if groups == nil {
		groups = []string{}
	}
	var (
		id, credID int64
		name       string
	)
	err := s.Pool.QueryRow(ctx, `SELECT principal_id, principal_name, credential_id FROM gitdb.login_session($1, $2, $3, $4, $5, $6)`,
		issuer, subject, username, groups, lookup, expires).Scan(&id, &name, &credID)
	return name, adminErr(err)
}

// LinkIdentity implements adminapi.LoginStore.
func (s AdminStore) LinkIdentity(ctx context.Context, actor *auth.Principal, principal, issuer int64, subject string) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_link_identity($1, $2, $3, $4, $5)`, actor.ID, cred(actor), principal, issuer, subject)
	return adminErr(err)
}

// UnlinkIdentity implements adminapi.LoginStore.
func (s AdminStore) UnlinkIdentity(ctx context.Context, actor *auth.Principal, issuer int64, subject string) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_unlink_identity($1, $2, $3, $4)`, actor.ID, cred(actor), issuer, subject)
	return adminErr(err)
}

// CreateTeam implements adminapi.LoginStore.
func (s AdminStore) CreateTeam(ctx context.Context, actor *auth.Principal, org int64, name, idpGroup string) (int64, error) {
	return s.scalar(ctx, `SELECT gitdb.admin_create_team($1, $2, $3, $4, $5)`, actor.ID, cred(actor), org, name, idpGroup)
}

// ListTeams implements adminapi.LoginStore.
func (s AdminStore) ListTeams(ctx context.Context, actor *auth.Principal, org int64) ([]adminapi.Team, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, name, coalesce(idp_group, ''), members FROM gitdb.admin_list_teams($1, $2, $3)`,
		actor.ID, cred(actor), org)
	if err != nil {
		return nil, adminErr(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (adminapi.Team, error) {
		var t adminapi.Team
		return t, r.Scan(&t.ID, &t.Name, &t.IDPGroup, &t.Members)
	})
	return out, adminErr(err)
}

// SetTeamMember implements adminapi.LoginStore.
func (s AdminStore) SetTeamMember(ctx context.Context, actor *auth.Principal, org int64, team string, principal int64, member bool) error {
	_, err := s.Pool.Exec(ctx, `SELECT gitdb.admin_set_team_member($1, $2, $3, $4, $5, $6)`,
		actor.ID, cred(actor), org, team, principal, member)
	return adminErr(err)
}

// CreateTeamGrant implements adminapi.LoginStore.
func (s AdminStore) CreateTeamGrant(ctx context.Context, actor *auth.Principal, org int64, team string, repo *int64, role string) (int64, error) {
	var id int64
	err := s.inOrg(ctx, org, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT gitdb.admin_create_team_grant($1, $2, $3, $4, $5, $6)`,
			actor.ID, cred(actor), org, team, repo, role).Scan(&id)
	})
	return id, err
}
