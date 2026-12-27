//go:build integration && failpoints

package testcluster

import (
	"context"
	"encoding/json"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/hyperspike/gitdb/internal/authzprovider"
)

// lfsForge also serves Git LFS.
type lfsForge struct {
	*forge
	last authzprovider.Request
	err  error
}

func (f *lfsForge) LFSAuthenticate(_ context.Context, r authzprovider.Request) (authzprovider.LFSAuth, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = r
	return authzprovider.LFSAuth{Href: "https://forge.test/" + r.RepoPath + ".git/info/lfs",
		Header: map[string]string{"Authorization": "Bearer s3cr3t"}, ExpiresIn: 15 * time.Minute}, f.err
}

// asked returns the last request, under the lock the server's goroutine takes.
func (f *lfsForge) asked() authzprovider.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last
}

// git-lfs-authenticate on the SSH door answers with the forge's LFS address and credential, for
// callers who may read or write; without a forge that has LFS, there is no such command.
func TestLFSAuthenticate(t *testing.T) {
	needSSH(t)
	sock := filepath.Join(shortTempDir(t), "authz.sock")
	lis, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &lfsForge{forge: &forge{levels: map[int64]authzprovider.Op{}}}
	srv := grpc.NewServer()
	authzprovider.Register(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_AUTHZ_PROVIDER_ADDR=unix://" + sock}})
	repo := c.Seed("acme/api", false)
	rita, wanda, nora := c.SSHKey("rita", "acme", "", ""), c.SSHKey("wanda", "acme", "", ""), c.SSHKey("nora", "acme", "", "")
	f.set(c.User("rita", "acme", ""), authzprovider.Read)
	f.set(c.User("wanda", "acme", ""), authzprovider.Write)

	run := func(key, cmd string) (string, string, int) {
		t.Helper()
		args := strings.Fields(SSHCommand(key, "-p", portOf(c.SSHAddr(0)), "-T", "git@127.0.0.1"))
		x := exec.CommandContext(tctx(t), args[0], append(args[1:], cmd)...) // #nosec G204 -- test
		var stdout, stderr strings.Builder
		x.Stdout, x.Stderr = &stdout, &stderr
		_ = x.Run()
		return stdout.String(), stderr.String(), x.ProcessState.ExitCode()
	}
	out, msg, code := run(rita, "git-lfs-authenticate /acme/api.git download")
	var got struct {
		Href      string
		Header    map[string]string
		ExpiresIn int `json:"expires_in"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 || got.Href != "https://forge.test/acme/api.git/info/lfs" ||
		got.Header["Authorization"] != "Bearer s3cr3t" || got.ExpiresIn != 900 {
		t.Fatalf("download: %d %q %q %v", code, out, msg, err)
	}
	if last := f.asked(); last.AuthMethod != "ssh_key" || last.Credential == 0 || last.Repo != int64(repo) || last.ClientIP == "" || last.Op != authzprovider.Read {
		t.Fatalf("the forge was asked %+v", last)
	}
	if out, _, code := run(wanda, "git-lfs-authenticate acme/api.git upload"); code != 0 || !strings.Contains(out, "forge.test") || f.asked().Op != authzprovider.Write {
		t.Fatalf("upload: %d %q %+v", code, out, f.asked())
	}
	for _, x := range []struct {
		what, key, cmd, msg string
		code                int
	}{
		{"a reader uploads", rita, "git-lfs-authenticate acme/api.git upload", "permission denied", 128},
		{"no access", nora, "git-lfs-authenticate acme/api.git download", "repository not found", 128},
		{"no repo", wanda, "git-lfs-authenticate acme/nope.git download", "repository not found", 128},
		{"no operation", wanda, "git-lfs-authenticate acme/api.git", "gitdb:", 1},
		{"LFS over SSH alone", wanda, "git-lfs-transfer acme/api.git upload", "git-lfs-transfer: not found", 127},
	} {
		if out, msg, code := run(x.key, x.cmd); code != x.code || !strings.Contains(msg, x.msg) || out != "" {
			t.Errorf("%s: %d %q %q", x.what, code, out, msg)
		}
	}
	for err, want := range map[error]int{authzprovider.ErrDenied: 128, status.Error(codes.Unimplemented, ""): 127, status.Error(codes.Unavailable, ""): 128} {
		f.mu.Lock()
		f.err = err
		f.mu.Unlock()
		if out, msg, code := run(wanda, "git-lfs-authenticate acme/api.git upload"); code != want || out != "" {
			t.Errorf("the forge says %v: %d %q %q", err, code, out, msg)
		}
	}
}
