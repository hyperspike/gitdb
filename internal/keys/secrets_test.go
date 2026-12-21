package keys

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileSecrets(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "m", "3"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "m", "3", "gh"), []byte(`{"token":"abc"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := ParseSecrets("file:"+dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.Read(context.Background(), "m/3/gh#token"); err != nil || v != "abc" {
		t.Fatalf("Read = %q, %v", v, err)
	}
	if _, err := s.Read(context.Background(), "m/3/gh#user"); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("missing field: %v", err)
	}
	for _, ref := range []string{"m/3/gh", "../etc/passwd#x", "m/../3/gh#token", "/m/3/gh#token", "m//gh#token", "m/3/gh#to ken"} {
		if _, err := s.Read(context.Background(), ref); err == nil || errors.Is(err, ErrNoSecret) {
			t.Errorf("%q: %v", ref, err)
		}
	}
}
