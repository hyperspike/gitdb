//go:build integration && failpoints

package testcluster

import (
	"bufio"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http/cgi" // #nosec G504 -- tests serve git http-backend; Go is far past 1.6.3
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/authzprovider"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/store"
	"github.com/hyperspike/gitdb/internal/transport"
)

// importForge is a fake AuthzProvider: every user may read and write, but not refs/pull/, and
// importer may import while importing is set.
type importForge struct {
	mu        sync.Mutex
	importer  int64
	importing bool
	asked     int
	stopAfter int // the forge ends the import after this many answers; 0 never
}

func (f *importForge) set(importer int64, importing bool, stopAfter int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.importer, f.importing, f.asked, f.stopAfter = importer, importing, 0, stopAfter
}

func (f *importForge) Check(_ context.Context, r authzprovider.Request) (authzprovider.Decision, time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Principal == 0 {
		return authzprovider.Decision{}, time.Hour, nil // anonymous
	}
	switch r.Op {
	case authzprovider.Import:
		f.asked++
		ok := f.importing && r.Principal == f.importer && (f.stopAfter == 0 || f.asked <= f.stopAfter)
		return authzprovider.Decision{Allow: ok}, time.Hour, nil
	case authzprovider.Read:
		return authzprovider.Decision{Allow: true}, time.Hour, nil
	}
	return authzprovider.Decision{Allow: !strings.HasPrefix(r.Ref, "refs/pull/"), Reason: "refs/pull/ is the forge's"}, time.Hour, nil
}

type importCluster struct {
	*Cluster
	forge *importForge
	g     *gitClient
	root  string // the upstream's repos
	url   string
	admin *gitdbCLI
}

