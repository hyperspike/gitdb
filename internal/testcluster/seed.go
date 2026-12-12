package testcluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/hyperspike/gitdb/internal/auth"
	"github.com/hyperspike/gitdb/internal/transport"
)

// Seed writes an org, a repo with a replica on every node, and creates the repo on the nodes.
// It stands in for the admin API (M1.I3) in tests that exercise git alone.
func (c *Cluster) Seed(path string, public bool) transport.RepoID {
	c.t.Helper()
	return c.SeedOn(path, public, c.Nodes()...)
}

// SeedOn is Seed with replicas on the given nodes only.
func (c *Cluster) SeedOn(path string, public bool, nodes ...transport.NodeID) transport.RepoID {
	c.t.Helper()
	ctx := context.Background()
	org, _, _ := strings.Cut(path, "/")
	var orgID, repoID int64
	if err := c.DB.Super.QueryRow(ctx, `INSERT INTO orgs (name) VALUES ($1)
		ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name RETURNING id`, org).Scan(&orgID); err != nil {
		c.t.Fatal(err)
	}
	if err := c.DB.Super.QueryRow(ctx, `INSERT INTO repos (org_id, path, public_read) VALUES ($1, $2, $3) RETURNING id`,
		orgID, path, public).Scan(&repoID); err != nil {
		c.t.Fatal(err)
	}
	for _, id := range nodes {
		if _, err := c.DB.Super.Exec(ctx, `INSERT INTO replicas (repo_id, node_id, state) VALUES ($1, $2, 'healthy')`, repoID, string(id)); err != nil {
			c.t.Fatal(err)
		}
		if err := c.Client(0, id).CreateRepo(ctx, transport.RepoID(repoID), "sha1", 0); err != nil {
			c.t.Fatalf("create repo on %s: %v", id, err)
		}
	}
	return transport.RepoID(repoID)
}

// Token creates a user with role on org and returns a personal access token for them.
func (c *Cluster) Token(user, org, role string) string {
	c.t.Helper()
	ctx := context.Background()
	tok, lookup, err := auth.NewToken(auth.Personal)
	if err != nil {
		c.t.Fatal(err)
	}
	var pid int64
	if err := c.DB.Super.QueryRow(ctx, `INSERT INTO principals (kind, name) VALUES ('user', $1)
		ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name RETURNING id`, user).Scan(&pid); err != nil {
		c.t.Fatal(err)
	}
	if role != "" {
		if _, err := c.DB.Super.Exec(ctx, `INSERT INTO grants (principal_id, org_id, role)
			SELECT $1, id, $3 FROM orgs WHERE name = $2`, pid, org, role); err != nil {
			c.t.Fatal(err)
		}
	}
	if _, err := c.DB.Super.Exec(ctx, `INSERT INTO credentials (principal_id, kind, lookup, expires_at) VALUES ($1, 'token', $2, $3)`,
		pid, lookup, time.Now().Add(24*time.Hour)); err != nil {
		c.t.Fatal(err)
	}
	return tok
}

// RepoURL is router r's URL for path, with credentials when token is set.
func (c *Cluster) RepoURL(r int, path, token string) string {
	u := c.GitURL(r)
	if token != "" {
		u = strings.Replace(u, "http://", fmt.Sprintf("http://git:%s@", token), 1)
	}
	return u + "/" + path + ".git"
}
