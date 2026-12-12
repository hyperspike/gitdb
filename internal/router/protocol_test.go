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
	for _, bad := range []string{pkt("zz " + b + " refs/heads/x\n") + "0000", pkt(a+" "+b+"\n") + "0000", "00"} {
		if _, err := readPushRequest(strings.NewReader(bad), "sha1"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func FuzzReadPushRequest(f *testing.F) {
	f.Add([]byte(pkt(strings.Repeat("a", 40)+" "+strings.Repeat("b", 40)+" refs/heads/main\x00atomic\n") + "0000"))
	f.Fuzz(func(_ *testing.T, b []byte) {
		_, _ = readPushRequest(strings.NewReader(string(b)), "sha1")
	})
}