func setupImport(t *testing.T, provider, rec bool, env ...string) *importCluster {
	t.Helper()
	ic := &importCluster{forge: &importForge{}, g: newGitClient(t), root: t.TempDir()}
	srv := httptest.NewServer(&cgi.Handler{Path: filepath.Join(ic.g.run(ic.root, "--exec-path"), "git-http-backend"), Root: "/",
		Env: []string{"GIT_PROJECT_ROOT=" + ic.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + t.TempDir()}})
	t.Cleanup(srv.Close)
	ic.url = srv.URL
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	env = append(env, "GITDB_MIRROR_ALLOW=127.0.0.1", "GITDB_MIRROR_ALLOW_HTTP=true", "GITDB_MIRROR_PORTS="+port)
	if provider {
		sock := filepath.Join(shortTempDir(t), "authz.sock")
		lis, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		gs := grpc.NewServer()
		authzprovider.Register(gs, ic.forge)
		go func() { _ = gs.Serve(lis) }()
		t.Cleanup(gs.Stop)
		env = append(env, "GITDB_AUTHZ_PROVIDER_ADDR=unix://"+sock)
	}
	ic.Cluster = New(t, Options{Nodes: 3, Routers: 1, Reconciler: rec, Env: env})
	root, err := store.Bootstrap(tctx(t), ic.DB.DSN("gitdb_migrator"), "root", 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ic.admin = newCLI(t, ic.GitURL(0), root)
	return ic
}

// upstream makes a repo on the other server with files in one commit, on main and refs/pull/1/head.
func (ic *importCluster) upstream(t *testing.T, name string, files map[string]string) string {
	t.Helper()
	up, src := filepath.Join(ic.root, name+".git"), t.TempDir()
	ic.g.run(ic.root, "init", "-q", "--bare", up)
	ic.g.run(src, "init", "-q")
	for n, body := range files {
		writeFile(t, filepath.Join(src, n), body)
	}
	ic.g.run(src, "add", "-A")
	tip := ic.g.commit(src, "old history", "1")
	ic.g.run(src, "push", "-q", up, "main", "main:refs/pull/1/head")
	return tip
}

func (ic *importCluster) fetch(repo, name string) *gitv1.FetchMirrorRequest {
	return &gitv1.FetchMirrorRequest{Header: wh(repo, ""), Remote: &gitv1.MirrorRemote{Url: ic.url + "/" + name + ".git"},
		Refspecs:      []string{"+refs/heads/*:refs/heads/*", "+refs/pull/*:refs/pull/*"},
		ImportHistory: true, Timeout: durationpb.New(2 * time.Hour)}
}

// An import lands history with secrets in it at every protection level, records them as
// bypassed, and reports a gitdb token that still works. Only the principal the forge names may
// import, only while it says so, and an ordinary fetch or push is as strict as before.
func TestImportHistory(t *testing.T) {
	ic := setupImport(t, true, true)
	ic.admin.ok("org", "create", "acme")
	ic.admin.ok("user", "create", "bot")
	ic.admin.ok("user", "create", "dev")
	for _, u := range []string{"bot", "dev"} {
		ic.admin.ok("grant", "add", "acme", "--principal", u, "--role", "write")
	}
	bot, _ := ic.admin.token("--for", "bot", "--expires", "7d")
	dev, _ := ic.admin.token("--for", "dev", "--expires", "7d")
	leaked, _ := ic.admin.token("--for", "dev", "--expires", "7d", "--description", "about to leak")
	var botID int64
	if err := ic.DB.Super.QueryRow(tctx(t), `SELECT id FROM principals WHERE name = 'bot'`).Scan(&botID); err != nil {
		t.Fatal(err)
	}
	tip := ic.upstream(t, "old", map[string]string{"aws.txt": "aws_access_key_id = " + testAWSKey() + "\n", "ci.sh": "export GITDB_TOKEN=" + leaked + "\n"})
	ms := gitv1.NewMirrorServiceClient(ic.APIConn(0))
	asBot, asDev := bearer(tctx(t), bot), bearer(tctx(t), dev)

	for _, level := range []string{"standard", "restricted", "regulated"} {
		repo := "acme/" + level
		ic.admin.ok("repo", "create", repo)
		ic.admin.ok("repo", "protect", repo, level)
		scanReq := &gitv1.GetImportScanRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: repo}}}

		// Not importing; not the importer; cancelled between admission and commit.
		ic.forge.set(botID, false, 0)
		_, err := ms.FetchMirror(asBot, ic.fetch(repo, "old"))
		code(t, err, codes.PermissionDenied)
		_, err = ms.GetImportScan(asBot, scanReq)
		code(t, err, codes.PermissionDenied)
		ic.forge.set(botID, true, 0)
		_, err = ms.FetchMirror(asDev, ic.fetch(repo, "old"))
		code(t, err, codes.PermissionDenied)
		_, err = ms.GetImportScan(asDev, scanReq)
		code(t, err, codes.PermissionDenied)
		ic.forge.set(botID, true, 2)
		_, err = ms.FetchMirror(asBot, ic.fetch(repo, "old"))
		code(t, err, codes.PermissionDenied)
		if n := ic.count(t, `SELECT count(*) FROM refs f JOIN repos r ON r.id = f.repo_id WHERE r.path = $1`, repo); n != 0 {
			t.Fatalf("%s: %d refs after refused imports", repo, n)
		}

		// Without import_history the importer is anyone: the token blocks, and refs/pull/ is refused.
		ic.forge.set(botID, true, 0)
		plain := ic.fetch(repo, "old")
		plain.ImportHistory = false
		_, err = ms.FetchMirror(asBot, plain)
		code(t, err, codes.PermissionDenied)
		plain.Refspecs = plain.Refspecs[:1]
		_, err = ms.FetchMirror(asBot, plain)
		code(t, err, codes.PermissionDenied)

		if sc, err := ms.GetImportScan(asBot, scanReq); err != nil || sc.GetState() != gitv1.GetImportScanResponse_STATE_NONE {
			t.Fatalf("%s: scan before the import = %v, %v", repo, sc, err)
		}
		res, err := ms.FetchMirror(asBot, ic.fetch(repo, "old"))
		if err != nil {
			t.Fatalf("%s: %v", repo, err)
		}
		if len(res.GetChanges()) != 2 {
			t.Fatalf("%s: import = %v", repo, res)
		}
		clone := t.TempDir()
		ic.g.run(clone, "clone", "-q", ic.RepoURL(0, repo, dev), ".")
		if got := ic.g.run(clone, "rev-parse", "origin/main"); got != tip {
			t.Fatalf("%s: main = %s, want %s", repo, got, tip)
		}
		var sc *gitv1.GetImportScanResponse
		eventually(t, "the import's scan", func() bool {
			ic.Clock().Advance(31 * time.Second)
			sc, err = ms.GetImportScan(asBot, scanReq)
			return err == nil && sc.GetState() == gitv1.GetImportScanResponse_STATE_DONE
		})
		if sc.GetFindings() != 2 || sc.GetLiveTokens() != 1 || len(sc.GetRules()) != 2 {
			t.Fatalf("%s: scan = %v", repo, sc)
		}
		f := ic.findings(t, repo)
		if f["aws-access-token:aws.txt"] != "bypassed/imported@g" || f["gitdb-token:ci.sh"] != "open@g" {
			t.Fatalf("%s: findings = %v", repo, f)
		}

		// A sync that only deletes brings in nothing to scan.
		gone := ic.fetch(repo, "old")
		gone.Refspecs, gone.Prune = []string{"+refs/none/*:refs/pull/*"}, true
		if res, err := ms.FetchMirror(asBot, gone); err != nil || len(res.GetChanges()) != 1 {
			t.Fatalf("%s: a sync that deletes = %v, %v", repo, res, err)
		}
		if sc, err := ms.GetImportScan(asBot, scanReq); err != nil || sc.GetState() != gitv1.GetImportScanResponse_STATE_DONE {
			t.Fatalf("%s: scan after a sync that deletes = %v, %v", repo, sc, err)
		}

		// A later push is held to the repo's level again.
		writeFile(t, filepath.Join(clone, "more.sh"), "GITDB_TOKEN="+leaked+" # again\n")
		ic.g.run(clone, "add", "-A")
		ic.g.commit(clone, "leak", "2")
		wantIn(t, ic.g.pushFails(clone, ic.RepoURL(0, repo, dev), "HEAD:main"), "live GitDB token")
	}

	// Revoked, the token no longer holds an import up.
	if _, err := ic.DB.Super.Exec(tctx(t), `UPDATE credentials SET revoked_at = now() WHERE id IN (SELECT credential_id FROM secret_findings WHERE state = 'open')`); err != nil {
		t.Fatal(err)
	}
	sc, err := ms.GetImportScan(asBot, &gitv1.GetImportScanRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/standard"}}})
	if err != nil || sc.GetLiveTokens() != 0 || sc.GetFindings() != 2 {
		t.Fatalf("scan after the revocation = %v, %v", sc, err)
	}
	ic.Check(t)
}

