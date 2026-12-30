package gitexec

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// A partial clone fetches blobs and trees by id. Those a ref reaches pass, at a branch tip
// or only in history; an object nothing references, or one the repo doesn't have, does not.
func TestUnreachableObject(t *testing.T) {
	t.Parallel()
	r := runner(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "repo.git")
	if err := r.Init(ctx, repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	blob := func(content string) string { return out(t, r, repo, content, "hash-object", "-w", "--stdin") }
	tree := func(entries string) string { return out(t, r, repo, entries, "mktree") }
	commit := func(tree, parent, msg string) string {
		args := []string{"-c", "user.name=t", "-c", "user.email=t@e", "commit-tree", tree, "-m", msg}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		return out(t, r, repo, "", args...)
	}

	old, sub := blob("old\n"), blob("in a directory\n")
	dir := tree("100644 blob " + sub + "\tg.txt\n")
	c1 := commit(tree("100644 blob "+old+"\tf.txt\n040000 tree "+dir+"\tdir\n"), "", "one")
	cur := blob("current\n")
	c2 := commit(tree("100644 blob "+cur+"\tf.txt\n040000 tree "+dir+"\tdir\n"), c1, "two")
	tagged := blob("only a tag reaches this\n")
	side := commit(tree("100644 blob "+tagged+"\tt.txt\n"), "", "tagged")
	tag := out(t, r, repo, "object "+side+"\ntype commit\ntag v1\ntagger t <t@e> 0 +0000\n\nv1\n", "mktag")
	out(t, r, repo, "", "update-ref", "refs/heads/main", c2)
	out(t, r, repo, "", "update-ref", "refs/tags/v1", tag)
	orphanBlob := blob("pushed, never committed\n")
	orphanCommit := commit(tree("100644 blob "+orphanBlob+"\tsecret.txt\n"), c2, "orphan")
	missing := strings.Repeat("ab", 20)

	for _, tc := range []struct {
		name  string
		wants []string
		heads []string
		bad   string
	}{
		{"a blob at the branch tip", []string{cur}, []string{c2}, ""},
		{"a tree at the branch tip", []string{dir}, []string{c2}, ""},
		{"a blob only in history", []string{old}, []string{c2}, ""},
		{"a blob only a tag reaches", []string{tagged}, []string{c2}, ""},
		{"an annotated tag", []string{tag}, []string{c2}, ""},
		{"without heads, from the full walk", []string{cur, old, dir}, nil, ""},
		{"a commit in history", []string{c1}, []string{c2}, ""},
		{"an orphan blob", []string{cur, orphanBlob}, []string{c2}, orphanBlob},
		{"an orphan commit", []string{orphanCommit}, []string{c2}, orphanCommit},
		{"a missing object", []string{old, missing}, []string{c2}, missing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad, err := r.UnreachableObject(ctx, repo, tc.wants, tc.heads)
			if err != nil {
				t.Fatal(err)
			}
			if bad != tc.bad {
				t.Fatalf("UnreachableObject = %q, want %q", bad, tc.bad)
			}
		})
	}
}

// Filters are offered to clients, but only the cheap ones.
func TestUploadPackFilters(t *testing.T) {
	t.Parallel()
	r := runner(t)
	ctx := context.Background()
	repo := filepath.Join(t.TempDir(), "repo.git")
	if err := r.Init(ctx, repo, "sha1"); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := r.UploadPack(ctx, repo, "version=2", true, nil, &b); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), "fetch=") || !strings.Contains(b.String(), "filter") {
		t.Fatalf("v2 capabilities don't offer filter:\n%q", b.String())
	}
}
