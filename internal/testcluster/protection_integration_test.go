//go:build integration

package testcluster

import (
	"encoding/json"
	"strings"
	"testing"
)

// M3.A4: the protection-level controls of design §11.6 through the API and CLI: the org
// default, public_read forbidden above standard, bypass approvals from a second admin on
// restricted repos, listing and resolving findings, and changing levels.
func TestProtectionLevels(t *testing.T) {
	c, admin, devTok := setupScan(t)
	dev := newCLI(t, c.GitURL(0), devTok)
	admin.ok("user", "create", "sec")
	admin.ok("user", "create", "rita")
	admin.ok("grant", "add", "acme", "--principal", "sec", "--role", "admin")
	admin.ok("grant", "add", "acme", "--principal", "rita", "--role", "write")
	secTok, _ := admin.token("--for", "sec", "--expires", "7d")
	ritaTok, _ := admin.token("--for", "rita", "--expires", "7d")
	sec, rita := newCLI(t, c.GitURL(0), secTok), newCLI(t, c.GitURL(0), ritaTok)

	// The org default: new repos start at it; public_read is refused above standard.
	dev.ok("org", "protection-default", "set", "acme", "restricted")
	dev.fails("403", "org", "protection-default", "set", "acme", "regulated") // site admins only
	rita.fails("403", "org", "protection-default", "set", "acme", "standard")
	dev.ok("repo", "create", "acme/r2")
	if n := c.count(t, `SELECT count(*) FROM repos WHERE path = 'acme/r2' AND protection_level = 'restricted'`); n != 1 {
		t.Fatal("acme/r2 didn't inherit the org default")
	}
	dev.fails("400", "repo", "create", "acme/open", "--public")
	dev.ok("org", "protection-default", "set", "acme", "standard")
	dev.ok("repo", "create", "acme/open", "--public")
	dev.fails("400", "repo", "protection", "set", "acme/open", "restricted") // public: lower public_read first

	// Bypass approvals: restricted only, from a repo admin, used once, by someone else.
	dev.fails("400", "secret-bypass", "approve", "acme/api")
	rita.fails("403", "secret-bypass", "approve", "acme/vault")
	dev.fails("400", "secret-bypass", "approve", "acme/vault", "--expires", "200h")
	approval := func(cli *gitdbCLI) string {
		t.Helper()
		var a struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(cli.ok("secret-bypass", "approve", "acme/vault", "--note", "fixture")), &a); err != nil || !strings.HasPrefix(a.ID, "apr_") {
			t.Fatalf("approval: %v %q", err, a.ID)
		}
		return a.ID
	}
	g := newGitClient(t)
	vault := newScanRepo(t, g, c.RepoURL(0, "acme/vault", devTok))
	vault.commit(map[string]string{"fixtures/aws.env": "AWS_ACCESS_KEY_ID=" + testAWSKey() + "\n"})
	own := approval(dev)
	wantIn(t, mustFail(vault.push("gitdb.secret-bypass=tests", "gitdb.secret-bypass-approval="+own)), "used, expired, or your own")
	apr := approval(sec)
	if out, err := vault.push("gitdb.secret-bypass=tests", "gitdb.secret-bypass-approval="+apr); err != nil {
		t.Fatalf("approved bypass: %v\n%s", err, out)
	}
	if f := c.findings(t, "acme/vault"); f["aws-access-token:fixtures/aws.env"] != "bypassed/tests@g" {
		t.Fatalf("findings %v", f)
	}
	vault.commit(map[string]string{"fixtures/aws2.env": "AWS_ACCESS_KEY_ID=" + "AKIA" + "QW3RTY5UIOJPLKZ7" + "\n"})
	wantIn(t, mustFail(vault.push("gitdb.secret-bypass=tests", "gitdb.secret-bypass-approval="+apr)), "used, expired, or your own")
	vault.reset()

	// Findings: org and repo admins list and resolve them; writers can't.
	var list []struct {
		ID    int64  `json:"id"`
		Repo  string `json:"repo"`
		State string `json:"state"`
	}
	if err := json.Unmarshal([]byte(dev.ok("secret-finding", "list", "acme/vault", "--state", "bypassed")), &list); err != nil || len(list) != 1 || list[0].Repo != "acme/vault" {
		t.Fatalf("list: %v %+v", err, list)
	}
	rita.fails("403", "secret-finding", "list", "acme")
	rita.fails("403", "secret-finding", "resolve", "acme", jsonID(list[0].ID), "--as", "used_in_tests")
	sec.ok("secret-finding", "resolve", "acme", jsonID(list[0].ID), "--as", "used_in_tests")
	sec.fails("400", "secret-finding", "resolve", "acme", jsonID(list[0].ID))
	if f := c.findings(t, "acme/vault"); f["aws-access-token:fixtures/aws.env"] != "used_in_tests/tests@g" {
		t.Fatalf("findings %v", f)
	}

	// Lowering needs a second admin; regulated a site admin.
	if out := dev.ok("repo", "protection", "set", "acme/vault", "standard"); !strings.Contains(out, "pending") {
		t.Fatalf("first admin: %s", out)
	}
	if out := sec.ok("repo", "protection", "set", "acme/vault", "standard"); !strings.Contains(out, "applied") {
		t.Fatalf("second admin: %s", out)
	}
	dev.fails("403", "repo", "protection", "set", "acme/vault", "regulated")
	admin.ok("repo", "protection", "set", "acme/vault", "regulated")
}
