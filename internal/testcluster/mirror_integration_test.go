//go:build integration

package testcluster

import (
	"encoding/base64"
	"net"
	"net/http"
	"net/http/cgi" // #nosec G504 -- tests serve git http-backend; Go is far past 1.6.3
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
)

// M6.X1 end to end: a pull mirror lands through the push path on every replica (and its
// checks apply), credentials go by reference, Push needs admin, and the egress policy
// decides what the nodes may reach.
func TestMirrors(t *testing.T) {
	g := newGitClient(t)
	root := t.TempDir()
	backend := &cgi.Handler{Path: filepath.Join(g.run(root, "--exec-path"), "git-http-backend"), Root: "/",
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + t.TempDir()}}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:s3cret"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/private/") && r.Header.Get("Authorization") != want {
			w.Header().Set("WWW-Authenticate", `Basic realm="t"`)
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	secrets := t.TempDir()
	if err := os.MkdirAll(filepath.Join(secrets, "mirrors"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secrets, "mirrors", "gh"), []byte(`{"token":"s3cret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{
		"GITDB_MIRROR_ALLOW=127.0.0.1", "GITDB_MIRROR_ALLOW_HTTP=true", "GITDB_MIRROR_PORTS=" + port,
		"GITDB_MIRROR_SECRETS=file:" + secrets, "GITDB_MIRROR_SECRET_PREFIX=mirrors",
	}})

	// The upstream: main with two commits, a tag, and (in private/) the same.
	up := filepath.Join(root, "up.git")
	g.run(root, "init", "-q", "--bare", up)
	g.run(up, "config", "http.receivepack", "true")
	src := t.TempDir()
	g.run(src, "init", "-q")
	writeFile(t, filepath.Join(src, "a.txt"), "a\n")
	g.run(src, "add", "-A")
	g.commit(src, "first", "1")
	tip := g.commit(src, "second", "2")
	g.run(src, "tag", "-a", "v1", "-m", "one")
	g.run(src, "push", "-q", up, "main", "v1")
	if err := os.MkdirAll(filepath.Join(root, "private"), 0o750); err != nil {
		t.Fatal(err)
	}
	g.run(root, "clone", "-q", "--bare", up, filepath.Join(root, "private", "up.git"))

	c.Seed("acme/mirror", false)
	alice, olga := c.Token("alice", "acme", "write"), c.Token("olga", "acme", "admin")
	ms := gitv1.NewMirrorServiceClient(c.APIConn(0))
	ctx := bearer(tctx(t), alice)
	res, err := ms.FetchMirror(ctx, &gitv1.FetchMirrorRequest{Header: wh("acme/mirror", ""), Remote: &gitv1.MirrorRemote{Url: srv.URL + "/up.git"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetChanges()) != 2 || res.GetHeader().GetGeneration() == 0 {
		t.Fatalf("Fetch = %v", res)
	}
	clone := t.TempDir()
	g.run(clone, "clone", "-q", c.RepoURL(0, "acme/mirror", alice), ".")
	if got := g.run(clone, "rev-parse", "origin/main"); got != tip {
		t.Fatalf("the mirror's main = %s, want %s", got, tip)
	}
	if got := g.run(clone, "rev-parse", "v1^{}"); got != tip {
		t.Fatalf("the mirror's v1 = %s", got)
	}
	// Up to date: nothing to write, the generation stays.
	again, err := ms.FetchMirror(ctx, &gitv1.FetchMirrorRequest{Header: wh("acme/mirror", ""), Remote: &gitv1.MirrorRemote{Url: srv.URL + "/up.git"}})
	if err != nil || len(again.GetChanges()) != 0 {
		t.Fatalf("a second Fetch = %v, %v", again, err)
	}

	// A credential by reference, for the private upstream.
	priv := &gitv1.MirrorRemote{Url: srv.URL + "/private/up.git"}
	_, err = ms.FetchMirror(ctx, &gitv1.FetchMirrorRequest{Header: wh("acme/mirror", ""), Remote: priv, Refspecs: []string{"+refs/heads/main:refs/heads/private"}})
	code(t, err, codes.FailedPrecondition)
	priv.Credential = &gitv1.MirrorCredential{SecretRef: "mirrors/gh#token", Username: "x-access-token"}
	if _, err := ms.FetchMirror(ctx, &gitv1.FetchMirrorRequest{Header: wh("acme/mirror", ""), Remote: priv,
		Refspecs: []string{"+refs/heads/main:refs/heads/private"}}); err != nil {
		t.Fatal(err)
	}

	// The push path's checks apply: a secret upstream is refused on a restricted repo.
	writeFile(t, filepath.Join(src, "creds.txt"), "aws_access_key_id = "+testAWSKey()+"\n")
	g.run(src, "add", "-A")
	g.commit(src, "oops", "3")
	g.run(src, "push", "-q", up, "main:leak")
	vault := c.Seed("acme/vault", false)
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE repos SET protection_level = 'restricted' WHERE id = $1`, int64(vault)); err != nil {
		t.Fatal(err)
	}
	_, err = ms.FetchMirror(ctx, &gitv1.FetchMirrorRequest{Header: wh("acme/vault", ""), Remote: &gitv1.MirrorRemote{Url: srv.URL + "/up.git"}})
	code(t, err, codes.PermissionDenied)
	if n := c.count(t, `SELECT count(*) FROM refs WHERE repo_id = $1`, int64(vault)); n != 0 {
		t.Fatalf("vault has %d refs after a blocked mirror fetch", n)
	}

	// Push needs admin, and sends the repo's refs out.
	down := filepath.Join(root, "down.git")
	g.run(root, "init", "-q", "--bare", down)
	g.run(down, "config", "http.receivepack", "true")
	preq := &gitv1.PushMirrorRequest{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: "acme/mirror"}},
		Remote: &gitv1.MirrorRemote{Url: srv.URL + "/down.git"}}
	_, err = ms.PushMirror(ctx, preq)
	code(t, err, codes.PermissionDenied)
	pr, err := ms.PushMirror(bearer(tctx(t), olga), preq)
	if err != nil {
		t.Fatal(err)
	}
	if len(pr.GetUpdates()) != 3 || pr.GetGeneration() == 0 { // main, private, v1
		t.Fatalf("Push = %v", pr)
	}
	if got := g.run(down, "rev-parse", "refs/heads/main"); got != tip {
		t.Fatalf("down's main = %s", got)
	}

	// The policy is the nodes': a remote outside it is refused before git dials.
	_, err = ms.FetchMirror(ctx, &gitv1.FetchMirrorRequest{Header: wh("acme/mirror", ""), Remote: &gitv1.MirrorRemote{Url: "http://169.254.169.254:" + port + "/up.git"}})
	code(t, err, codes.PermissionDenied)
	c.Check(t)
}
