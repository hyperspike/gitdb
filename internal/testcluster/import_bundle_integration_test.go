//go:build integration && failpoints

package testcluster

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// importBundle streams bundle to ImportBundle in 64 KiB messages, the header on the first.
func importBundle(ctx context.Context, conn grpc.ClientConnInterface, repo string, bundle []byte) (*gitv1.ImportBundleResponse, error) {
	st, err := gitv1.NewMirrorServiceClient(conn).ImportBundle(ctx)
	if err != nil {
		return nil, err
	}
	m := &gitv1.ImportBundleRequest{Header: wh(repo, ""), Timeout: durationpb.New(time.Hour)}
	for first := true; first || len(bundle) > 0; first = false {
		n := min(len(bundle), 64<<10)
		m.Data, bundle = bundle[:n], bundle[n:]
		if err := st.Send(m); err != nil {
			break // the answer says why
		}
		m = &gitv1.ImportBundleRequest{}
	}
	return st.CloseAndRecv()
}

// getBundle reads GetBundle's whole stream.
func getBundle(ctx context.Context, t *testing.T, conn grpc.ClientConnInterface, repo string) ([]byte, []*gitv1.Ref) {
	t.Helper()
	st, err := gitv1.NewArchiveServiceClient(conn).GetBundle(ctx, &gitv1.GetBundleRequest{
		Header: &gitv1.ReadHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: repo}}}})
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	var refs []*gitv1.Ref
	for {
		m, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return data, refs
		}
		if err != nil {
			t.Fatal(err)
		}
		if m.GetHeader() != nil {
			refs = m.GetRefs()
		}
		data = append(data, m.GetData()...)
	}
}

// An org export's round trip: history with secrets in it, imported into one repo, bundled by
// GetBundle and imported from the bundle into a regulated repo, lands with the same refs; the
// secret scan runs afterwards and records what it finds as bypassed. A bundle that isn't an
// import's, that is malformed, or that comes from someone the forge doesn't name changes no ref.
func TestImportBundle(t *testing.T) {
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
	ic.forge.set(botID, true, 0)
	tip := ic.upstream(t, "old", map[string]string{"aws.txt": "aws_access_key_id = " + testAWSKey() + "\n", "ci.sh": "export GITDB_TOKEN=" + leaked + "\n"})
	asBot, asDev := bearer(tctx(t), bot), bearer(tctx(t), dev)
	conn := ic.APIConn(0)

	ic.admin.ok("repo", "create", "acme/source")
	if _, err := gitv1.NewMirrorServiceClient(conn).FetchMirror(asBot, ic.fetch("acme/source", "old")); err != nil {
		t.Fatal(err)
	}
	data, refs := getBundle(asBot, t, conn, "acme/source")
	if len(refs) != 1 || refs[0].GetName() != "refs/heads/main" || refs[0].GetTarget() != tip {
		t.Fatalf("bundle refs = %v", refs)
	}

	// A bundle on top of history the repo doesn't have.
	clone := t.TempDir()
	ic.g.run(clone, "clone", "-q", filepath.Join(ic.root, "old.git"), ".")
	ic.g.commit(clone, "more", "2")
	thinPath := filepath.Join(t.TempDir(), "thin.bundle")
	ic.g.run(clone, "bundle", "create", "-q", thinPath, tip+"..HEAD")
	thin, err := os.ReadFile(thinPath) // #nosec G304 -- the test's own temp file
	if err != nil {
		t.Fatal(err)
	}

	const repo = "acme/dest"
	ic.admin.ok("repo", "create", repo)
	ic.admin.ok("repo", "protect", repo, "regulated")
	noRefs := func(what string) {
		t.Helper()
		if n := ic.count(t, `SELECT count(*) FROM refs f JOIN repos r ON r.id = f.repo_id WHERE r.path = $1`, repo); n != 0 {
			t.Fatalf("%s: %d refs", what, n)
		}
	}
	_, err = importBundle(asDev, conn, repo, data)
	code(t, err, codes.PermissionDenied)
	_, err = importBundle(asBot, conn, repo, thin)
	code(t, err, codes.FailedPrecondition)
	_, err = importBundle(asBot, conn, repo, data[:len(data)-40])
	code(t, err, codes.InvalidArgument)
	_, err = importBundle(asBot, conn, repo, []byte("# v2 git bundle\n"))
	code(t, err, codes.InvalidArgument)
	noRefs("after refused imports")

	res, err := importBundle(asBot, conn, repo, data)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetChanges()) != 1 || res.GetChanges()[0].GetNewTarget() != tip || res.GetHeader().GetGeneration() == 0 {
		t.Fatalf("import = %v", res)
	}
	got := t.TempDir()
	ic.g.run(got, "clone", "-q", ic.RepoURL(0, repo, dev), ".")
	if head := ic.g.run(got, "rev-parse", "origin/main"); head != tip {
		t.Fatalf("main = %s, want %s", head, tip)
	}
	if again, err := importBundle(asBot, conn, repo, data); err != nil || len(again.GetChanges()) != 0 {
		t.Fatalf("a second import = %v, %v", again, err)
	}

	scanReq := &gitv1.GetImportScanRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: repo}}}
	var sc *gitv1.GetImportScanResponse
	eventually(t, "the import's scan", func() bool {
		ic.Clock().Advance(31 * time.Second)
		sc, err = gitv1.NewMirrorServiceClient(conn).GetImportScan(asBot, scanReq)
		return err == nil && sc.GetState() == gitv1.GetImportScanResponse_STATE_DONE
	})
	if sc.GetFindings() != 2 || sc.GetLiveTokens() != 1 {
		t.Fatalf("scan = %v", sc)
	}
	if f := ic.findings(t, repo); f["aws-access-token:aws.txt"] != "bypassed/imported@g" || f["gitdb-token:ci.sh"] != "open@g" {
		t.Fatalf("findings = %v", f)
	}
	ic.Check(t)
}

// A bundle over mirror_max_input_size is refused, and changes no ref.
func TestImportBundleLimit(t *testing.T) {
	noise := make([]byte, 2<<20)
	_, _ = rand.Read(noise)
	ic := setupImport(t, true, false, "GITDB_MAX_PACK_INPUT_SIZE=1MiB", "GITDB_MIRROR_MAX_INPUT_SIZE=1500KiB")
	ic.Seed("acme/big", false)
	tok, id := ic.Token("bot", "acme", "write"), ic.User("bot", "acme", "")
	ic.forge.set(id, true, 0)
	ic.upstream(t, "big", map[string]string{"blob.bin": string(noise)})
	path := filepath.Join(t.TempDir(), "big.bundle")
	ic.g.run(filepath.Join(ic.root, "big.git"), "bundle", "create", "-q", path, "main")
	data, err := os.ReadFile(path) // #nosec G304 -- the test's own temp file
	if err != nil {
		t.Fatal(err)
	}
	_, err = importBundle(bearer(tctx(t), tok), ic.APIConn(0), "acme/big", data)
	code(t, err, codes.ResourceExhausted)
	wantIn(t, err.Error(), "mirror_max_input_size")
	if n := ic.count(t, `SELECT count(*) FROM refs f JOIN repos r ON r.id = f.repo_id WHERE r.path = 'acme/big'`); n != 0 {
		t.Fatalf("%d refs after an oversized bundle", n)
	}
}
