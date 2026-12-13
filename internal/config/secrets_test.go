package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hyperspike/gitdb/internal/config"
)

// Secret files readable by others are refused at startup (M4.X1); group access is allowed, as a
// Kubernetes Secret with defaultMode 0440 needs.
func TestCheckSecretFiles(t *testing.T) {
	dir := t.TempDir()
	file := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good, group, world := file("good", 0o600), file("group", 0o440), file("world", 0o644)
	link := filepath.Join(dir, "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}

	var r config.Router
	r.TLS.KeyFile = good
	r.HTTPSKeyFile = link
	r.SSHHostKeyFiles = group + ", " + good
	r.PG.DSN = "postgres://u@h/db?sslmode=verify-full&sslkey=" + good
	if err := config.CheckSecretFiles(&r); err != nil {
		t.Fatalf("good files refused: %v", err)
	}

	r.SSHHostKeyFiles = good + "," + world
	r.PlatformKEKFile = world
	r.PG.DSN = "host=h sslkey=" + world + " passfile=" + filepath.Join(dir, "missing")
	err := config.CheckSecretFiles(&r)
	if err == nil {
		t.Fatal("world-readable files accepted")
	}
	for _, want := range []string{"ssh_host_key_files", "platform_kek_file", "pg.dsn sslkey", "pg.dsn passfile", "accessible by others"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q doesn't mention %q", err, want)
		}
	}

	var n config.Node
	n.ObjectStore.SecretKeyFile = dir // a directory
	if err := config.CheckSecretFiles(&n); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("directory: %v", err)
	}
	var rc config.Reconciler
	rc.KEKTokenFile = world
	if err := config.CheckSecretFiles(&rc); err == nil {
		t.Fatal("world-readable kek_token_file accepted")
	}
}

func TestDSNHasPassword(t *testing.T) {
	for dsn, want := range map[string]bool{
		"postgres://u:pw@h/db":                     true,
		"postgres://u@h/db?password=pw":            true,
		"host=h user=u password=pw":                true,
		"postgres://u@h/db?sslcert=/c&sslkey=/k":   false,
		"host=h user=u passfile=/run/secrets/pass": false,
	} {
		if got := config.DSNHasPassword(dsn); got != want {
			t.Errorf("%s: %v, want %v", dsn, got, want)
		}
	}
}