// An import's pack is bounded by mirror_max_input_size, everything else by
// max_pack_input_size, and without a provider nobody may import.
func TestImportLimits(t *testing.T) {
	noise := func(n int) string {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		return string(b)
	}
	files := map[string]string{"blob.bin": noise(2 << 20)}
	for _, tc := range []struct {
		name string
		max  string
		ok   bool
	}{{"over the push limit", "20MiB", true}, {"over the import limit", "1500KiB", false}} {
		t.Run(tc.name, func(t *testing.T) {
			ic := setupImport(t, true, false, "GITDB_MAX_PACK_INPUT_SIZE=1MiB", "GITDB_MIRROR_MAX_INPUT_SIZE="+tc.max)
			ic.Seed("acme/big", false)
			tok, id := ic.Token("bot", "acme", "write"), ic.User("bot", "acme", "")
			ic.forge.set(id, true, 0)
			ic.upstream(t, "big", files)
			ms := gitv1.NewMirrorServiceClient(ic.APIConn(0))
			ctx := bearer(tctx(t), tok)
			plain := ic.fetch("acme/big", "big")
			plain.ImportHistory, plain.Refspecs = false, plain.Refspecs[:1]
			if _, err := ms.FetchMirror(ctx, plain); err == nil {
				t.Fatal("an ordinary fetch passed max_pack_input_size")
			}
			_, err := ms.FetchMirror(ctx, ic.fetch("acme/big", "big"))
			if tc.ok && err != nil {
				t.Fatal(err)
			}
			if !tc.ok {
				code(t, err, codes.ResourceExhausted)
			}
		})
	}
	t.Run("no provider", func(t *testing.T) {
		ic := setupImport(t, false, false)
		ic.Seed("acme/r", false)
		ic.upstream(t, "r", map[string]string{"a": "a\n"})
		_, err := gitv1.NewMirrorServiceClient(ic.APIConn(0)).FetchMirror(bearer(tctx(t), ic.Token("olga", "acme", "admin")), ic.fetch("acme/r", "r"))
		code(t, err, codes.PermissionDenied)
	})
}

