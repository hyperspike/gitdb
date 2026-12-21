package gitapi

import (
	"encoding/base64"
	"net"
	"net/http"
	"net/http/cgi" // #nosec G504 -- tests serve git http-backend; Go is far past 1.6.3
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/egress"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/keys"
)

// gitHTTP serves the bare repos under root with git http-backend; /private/ needs Basic
// x-access-token:s3cret.
func gitHTTP(t *testing.T, root string) (*httptest.Server, int) {
	t.Helper()
	exec := git(t, root, "--exec-path")
	backend := &cgi.Handler{Path: filepath.Join(exec, "git-http-backend"), Root: "/",
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + t.TempDir()}}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:s3cret"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/private/") {
			if r.Header.Get("Authorization") != want {
				w.Header().Set("WWW-Authenticate", `Basic realm="t"`)
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	_, ps, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	port, _ := strconv.Atoi(ps)
	return srv, port
}

func code(err error) codes.Code { return status.Code(err) }

func TestMirrorCompute(t *testing.T) {
	root := t.TempDir()
	srv, port := gitHTTP(t, root)
	secrets := t.TempDir()
	if err := os.MkdirAll(filepath.Join(secrets, "mirrors"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secrets, "mirrors", "gh"), []byte(`{"token":"s3cret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loop := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	f := newFixture(t)
	f.config = func(c *Config) {
		c.MirrorConcurrency = 2
		c.Egress = egress.Policy{Allow: loop, AllowHTTP: true, Ports: []int{port}}
		c.Secrets, c.SecretPrefix = keys.FileSecrets{Dir: secrets}, "mirrors"
	}
	f.serve()

	// The upstream: the fixture's repo, then a new commit on main, a branch and a tag.
	up := filepath.Join(root, "up.git")
	git(t, root, "clone", "-q", "--bare", f.work, up)
	git(t, up, "config", "http.receivepack", "true")
	other := t.TempDir()
	git(t, other, "clone", "-q", up, ".")
	git(t, other, "commit", "-q", "--allow-empty", "-m", "upstream")
	next := git(t, other, "rev-parse", "HEAD")
	git(t, other, "tag", "-a", "v2", "-m", "two")
	git(t, other, "push", "-q", "origin", "HEAD:refs/heads/main", "HEAD:refs/heads/extra", "refs/tags/v2")
	if err := os.MkdirAll(filepath.Join(root, "private"), 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, root, "clone", "-q", "--bare", up, filepath.Join(root, "private", "up.git"))

	fetch := func(req *gitv1.FetchMirrorRequest) (*nodev1.ComputeResult, []byte, error) {
		if req.Remote == nil {
			req.Remote = &gitv1.MirrorRemote{Url: srv.URL + "/up.git"}
		}
		return f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MirrorFetch{MirrorFetch: req}})
	}
	changed := func(res *nodev1.ComputeResult) map[string]string {
		m := map[string]string{}
		for _, c := range res.GetChanges() {
			m[c.GetName()] = c.GetNewTarget()
		}
		return m
	}

	res, pack, err := fetch(&gitv1.FetchMirrorRequest{})
	if err != nil {
		t.Fatal(err)
	}
	ch := changed(res)
	if len(ch) != 3 || ch["refs/heads/main"] != next || ch["refs/heads/extra"] != next || ch["refs/tags/v2"] == "" || len(pack) == 0 {
		t.Fatalf("fetch = %v (pack %d bytes)", res.GetChanges(), len(pack))
	}
	f.land(res, pack)
	if res, _, err := fetch(&gitv1.FetchMirrorRequest{}); err != nil || len(res.GetChanges()) != 0 {
		t.Fatalf("a second fetch = %v, %v", res.GetChanges(), err)
	}

	// A rewound branch: rejected without +, taken with it; prune deletes what's gone.
	git(t, up, "update-ref", "refs/heads/feature", f.ids["first"])
	git(t, up, "update-ref", "-d", "refs/heads/extra")
	res, _, err = fetch(&gitv1.FetchMirrorRequest{Refspecs: []string{"refs/heads/*:refs/heads/*"}})
	if err != nil || len(res.GetChanges()) != 0 || len(res.GetRejected()) != 1 || res.GetRejected()[0].GetName() != "refs/heads/feature" ||
		res.GetRejected()[0].GetReason() != "non-fast-forward" {
		t.Fatalf("non-force fetch = %v %v, %v", res.GetChanges(), res.GetRejected(), err)
	}
	res, pack, err = fetch(&gitv1.FetchMirrorRequest{Refspecs: []string{"+refs/heads/*:refs/mirror/*"}, Prune: true})
	if ch := changed(res); err != nil || len(ch) != 2 || ch["refs/mirror/feature"] != f.ids["first"] || ch["refs/mirror/main"] != next {
		t.Fatalf("fetch into refs/mirror = %v, %v", res.GetChanges(), err)
	}
	f.land(res, pack)
	res, pack, err = fetch(&gitv1.FetchMirrorRequest{Prune: true})
	if ch := changed(res); err != nil || len(ch) != 2 || ch["refs/heads/feature"] != f.ids["first"] || ch["refs/heads/extra"] != "" {
		t.Fatalf("forced, pruning fetch = %v, %v", res.GetChanges(), err)
	}
	if _, ok := changed(res)["refs/heads/extra"]; !ok {
		t.Fatal("prune didn't delete refs/heads/extra")
	}
	f.land(res, pack)

	// Credentials: by reference, only under the prefix; never in the URL.
	priv := &gitv1.MirrorRemote{Url: srv.URL + "/private/up.git"}
	if _, _, err := fetch(&gitv1.FetchMirrorRequest{Remote: priv}); code(err) != codes.FailedPrecondition {
		t.Fatalf("private without a credential: %v", err)
	}
	priv.Credential = &gitv1.MirrorCredential{SecretRef: "mirrors/gh#token", Username: "x-access-token"}
	if res, _, err := fetch(&gitv1.FetchMirrorRequest{Remote: priv, Refspecs: []string{"+refs/heads/main:refs/heads/priv"}}); err != nil ||
		changed(res)["refs/heads/priv"] != next {
		t.Fatalf("private with a credential = %v, %v", res.GetChanges(), err)
	}
	for ref, want := range map[string]codes.Code{"mirrors/none#token": codes.FailedPrecondition, "other/gh#token": codes.PermissionDenied,
		"mirrors/../x#token": codes.InvalidArgument} {
		priv.Credential.SecretRef = ref
		if _, _, err := fetch(&gitv1.FetchMirrorRequest{Remote: priv}); code(err) != want {
			t.Errorf("secret_ref %s: %v, want %v", ref, err, want)
		}
	}
	for u, want := range map[string]codes.Code{
		"http://x-access-token:s3cret@" + strings.TrimPrefix(srv.URL, "http://") + "/up.git": codes.InvalidArgument,
		"file:///etc": codes.InvalidArgument, "ssh://git@example.com/x.git": codes.InvalidArgument, "ext::sh -c id": codes.InvalidArgument,
	} {
		if _, _, err := fetch(&gitv1.FetchMirrorRequest{Remote: &gitv1.MirrorRemote{Url: u}}); code(err) != want {
			t.Errorf("url %s: %v, want %v", u, err, want)
		}
	}
	for _, rs := range []string{"refs/heads/*", "main:main", "refs/heads/*:refs/heads/x", "refs/heads/../x:refs/x", "refs/*/*:refs/*/*"} {
		if _, _, err := fetch(&gitv1.FetchMirrorRequest{Refspecs: []string{rs}}); code(err) != codes.InvalidArgument {
			t.Errorf("refspec %q: %v", rs, err)
		}
	}

	// Push: from the replica's refs to another bare repo, then up to date, then pruned.
	down := filepath.Join(root, "down.git")
	git(t, root, "init", "-q", "--bare", down)
	git(t, down, "config", "http.receivepack", "true")
	push := func(req *gitv1.PushMirrorRequest) (*nodev1.ComputeResult, error) {
		req.Remote = &gitv1.MirrorRemote{Url: srv.URL + "/down.git"}
		res, pack, err := f.compute(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MirrorPush{MirrorPush: req}})
		if len(pack) > 0 || len(res.GetChanges()) > 0 {
			t.Fatal("a push changed the replica")
		}
		return res, err
	}
	res, err = push(&gitv1.PushMirrorRequest{})
	if err != nil {
		t.Fatal(err)
	}
	st := map[string]gitv1.MirrorRefStatus_Status{}
	for _, u := range res.GetPushed() {
		st[u.GetName()] = u.GetStatus()
	}
	if st["refs/heads/main"] != gitv1.MirrorRefStatus_STATUS_CREATED || st["refs/tags/v1"] != gitv1.MirrorRefStatus_STATUS_CREATED {
		t.Fatalf("push = %v", res.GetPushed())
	}
	if got := git(t, down, "rev-parse", "refs/heads/main"); got != git(t, f.work, "rev-parse", "refs/heads/main") {
		t.Fatalf("down's main = %s", got)
	}
	if _, ok := st["refs/mirror/main"]; ok {
		t.Fatal("pushed a ref no refspec names")
	}
	git(t, down, "update-ref", "refs/heads/stale", next)
	git(t, down, "update-ref", "refs/heads/feature", next) // diverged from ours
	res, err = push(&gitv1.PushMirrorRequest{Refspecs: []string{"refs/heads/*:refs/heads/*"}, Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	st = map[string]gitv1.MirrorRefStatus_Status{}
	for _, u := range res.GetPushed() {
		st[u.GetName()] = u.GetStatus()
	}
	if st["refs/heads/stale"] != gitv1.MirrorRefStatus_STATUS_DELETED || st["refs/heads/feature"] != gitv1.MirrorRefStatus_STATUS_REJECTED ||
		st["refs/heads/main"] != gitv1.MirrorRefStatus_STATUS_UP_TO_DATE {
		t.Fatalf("pruning push = %v", res.GetPushed())
	}

	// The egress policy: without the loopback allowed, nothing goes out.
	f.config = func(c *Config) {
		c.MirrorConcurrency = 2
		c.Egress = egress.Policy{AllowHTTP: true, Ports: []int{port}}
	}
	f.serve()
	if _, _, err := fetch(&gitv1.FetchMirrorRequest{}); code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("fetch from the loopback: %v", err)
	}
	if _, _, err := fetch(&gitv1.FetchMirrorRequest{Remote: &gitv1.MirrorRemote{Url: "https://localhost:" + strconv.Itoa(port) + "/up.git"}}); code(err) != codes.PermissionDenied {
		t.Fatalf("https to localhost: %v", err)
	}
	f.config = func(c *Config) { c.Egress = egress.Policy{Allow: loop, AllowHTTP: true, Ports: []int{port}} }
	f.serve()
	if _, _, err := fetch(&gitv1.FetchMirrorRequest{}); code(err) != codes.Unimplemented {
		t.Fatalf("mirrors off: %v", err)
	}
	f.config = func(c *Config) { c.MirrorConcurrency = 1 }
	f.serve()
	if _, _, err := fetch(&gitv1.FetchMirrorRequest{}); code(err) != codes.PermissionDenied {
		t.Fatalf("plain http by default: %v", err)
	}
}
