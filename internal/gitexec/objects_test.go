package gitexec

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"testing"
)

// commitFile writes a one-file commit with the given parent ("" for a root) into repo.
func commitFile(t *testing.T, r *Runner, repo, name, content, parent string) string {
	t.Helper()
	blob := out(t, r, repo, content, "hash-object", "-w", "--stdin")
	tree := out(t, r, repo, "100644 blob "+blob+"\t"+name+"\n", "mktree")
	args := []string{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit-tree", tree, "-m", name}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return out(t, r, repo, "", args...)
}

func TestObjectsAndAncestry(t *testing.T) {
	r := runner(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "r.git")
	if err := r.Init(ctx, repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	c1 := commitFile(t, r, repo, "a.txt", "one\n", "")
	if err := r.UpdateRefs(ctx, repo, []RefUpdate{{Name: "refs/heads/main", New: c1}}, ""); err != nil {
		t.Fatal(err)
	}
	c2 := commitFile(t, r, repo, "b.txt", "two\n", c1)
	side := commitFile(t, r, repo, "c.txt", "three\n", "")

	for _, tc := range []struct {
		old, new string
		want     bool
	}{{c1, c2, true}, {c2, c1, false}, {c1, side, false}} {
		got, err := r.IsAncestor(ctx, repo, nil, tc.old, tc.new)
		if err != nil || got != tc.want {
			t.Errorf("IsAncestor(%s, %s) = %v, %v", tc.old[:7], tc.new[:7], got, err)
		}
	}
	if _, err := r.IsAncestor(ctx, repo, nil, c1, "0123456789012345678901234567890123456789"); err == nil {
		t.Error("IsAncestor of a missing object succeeded")
	}

	objs, err := r.NewObjects(ctx, repo, nil, []string{c2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var paths, types []string
	for _, o := range objs {
		paths, types = append(paths, o.Path), append(types, o.Type)
	}
	if !slices.Contains(paths, "b.txt") || slices.Contains(paths, "a.txt") || !slices.Contains(types, "commit") || !slices.Contains(types, "blob") {
		t.Fatalf("new objects: %+v", objs)
	}
	if all, err := r.NewObjects(ctx, repo, nil, []string{c2}, []string{}); err != nil || len(all) <= len(objs) {
		t.Fatalf("with nothing excluded: %d objects, %v", len(all), err)
	}

	or := r.OpenObjectReader(ctx, repo, nil)
	defer func() { _ = or.Close() }()
	var blob string
	for _, o := range objs {
		if o.Path == "b.txt" {
			blob = o.OID
		}
	}
	for range 2 { // the second read checks the previous body was skipped
		o, _, err := or.Read(c2)
		if err != nil || o.Type != "commit" {
			t.Fatalf("read commit: %+v %v", o, err)
		}
		o, body, err := or.Read(blob)
		if err != nil || o.Type != "blob" || o.Size != 4 {
			t.Fatalf("read blob: %+v %v", o, err)
		}
		if b, _ := io.ReadAll(body); string(b) != "two\n" {
			t.Fatalf("blob content %q", b)
		}
	}
	if _, _, err := or.Read("0123456789012345678901234567890123456789"); !errors.Is(err, ErrMissing) {
		t.Fatalf("missing object: %v", err)
	}
	if o, _, err := or.Read(c1); err != nil || o.Type != "commit" {
		t.Fatalf("read after a missing object: %+v %v", o, err)
	}
	if err := or.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
