package router

import (
	"regexp"
	"strings"
	"testing"
)

var normalPath = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}/[a-z0-9][a-z0-9._-]{0,99}$`)

// The path normaliser (M4.X2): whatever comes in over HTTP or SSH, a path it accepts is
// "org/name" in lower case with no traversal, normalising it again changes nothing, and
// parseGitPath agrees with it.
func FuzzNormalizeRepoPath(f *testing.F) {
	for _, s := range []string{"/acme/api.git", "acme/API", "//acme//api//", "/acme/../etc", "/a/b/c", "~/acme/api",
		"/acme/api.git.git", "/.git/x", "/acme/a..b", "/acme/%2e%2e", "/ACME/Api.GIT/", "/a/\x00", "/a/bK"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		out, ok := normalizeRepoPath(in)
		if !ok {
			if out != "" {
				t.Fatalf("%q refused but returned %q", in, out)
			}
			return
		}
		if !normalPath.MatchString(out) || strings.Contains(out, "..") || strings.HasSuffix(out, ".git") {
			t.Fatalf("%q normalised to %q", in, out)
		}
		if again, ok := normalizeRepoPath(out); !ok || again != out {
			t.Fatalf("%q: normalising %q again gave %q, %v", in, out, again, ok)
		}
		for _, ep := range []string{"/info/refs", "/git-upload-pack", "/git-receive-pack"} {
			if p, e, ok := parseGitPath(in + ep); !ok || p != out || "/"+e != ep {
				t.Fatalf("parseGitPath(%q) = %q, %q, %v; want %q", in+ep, p, e, ok, out)
			}
		}
	})
}