// TestMeasureImport times an import and samples the disk the nodes use, for choosing
// mirror_max_input_size. It is skipped unless GITDB_MEASURE_IMPORT_MIB is set, with
// GITDB_MEASURE_IMPORT_REFS branches besides main. It needs about seven times the size on disk.
func TestMeasureImport(t *testing.T) {
	mib, _ := strconv.Atoi(os.Getenv("GITDB_MEASURE_IMPORT_MIB"))
	refs, _ := strconv.Atoi(os.Getenv("GITDB_MEASURE_IMPORT_REFS"))
	if mib <= 0 {
		t.Skip("set GITDB_MEASURE_IMPORT_MIB")
	}
	ic := setupImport(t, true, false)
	ic.Seed("acme/big", false)
	tok, id := ic.Token("bot", "acme", "write"), ic.User("bot", "acme", "")
	ic.forge.set(id, true, 0)

	up := filepath.Join(ic.root, "big.git")
	ic.g.run(ic.root, "init", "-q", "--bare", up)
	pr, pw := io.Pipe()
	go func() {
		w := bufio.NewWriterSize(pw, 1<<20)
		noise := make([]byte, 1<<20)
		for i := range mib {
			_, _ = rand.Read(noise)
			_, _ = fmt.Fprintf(w, "commit refs/heads/main\ncommitter a <a@example.com> %d +0000\ndata 1\nx\nM 100644 inline f%d\ndata %d\n", 1700000000+i, i, len(noise))
			_, _ = w.Write(noise)
			_, _ = w.WriteString("\n")
		}
		for i := range refs {
			_, _ = fmt.Fprintf(w, "reset refs/heads/feature/%06d\nfrom refs/heads/main\n\n", i)
		}
		_ = w.Flush()
		_ = pw.Close()
	}()
	if err := ic.g.git.Run(context.Background(), gitexec.Cmd{Dir: up, Stdin: pr, Class: gitexec.Bulk,
		Args: []string{"-c", "core.bigFileThreshold=512k", "fast-import", "--quiet"}}); err != nil {
		t.Fatal(err)
	}

	usage := func(dir string) (n int64) {
		_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
			return nil
		})
		return n
	}
	peak := map[transport.NodeID]int64{}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			for _, n := range ic.Nodes() {
				peak[n] = max(peak[n], usage(ic.DataDir(n)))
			}
			select {
			case <-stop:
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	start := time.Now()
	res, err := gitv1.NewMirrorServiceClient(ic.APIConn(0)).FetchMirror(bearer(ctx, tok), ic.fetch("acme/big", "big"))
	took := time.Since(start)
	close(stop)
	<-stopped
	if err != nil {
		t.Fatalf("after %v: %v", took, err)
	}
	t.Logf("%d MiB, %d refs changed: %v", mib, len(res.GetChanges()), took.Round(time.Millisecond))
	for _, n := range ic.Nodes() {
		t.Logf("node %s: peak %d MiB, after %d MiB", n, peak[n]>>20, usage(ic.DataDir(n))>>20)
	}
}
