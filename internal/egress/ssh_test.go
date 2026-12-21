package egress

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestParseSSHArgs(t *testing.T) {
	user, host, port, cmd, err := parseSSHArgs([]string{"-o", "SendEnv=GIT_PROTOCOL", "-p", "2222", "-4", "git@example.com", "git-upload-pack '/x.git'"})
	if err != nil || user != "git" || host != "example.com" || port != 2222 || cmd != "git-upload-pack '/x.git'" {
		t.Fatalf("= %q %q %d %q %v", user, host, port, cmd, err)
	}
	for _, args := range [][]string{{"-G", "h", "c"}, {"-F", "cfg", "h", "c"}, {"h"}, {"-p"}} {
		if _, _, _, _, err := parseSSHArgs(args); err == nil {
			t.Errorf("%v parsed", args)
		}
	}
}

// The bridge serves only its own pipe, for its one remote and repo.
func TestSSHBridgeRefuses(t *testing.T) {
	b, err := StartSSHBridge(Dialer{}, SSHTarget{Host: "example.com", Port: 22, User: "git", Path: "/x.git"}, nil, ssh.InsecureIgnoreHostKey()) // #nosec G106 -- never dials: every case is refused first
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	f := strings.Fields(b.Command) // 'exe' PipeArg addr token
	addr, tok := f[len(f)-2], f[len(f)-1]
	for _, c := range []struct {
		token string
		args  []string
		want  string
	}{
		{"wrong", []string{"git@example.com", "git-upload-pack '/x.git'"}, "not this bridge's pipe"},
		{tok, []string{"git@internal.example", "git-upload-pack '/x.git'"}, "not the mirror's remote"},
		{tok, []string{"-p", "2222", "git@example.com", "git-upload-pack '/x.git'"}, "not the mirror's remote"},
		{tok, []string{"root@example.com", "git-upload-pack '/x.git'"}, "not the mirror's remote"},
		{tok, []string{"git@example.com", "sh -c id"}, "not the mirror's repo"},
		{tok, []string{"git@example.com", "git-upload-pack '/other.git'"}, "not the mirror's repo"},
	} {
		var stderr bytes.Buffer
		if code := runPipe(append([]string{addr, c.token}, c.args...), strings.NewReader(""), &bytes.Buffer{}, &stderr); code != 255 ||
			!strings.Contains(stderr.String(), c.want) {
			t.Errorf("%v: exit %d, %q; want %q", c.args, code, stderr.String(), c.want)
		}
	}
}
