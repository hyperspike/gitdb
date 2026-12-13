package router

import (
	"fmt"
	"strings"
	"testing"
)

func TestParseGitPath(t *testing.T) {
	for _, c := range []struct{ in, repo, ep string }{
		{"/acme/api.git/info/refs", "acme/api", "info/refs"},
		{"/acme/api/git-upload-pack", "acme/api", "git-upload-pack"},
		{"/Acme/API.git/git-receive-pack", "acme/api", "git-receive-pack"},
		{"/acme/a.b-c_d/info/refs", "acme/a.b-c_d", "info/refs"},
		{"/acme/../x/info/refs", "", ""},
		{"/acme/a..b/info/refs", "", ""},
		{"/acme/info/refs", "", ""},
		{"/a/b/c/info/refs", "", ""},
		{"/acme/.hidden/info/refs", "", ""},
		{"/acme/api.git.git/info/refs", "", ""},
		{"/acme/api/HEAD", "", ""},
	} {
		repo, ep, ok := parseGitPath(c.in)
		if ok != (c.repo != "") || repo != c.repo || ep != c.ep {
			t.Errorf("%s: got %q %q %v", c.in, repo, ep, ok)
		}
	}
}

func TestCheckRefName(t *testing.T) {
	for _, ok := range []string{"refs/heads/main", "refs/tags/v1.0", "refs/heads/feature/x-y"} {
		if err := checkRefName(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"HEAD", "main", "refs/heads/", "refs/heads/a..b", "refs/heads/.x", "refs/heads/x.lock",
		"refs/heads/a b", "refs/heads/a~1", "refs/heads/a^", "refs/heads/a:b", "refs/heads/a@{1}", "refs//x", "refs/heads/x.", "refs/heads/a\x01"} {
		if checkRefName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func pkt(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }

func TestReadPushRequest(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	body := pkt(a+" "+b+" refs/heads/main\x00report-status side-band-64k push-options\n") +
		pkt(strings.Repeat("0", 40)+" "+b+" refs/tags/v1\n") + "0000" + pkt("ci.skip\n") + "0000" + "PACK..."
	req, err := readPushRequest(strings.NewReader(body), "sha1")
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Commands) != 2 || req.Commands[0].Name != "refs/heads/main" || req.Commands[1].Name != "refs/tags/v1" ||
		!isZeroID(req.Commands[1].Old) || !req.Caps.Has("side-band-64k") || len(req.Options) != 1 || req.Options[0] != "ci.skip" {
		t.Fatalf("%+v", req)
	}
	rest := make([]byte, 7)
	if n, _ := req.Pack.Read(rest); string(rest[:n]) != "PACK..." {
		t.Fatalf("pack = %q", rest[:n])
	}
	for _, bad := range []string{pkt("zz "+b+" refs/heads/x\n") + "0000", pkt(a+" "+b+"\n") + "0000", "00"} {
		if _, err := readPushRequest(strings.NewReader(bad), "sha1"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The receive-pack command parser (M4.X2): an accepted request has well-formed object ids, and
// every ref name the ref-name check lets through is one git would accept.
func FuzzReadPushRequest(f *testing.F) {
	f.Add([]byte(pkt(strings.Repeat("a", 40)+" "+strings.Repeat("b", 40)+" refs/heads/main\x00atomic\n") + "0000"))
	f.Add([]byte(pkt(strings.Repeat("0", 40)+" "+strings.Repeat("b", 40)+" refs/heads/x\x00push-options\n") + "0000" + pkt("ci.skip") + "0000PACK"))
	f.Add([]byte(pkt("shallow "+strings.Repeat("c", 40)) + pkt(strings.Repeat("a", 40)+" "+strings.Repeat("b", 40)+" refs/../x\n") + "0000"))
	f.Fuzz(func(t *testing.T, b []byte) {
		for _, format := range []string{"sha1", "sha256"} {
			req, err := readPushRequest(strings.NewReader(string(b)), format)
			if err != nil {
				continue
			}
			want := 20
			if format == "sha256" {
				want = 32
			}
			for _, c := range req.Commands {
				if len(c.Old) != want || len(c.New) != want {
					t.Fatalf("%s: ids of %d and %d bytes", format, len(c.Old), len(c.New))
				}
				if checkRefName(c.Name) == nil {
					checkGitRefName(t, c.Name)
				}
			}
		}
	})
}

// checkGitRefName restates git check-ref-format's rules independently of checkRefName.
func checkGitRefName(t *testing.T, name string) {
	t.Helper()
	bad := !strings.HasPrefix(name, "refs/") || strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsAny(name, " ~^:?*[\\\x7f") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, "/")
	for _, c := range []byte(name) {
		bad = bad || c < 0x20
	}
	for _, comp := range strings.Split(name, "/") {
		bad = bad || comp == "" || comp[0] == '.' || strings.HasSuffix(comp, ".lock")
	}
	if bad {
		t.Fatalf("ref name %q accepted", name)
	}
}

func FuzzCheckRefName(f *testing.F) {
	for _, s := range []string{"refs/heads/main", "refs/heads/../x", "refs/heads/a.lock", "HEAD", "refs/heads/.x", "refs/heads/a@{1}",
		"refs//x", "refs/heads/x/", "refs/tags/v1.0", "refs/heads/\x00", "refs/heads/caf\xc3\xa9"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		if checkRefName(name) == nil {
			checkGitRefName(t, name)
		}
	})
}
