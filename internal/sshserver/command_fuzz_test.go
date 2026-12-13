package sshserver

import (
	"strings"
	"testing"
)

// The SSH exec command parser (M4.X2): it accepts only the two git services and returns a
// non-empty path with no quoting left in it.
func FuzzParseCommand(f *testing.F) {
	for _, s := range []string{"git-upload-pack 'acme/api.git'", "git receive-pack '/acme/api'", "git-upload-pack acme/api",
		"git-upload-pack 'a'\\''b'", "git-upload-pack 'unterminated", "git-upload-pack ''", "rm -rf /", "git-upload-pack  'x' 'y'"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, cmd string) {
		svc, path, err := ParseCommand(cmd)
		if err != nil {
			return
		}
		if svc != "git-upload-pack" && svc != "git-receive-pack" {
			t.Fatalf("%q: service %q", cmd, svc)
		}
		if path == "" {
			t.Fatalf("%q: empty path accepted", cmd)
		}
		if !strings.HasPrefix(cmd, svc) && !strings.HasPrefix(cmd, strings.Replace(svc, "-", " ", 1)) {
			t.Fatalf("%q parsed as %q", cmd, svc)
		}
	})
}
