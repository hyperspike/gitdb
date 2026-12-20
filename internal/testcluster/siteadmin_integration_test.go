//go:build integration

package testcluster

import (
	"encoding/json"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	"github.com/hyperspike/gitdb/internal/oidctest"
	"github.com/hyperspike/gitdb/internal/store"
)

// A service account made a site admin (the forge, which creates orgs and users), and stopped
// again; the last active site admin can't be turned off; and a JWT whose scope PostgreSQL can't
// see (a trust policy's) is refused on the admin API, REST and gRPC, as a scoped token is.
func TestServiceSiteAdmin(t *testing.T) {
	c := New(t, Options{Nodes: 1, Routers: 1, Env: []string{"GITDB_PROFILE=single-node"}})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("service-account", "create", "acme", "forge")
	forgeTok, _ := admin.token("--for", "acme/forge")
	forge := newCLI(t, c.GitURL(0), forgeTok)
	alice := newCLI(t, c.GitURL(0), c.Token("alice", "acme", "admin"))

	forge.fails("403", "org", "create", "globex")
	alice.fails("403", "service-account", "site-admin", "acme", "forge", "on")
	admin.fails("404", "service-account", "site-admin", "acme", "alice", "on") // a user, not a service account
	admin.ok("service-account", "site-admin", "acme", "forge", "on")
	forge.ok("org", "create", "globex")
	var audited int
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT count(*) FROM audit_log WHERE action = 'principal.site_admin'`).Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("audit rows: %d %v", audited, err)
	}

	// The last active site admin: with root disabled, the forge can't turn itself off.
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE principals SET disabled_at = now() WHERE name = 'root'`); err != nil {
		t.Fatal(err)
	}
	forge.fails("409", "service-account", "site-admin", "acme", "forge", "off")
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE principals SET disabled_at = NULL WHERE name = 'root'`); err != nil {
		t.Fatal(err)
	}

	// A trust-policy JWT for the forge: scoped (read only) is refused on the admin API; the
	// unscoped policy's token administers.
	idp := oidctest.New(t)
	var iss struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(admin.ok("issuer", "add", "--oidc", idp.Issuer(), "--audience", "gitdb")), &iss); err != nil {
		t.Fatal(err)
	}
	id := jsonID(iss.ID)
	admin.ok("trust-policy", "add", "acme", "--issuer", id, "--service-account", "forge", "--claim", "sub=scoped", "--max-role", "read")
	admin.ok("trust-policy", "add", "acme", "--issuer", id, "--service-account", "forge", "--claim", "sub=full")
	scoped := idp.Token(map[string]any{"aud": "gitdb", "sub": "scoped"})
	full := idp.Token(map[string]any{"aud": "gitdb", "sub": "full"})
	newCLI(t, c.GitURL(0), scoped).fails("403", "org", "create", "initech")
	newCLI(t, c.GitURL(0), full).ok("org", "create", "initech")
	adm := adminv1.NewAdminServiceClient(c.APIConn(0))
	_, err = adm.ListOrgs(bearer(tctx(t), scoped), &adminv1.ListOrgsRequest{})
	code(t, err, codes.PermissionDenied)
	if _, err := adm.ListOrgs(bearer(tctx(t), full), &adminv1.ListOrgsRequest{}); err != nil {
		t.Fatalf("unscoped JWT on AdminService: %v", err)
	}

	// Off again: the forge can't create orgs.
	admin.ok("service-account", "site-admin", "acme", "forge", "off")
	forge.fails("403", "org", "create", "hooli")
}
