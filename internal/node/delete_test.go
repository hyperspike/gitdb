package node

import (
	"context"
	"errors"
	"os"
	"testing"
)

// DeleteRepo and DeletePool remove the directory, leave nothing aside, and are idempotent.
func TestDeleteRepoAndPool(t *testing.T) {
	n, _, _ := setup(t)
	ctx := context.Background()
	if _, err := n.CreateRepo(ctx, 9, "sha1", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := n.ensurePool(ctx, 4, "sha1"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := n.DeleteRepo(ctx, 9); err != nil {
			t.Fatal(err)
		}
		if err := n.DeletePool(ctx, 4); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{n.RepoDir(9), n.PoolDir(4)} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still there: %v", dir, err)
		}
		entries, _ := os.ReadDir(dir + "/..")
		for _, e := range entries {
			t.Errorf("left behind next to %s: %s", dir, e.Name())
		}
	}
	if err := n.DeleteRepo(ctx, 0); err == nil {
		t.Error("deleted repo 0")
	}
}
