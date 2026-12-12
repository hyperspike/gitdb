//go:build integration

package testcluster

import (
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
)

// M3.A2 and F31: a revocation reaches the router's caches through NOTIFY gitdb_authz without
// waiting for authz_cache_ttl. With the LISTEN connection down, the notification is missed:
// reads keep the cached role until the TTL runs out, pushes are refused by the commit-time
// re-check, and the reconnect flushes everything.
func TestAuthzNotify(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, url, src := pushSetup(t, c)
	g.run(src, "push", "-q", url, "main")
	var alice int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM principals WHERE name = 'alice'`).Scan(&alice); err != nil {
		t.Fatal(err)
	}
	canRead := func() bool { _, err := g.try(t.TempDir(), "ls-remote", url); return err == nil }
	revoke := func() {
		if _, err := c.DB.Super.Exec(tctx(t), `DELETE FROM grants WHERE principal_id = $1`, alice); err != nil {
			t.Fatal(err)
		}
	}
	regrant := func() {
		if _, err := c.DB.Super.Exec(tctx(t), `INSERT INTO grants (principal_id, org_id, role)
			SELECT $1, id, 'write' FROM orgs WHERE name = 'acme'`, alice); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the authz listener", func() bool { return c.Metric(0, "gitdb_authz_listen_connects_total") >= 1 })

	// Notified: the cached role goes at once; the fake clock never moves.
	if !canRead() {
		t.Fatal("alice can't read before the revocation")
	}
	revoke()
	eventually(t, "revocation through NOTIFY", func() bool { return !canRead() })
	regrant()
	eventually(t, "the grant through NOTIFY", canRead)

	// F31: drop the LISTEN connection and keep it down; the revocation is missed.
	c.Failpoints(rule(t, "r1", failpoint.RouterAuthzListen, "error"))
	if _, err := c.DB.Super.Exec(tctx(t), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND query = 'LISTEN gitdb_authz'`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // let the listener notice and fail to reconnect
	revoke()
	time.Sleep(300 * time.Millisecond)
	if !canRead() {
		t.Fatal("the revocation arrived although LISTEN was down; the test proves nothing")
	}
	// The push is admitted on the cached role and refused by the commit's re-check.
	g.commit(src, "b", "2")
	out, err := g.try(src, "push", url, "main")
	if err == nil || !strings.Contains(out, "permission denied") {
		t.Fatalf("push after a missed revocation: %v\n%s", err, out)
	}
	c.Clock().Advance(31 * time.Second) // authz_cache_ttl
	if canRead() {
		t.Fatal("alice still reads after authz_cache_ttl")
	}

	// Reconnecting flushes, so a change made while disconnected shows up at once.
	regrant()
	if canRead() { // cached denial, as the listener is still down
		t.Fatal("the grant arrived although LISTEN was down")
	}
	before := c.Metric(0, "gitdb_authz_listen_connects_total")
	failpoint.Reset()
	eventually(t, "the listener reconnecting", func() bool { return c.Metric(0, "gitdb_authz_listen_connects_total") > before })
	if !canRead() {
		t.Fatal("the reconnect didn't flush the cached denial")
	}
}
