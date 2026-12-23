//go:build integration

package testcluster

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	adminv1 "github.com/hyperspike/gitdb/api/gen/gitdb/admin/v1"
	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/store"
)

// Test secrets are assembled at run time so this file doesn't trip scanners itself.
func testAWSKey() string { return "AKIA" + "Z7QW3RTY5UIOJPLK" }

type scanRepo struct {
	t   *testing.T
	g   *gitClient
	dir string
	url string
}

// newScanRepo clones nothing: it starts a local repo with one clean commit pushed to url.
func newScanRepo(t *testing.T, g *gitClient, url string) *scanRepo {
	t.Helper()
	r := &scanRepo{t: t, g: g, dir: t.TempDir(), url: url}
	g.run(r.dir, "init", "-q")
	r.commit(map[string]string{"README.md": "# hello\n"})
	g.run(r.dir, "push", "-q", url, "main")
	return r
}

func (r *scanRepo) commit(files map[string]string) {
	r.t.Helper()
	for name, body := range files {
		p := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	r.g.run(r.dir, "add", "-A")
	r.g.run(r.dir, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "change")
}

func (r *scanRepo) push(opts ...string) (string, error) {
	args := []string{"push"}
	for _, o := range opts {
		args = append(args, "-o", o)
	}
	return r.g.try(r.dir, append(args, r.url, "main")...)
}

// reset drops the last commit, so the next test starts from what the server has.
func (r *scanRepo) reset() { r.g.run(r.dir, "reset", "-q", "--hard", "HEAD~1") }

// setupScan starts a cluster with acme/api (standard) and acme/vault (restricted), and returns
// a token for dev, an admin of acme.
func setupScan(t *testing.T, env ...string) (*Cluster, *gitdbCLI, string) {
	t.Helper()
	c := New(t, Options{Nodes: 3, Routers: 1, Env: env})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/api")
	admin.ok("repo", "create", "acme/vault")
	admin.ok("repo", "protect", "acme/vault", "restricted")
	admin.ok("user", "create", "dev")
	admin.ok("grant", "add", "acme", "--principal", "dev", "--role", "admin")
	dev, _ := admin.token("--for", "dev", "--expires", "7d")
	return c, admin, dev
}

func (c *Cluster) findings(t *testing.T, repo string) map[string]string {
	t.Helper()
	rows, err := c.DB.Super.Query(tctx(t), `SELECT f.rule_id || ':' || f.path, f.state || coalesce('/' || f.bypass_reason, '')
		|| CASE WHEN f.generation IS NULL THEN '' ELSE '@g' END
		FROM secret_findings f JOIN repos r ON r.id = f.repo_id WHERE r.path = $1`, repo)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

func (c *Cluster) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := c.DB.Super.QueryRow(tctx(t), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// M3.A3: the push-time secret scan, and what each finding means on standard and restricted
// repos (design §11.6, §11.9).
func TestSecretScan(t *testing.T) {
	c, admin, root := setupScan(t)
	g := newGitClient(t)
	api := newScanRepo(t, g, c.RepoURL(0, "acme/api", root))

	// A credential blocks, and is recorded as blocked without a generation.
	api.commit(map[string]string{"config.env": "AWS_ACCESS_KEY_ID=" + testAWSKey() + "\n"})
	out, err := api.push()
	if err == nil || !strings.Contains(out, "aws-access-token in config.env:1 (commit") || !strings.Contains(out, "gitdb.secret-bypass=") {
		t.Fatalf("credential push: %v\n%s", err, out)
	}
	if f := c.findings(t, "acme/api"); f["aws-access-token:config.env"] != "blocked" {
		t.Fatalf("findings %v", f)
	}
	wantIn(t, mustFail(api.push("gitdb.secret-bypass=because")), "must be tests, false_positive or fix_later")
	// A bypass with a reason commits it, audited.
	if out, err := api.push("gitdb.secret-bypass=false_positive"); err != nil {
		t.Fatalf("bypass: %v\n%s", err, out)
	}
	if f := c.findings(t, "acme/api"); f["aws-access-token:config.env"] != "bypassed/false_positive@g" {
		t.Fatalf("findings %v", f)
	}
	if n := c.count(t, `SELECT count(*) FROM audit_log WHERE action = 'secret_scan.bypass'`); n != 1 {
		t.Fatalf("%d bypass audit rows", n)
	}

	// PII alerts on standard: the push goes through, the finding is open.
	api.commit(map[string]string{"people.json": `{"name": "x", "ssn": "123-45-6789"}` + "\n"})
	if out, err := api.push(); err != nil {
		t.Fatalf("pii on standard: %v\n%s", err, out)
	}
	if f := c.findings(t, "acme/api"); f["us-ssn:people.json"] != "open@g" {
		t.Fatalf("findings %v", f)
	}

	// A live GitDB token blocks with no bypass; once revoked it's only an alert.
	tok, id := admin.token("--description", "leaky")
	api.commit(map[string]string{"deploy/ci.sh": "export GITDB_TOKEN=" + tok + "\n"})
	wantIn(t, mustFail(api.push("gitdb.secret-bypass=tests")), "live GitDB token")
	admin.ok("token", "revoke", jsonID(id))
	if out, err := api.push(); err != nil {
		t.Fatalf("revoked token: %v\n%s", err, out)
	}
	if f := c.findings(t, "acme/api"); f["gitdb-token:deploy/ci.sh"] != "open@g" {
		t.Fatalf("findings %v", f)
	}

	// Restricted: PII blocks too, and a bypass needs a repo admin's approval.
	vault := newScanRepo(t, g, c.RepoURL(0, "acme/vault", root))
	vault.commit(map[string]string{"export.txt": "This document is EXPORT CONTROLLED.\n"})
	wantIn(t, mustFail(vault.push()), "export-controlled-banner in export.txt:1")
	wantIn(t, mustFail(vault.push("gitdb.secret-bypass=fix_later")), "need a repo admin's approval")
	wantIn(t, mustFail(vault.push("gitdb.secret-bypass=fix_later", "gitdb.secret-bypass-approval=apr_nope")), "not valid for this repo")
	vault.reset()

	// Clean pushes and deletes scan nothing new.
	api.commit(map[string]string{"README.md": "# changed\n"})
	if out, err := api.push(); err != nil {
		t.Fatalf("clean push: %v\n%s", err, out)
	}

	// Over gRPC, as a forge does it (root here is dev, the org's admin): list a repo's findings, resolve one, set a level, approve
	// a bypass.
	adm := adminv1.NewAdminServiceClient(c.APIConn(0))
	rootCtx := bearer(tctx(t), root)
	apiRepo := &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/api"}}
	ls, err := adm.ListSecretFindings(rootCtx, &adminv1.ListSecretFindingsRequest{Repository: apiRepo})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]*adminv1.SecretFinding{}
	for _, f := range ls.GetFindings() {
		byKey[f.GetRuleId()+":"+f.GetPath()+":"+f.GetState()] = f
	}
	ssn, blocked := byKey["us-ssn:people.json:open"], byKey["aws-access-token:config.env:blocked"]
	if ssn == nil || blocked == nil || ssn.GetCategory() != "pii" || ssn.GetLine() != 1 || ssn.GetCommit() == "" ||
		ssn.GetCreatedAt() == nil || byKey["aws-access-token:config.env:bypassed"].GetBypassReason() != "false_positive" {
		t.Fatalf("findings over gRPC: %v", ls.GetFindings())
	}
	if open, _ := adm.ListSecretFindings(rootCtx, &adminv1.ListSecretFindingsRequest{Repository: apiRepo, State: "open"}); len(open.GetFindings()) != 2 {
		t.Fatalf("open findings: %v", open.GetFindings())
	}
	if v, _ := adm.ListSecretFindings(rootCtx, &adminv1.ListSecretFindingsRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/vault"}}}); len(v.GetFindings()) == 0 {
		t.Fatal("vault has no findings")
	}
	if _, err := adm.ResolveSecretFinding(rootCtx, &adminv1.ResolveSecretFindingRequest{Repository: apiRepo, Id: ssn.GetId(), State: "false_positive"}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := adm.ResolveSecretFinding(rootCtx, &adminv1.ResolveSecretFindingRequest{Repository: apiRepo, Id: blocked.GetId(), State: "resolved"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("resolving a blocked finding: %v", err)
	}
	if _, err := adm.ResolveSecretFinding(rootCtx, &adminv1.ResolveSecretFindingRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/vault"}},
		Id: ssn.GetId(), State: "resolved"}); status.Code(err) != codes.NotFound {
		t.Fatalf("resolving another repo's finding: %v", err)
	}
	pr, err := adm.SetRepoProtection(rootCtx, &adminv1.SetRepoProtectionRequest{Repository: apiRepo, Level: "restricted"})
	if err != nil || pr.GetRepo().GetProtectionLevel() != "restricted" {
		t.Fatalf("protect: %v %v", pr, err)
	}
	if _, err := adm.SetRepoProtection(rootCtx, &adminv1.SetRepoProtectionRequest{Repository: apiRepo, Level: "max"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("a bad level: %v", err)
	}
	ap, err := adm.CreateBypassApproval(rootCtx, &adminv1.CreateBypassApprovalRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/vault"}}, Note: "export notice"})
	if err != nil || !strings.HasPrefix(ap.GetId(), "apr_") || ap.GetPushOption() != "gitdb.secret-bypass-approval="+ap.GetId() || ap.GetExpiresAt() == nil {
		t.Fatalf("approval: %v %v", ap, err)
	}
}

func mustFail(out string, err error) string {
	if err == nil {
		return "unexpectedly succeeded:\n" + out
	}
	return out
}

// F34: pushes over each cap. Standard repos accept them, audit the skip and queue a rescan;
// restricted repos refuse them. A blob over the size cap isn't scanned on either level.
func TestSecretScanCaps(t *testing.T) {
	c, _, root := setupScan(t, "GITDB_SECRET_SCAN_MAX_PATHS=20", "GITDB_SECRET_SCAN_MAX_LINES=1000",
		"GITDB_SECRET_SCAN_MAX_BLOB=8 KiB")
	g := newGitClient(t)
	api := newScanRepo(t, g, c.RepoURL(0, "acme/api", root))
	vault := newScanRepo(t, g, c.RepoURL(0, "acme/vault", root))

	many := map[string]string{"z/config.env": "AWS_ACCESS_KEY_ID=" + testAWSKey() + "\n"}
	for i := range 25 {
		many[fmt.Sprintf("f/%02d.txt", i)] = fmt.Sprintf("file %d\n", i)
	}
	long := map[string]string{"long.txt": strings.Repeat("a\n", 1500)} // 3 KB: under the blob cap
	big := map[string]string{"big.txt": strings.Repeat("x", 10<<10) + "\nAWS_ACCESS_KEY_ID=" + testAWSKey() + "\n"}

	for name, files := range map[string]map[string]string{"max_paths": many, "max_lines": long} {
		vault.commit(files)
		wantIn(t, mustFail(vault.push()), "secret scan couldn't finish ("+name+")")
		vault.reset()
		api.commit(files)
		if out, err := api.push(); err != nil {
			t.Fatalf("%s on standard: %v\n%s", name, err, out)
		}
		if n := c.count(t, `SELECT count(*) FROM audit_log WHERE action = 'secret_scan.skipped' AND target->>'reason' = $1`, name); n != 1 {
			t.Fatalf("%s: %d skip audit rows", name, n)
		}
	}
	if n := c.count(t, `SELECT count(*) FROM secret_scan_queue WHERE reason = 'skipped' AND done_at IS NULL`); n != 2 {
		t.Fatalf("%d rescan jobs queued", n)
	}
	// The key hidden among too many paths wasn't scanned at push time.
	if f := c.findings(t, "acme/api"); len(f) != 0 {
		t.Fatalf("findings %v", f)
	}

	for _, r := range []*scanRepo{api, vault} {
		r.commit(big)
		if out, err := r.push(); err != nil {
			t.Fatalf("oversize blob: %v\n%s", err, out)
		}
	}

	// The budget: a separate cluster whose budget is used up at once.
	c2, _, root2 := setupScan(t, "GITDB_SECRET_SCAN_BUDGET=1ns")
	api2 := newScanRepo(t, g, c2.RepoURL(0, "acme/api", root2))
	vault2 := &scanRepo{t: t, g: g, dir: t.TempDir(), url: c2.RepoURL(0, "acme/vault", root2)}
	g.run(vault2.dir, "init", "-q")
	vault2.commit(map[string]string{"a.txt": "a\n"})
	wantIn(t, mustFail(vault2.push()), "secret scan couldn't finish (budget)")
	api2.commit(map[string]string{"a.txt": "a\n"})
	if out, err := api2.push(); err != nil {
		t.Fatalf("budget on standard: %v\n%s", err, out)
	}
	if n := c2.count(t, `SELECT count(*) FROM audit_log WHERE action = 'secret_scan.skipped' AND target->>'reason' = 'budget'`); n != 2 { // api2's first push too
		t.Fatalf("%d budget skip audit rows", n)
	}
}

// M3.A3: the reconciler rescans a push whose scan was skipped, revokes a live GitDB token
// it finds in a public repo, and re-baselines repos when the rule set changes, without
// recording a finding twice.
func TestSecretRescan(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Env: []string{"GITDB_SECRET_SCAN_MAX_PATHS=10"}})
	root, err := store.Bootstrap(tctx(t), c.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	admin := newCLI(t, c.GitURL(0), root)
	admin.ok("org", "create", "acme")
	admin.ok("repo", "create", "acme/pub", "--public")
	admin.ok("user", "create", "dev")
	admin.ok("grant", "add", "acme", "--principal", "dev", "--role", "admin")
	dev, _ := admin.token("--for", "dev", "--expires", "7d")
	leaked, _ := admin.token("--for", "dev", "--expires", "7d", "--description", "about to leak")
	g := newGitClient(t)
	pub := newScanRepo(t, g, c.RepoURL(0, "acme/pub", dev))

	files := map[string]string{"ci/env.sh": "export GITDB_TOKEN=" + leaked + "\nAWS_ACCESS_KEY_ID=" + testAWSKey() + "\n"}
	for i := range 12 {
		files[fmt.Sprintf("f/%02d.txt", i)] = fmt.Sprintf("%d\n", i)
	}
	pub.commit(files)
	if out, err := pub.push(); err != nil { // too many paths: accepted unscanned on standard
		t.Fatalf("push: %v\n%s", err, out)
	}
	leakedCLI := newCLI(t, c.GitURL(0), leaked)
	leakedCLI.ok("whoami") // still live

	eventually(t, "the rescan to revoke the leaked token", func() bool {
		c.Clock().Advance(31 * time.Second)
		f := c.findings(t, "acme/pub")
		return f["gitdb-token:ci/env.sh"] == "revoked@g" && f["aws-access-token:ci/env.sh"] == "open@g"
	})
	eventually(t, "the revoked token to stop working", func() bool {
		_, err := leakedCLI.try("whoami")
		return err != nil
	})
	if n := c.count(t, `SELECT count(*) FROM audit_log WHERE action = 'credential.revoke_leaked'`); n != 1 {
		t.Fatalf("%d revoke audit rows", n)
	}
	if n := c.count(t, `SELECT count(*) FROM secret_scan_queue WHERE reason = 'skipped' AND done_at IS NULL`); n != 0 {
		t.Fatalf("%d rescan jobs left", n)
	}

	// A rule change re-baselines the repo: a full scan, which finds nothing new.
	before := c.count(t, `SELECT count(*) FROM secret_findings`)
	// The repo's first baseline is done already: wait for one more, not for any.
	baselines := c.count(t, `SELECT count(*) FROM secret_scan_queue WHERE reason = 'baseline' AND done_at IS NOT NULL`)
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE secret_scan_baselines SET rules_version = 'old'`); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the baseline", func() bool {
		c.Clock().Advance(31 * time.Second)
		return c.count(t, `SELECT count(*) FROM secret_scan_queue WHERE reason = 'baseline' AND done_at IS NOT NULL`) > baselines &&
			c.count(t, `SELECT count(*) FROM secret_scan_baselines WHERE rules_version = 'old'`) == 0
	})
	if n := c.count(t, `SELECT count(*) FROM secret_findings`); n != before {
		t.Fatalf("baseline added %d findings already recorded", n-before)
	}
	if v := c.count(t, `SELECT count(*) FROM secret_scan_baselines WHERE rules_version = 'old'`); v != 0 {
		t.Fatal("baseline still at the old rules")
	}
}
