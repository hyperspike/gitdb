package gitapi

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

// getBundle reads GetBundle's whole stream from f's repo.
func getBundle(t *testing.T, f *fixture) ([]byte, []*gitv1.Ref) {
	t.Helper()
	st, err := gitv1.NewArchiveServiceClient(f.conn).GetBundle(f.ctx, &gitv1.GetBundleRequest{Header: hdr()})
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	var refs []*gitv1.Ref
	for {
		m, err := st.Recv()
		if errors.Is(err, io.EOF) {
			return data, refs
		}
		if err != nil {
			t.Fatal(err)
		}
		if m.GetHeader() != nil {
			refs = m.GetRefs()
		}
		data = append(data, m.GetData()...)
	}
}

// importInto points f at a new empty bare repo of format, with mirrors on, and returns an
// ImportBundle compute against it.
func importInto(t *testing.T, f *fixture, format string, config func(*Config)) func(bundle []byte) (*nodev1.ComputeResult, []byte, error) {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "import.git")
	git(t, t.TempDir(), "init", "-q", "--bare", "--object-format="+format, dst)
	f.bare, f.work = dst, dst
	f.config = func(c *Config) {
		c.MirrorConcurrency = 1
		if config != nil {
			config(c)
		}
	}
	f.serve()
	return func(bundle []byte) (*nodev1.ComputeResult, []byte, error) {
		return f.compute(&nodev1.ComputeHeader{ObjectFormat: format, Op: &nodev1.ComputeHeader_ImportBundle{ImportBundle: &gitv1.ImportBundleRequest{}}},
			string(bundle))
	}
}

func refList(t *testing.T, dir string) string {
	t.Helper()
	return git(t, dir, "for-each-ref", "--format=%(objectname) %(refname)")
}

// GetBundle's bundle, imported into an empty repo, gives the same refs; a second import
// changes nothing.
func TestImportBundleRoundTrip(t *testing.T) {
	f := newFixture(t)
	f.bare = filepath.Join(t.TempDir(), "src.git")
	git(t, f.work, "clone", "-q", "--mirror", f.work, f.bare)
	f.serve()
	data, refs := getBundle(t, f)
	if len(refs) != 3 {
		t.Fatalf("bundle refs = %v", refs)
	}
	want := refList(t, f.bare)

	imp := importInto(t, f, "sha1", nil)
	res, pack, err := imp(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetChanges()) != 3 || len(res.GetRejected()) != 0 || len(pack) == 0 {
		t.Fatalf("import = %v (pack %d bytes)", res, len(pack))
	}
	for _, c := range res.GetChanges() {
		if c.GetOldTarget() != "" {
			t.Fatalf("%s: old target %q in an empty repo", c.GetName(), c.GetOldTarget())
		}
	}
	f.land(res, pack)
	if got := refList(t, f.bare); got != want {
		t.Fatalf("refs after the import:\n%s\nwant:\n%s", got, want)
	}
	if res, pack, err := imp(data); err != nil || len(res.GetChanges()) != 0 || len(pack) != 0 {
		t.Fatalf("a second import = %v (pack %d bytes), %v", res.GetChanges(), len(pack), err)
	}
}

// A bundle with prerequisites, one of another object format, a malformed or truncated one
// and one over mirror_max_input_size are refused; so is any import with mirrors off.
func TestImportBundleRefused(t *testing.T) {
	f := newFixture(t)
	src := f.work
	bundle := func(args ...string) []byte {
		t.Helper()
		out := filepath.Join(t.TempDir(), "b.bundle")
		git(t, src, append([]string{"bundle", "create", "-q", out}, args...)...)
		b, err := os.ReadFile(out) // #nosec G304 -- the test's own temp file
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	full := bundle("main", "feature", "v1")
	thin := bundle(f.ids["first"] + "..main")
	if !bytes.Contains(thin, []byte("\n-"+f.ids["first"])) {
		t.Fatalf("the thin bundle has no prerequisite:\n%s", thin[:min(len(thin), 400)])
	}
	sha256Src := t.TempDir()
	git(t, sha256Src, "init", "-q", "--object-format=sha256", "--initial-branch=main", ".")
	write(t, sha256Src, "a.txt", "a\n")
	git(t, sha256Src, "add", "-A")
	git(t, sha256Src, "commit", "-q", "-m", "sha256")
	src = sha256Src
	other := bundle("--all")

	imp := importInto(t, f, "sha1", nil)
	before := refList(t, f.bare)
	_, end, _ := bytes.Cut(full, []byte("\n\n"))
	header := full[:len(full)-len(end)]
	missing := strings.Replace(string(header), f.ids["feature"], strings.Repeat("1", 40), 1)
	for _, tc := range []struct {
		name   string
		bundle []byte
		want   codes.Code
		msg    string
	}{
		{"prerequisites", thin, codes.FailedPrecondition, "prerequisites"},
		{"sha256 into sha1", other, codes.FailedPrecondition, "sha256"},
		{"not a bundle", []byte("PACK\x00\x00\x00\x02 and some more"), codes.InvalidArgument, "not a v2"},
		{"empty", nil, codes.InvalidArgument, "not a v2"},
		{"no blank line", header[:len(header)-1], codes.InvalidArgument, "blank line"},
		{"truncated pack", full[:len(full)-30], codes.InvalidArgument, "pack"},
		{"no pack", header, codes.InvalidArgument, "pack"},
		{"a ref outside the pack", append([]byte(missing), end...), codes.InvalidArgument, "objects"},
		{"a short object id", []byte("# v2 git bundle\nabc refs/heads/main\n\n"), codes.InvalidArgument, "<oid> <refname>"},
		{"v2 with a capability", []byte("# v2 git bundle\n@object-format=sha1\n\n"), codes.InvalidArgument, "capability"},
		{"unknown capability", []byte("# v3 git bundle\n@shiny=yes\n\n"), codes.InvalidArgument, "capability"},
		{"filtered", []byte("# v3 git bundle\n@filter=blob:none\n\n"), codes.FailedPrecondition, "filtered"},
	} {
		_, _, err := imp(tc.bundle)
		if code(err) != tc.want || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: %v, want %v with %q", tc.name, err, tc.want, tc.msg)
		}
	}
	if got := refList(t, f.bare); got != before {
		t.Fatalf("refs changed: %s", got)
	}

	imp = importInto(t, f, "sha1", func(c *Config) { c.MirrorMaxInputSize = int64(len(full) / 2) })
	if _, _, err := imp(full); code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "mirror_max_input_size") {
		t.Fatalf("over mirror_max_input_size: %v", err)
	}
	imp = importInto(t, f, "sha1", func(c *Config) { c.MirrorMaxInputSize = int64(len(full)) })
	if _, _, err := imp(full); err != nil {
		t.Fatalf("at mirror_max_input_size: %v", err)
	}
	imp = importInto(t, f, "sha1", func(c *Config) { c.MirrorConcurrency = 0 })
	if _, _, err := imp(full); code(err) != codes.Unimplemented {
		t.Fatalf("mirrors off: %v", err)
	}
}

// A sha256 repo takes a v3 bundle with @object-format=sha256; HEAD is listed as rejected.
func TestImportBundleSHA256(t *testing.T) {
	f := newFixture(t)
	src := t.TempDir()
	git(t, src, "init", "-q", "--object-format=sha256", "--initial-branch=main", ".")
	write(t, src, "a.txt", "a\n")
	git(t, src, "add", "-A")
	git(t, src, "commit", "-q", "-m", "one")
	git(t, src, "tag", "-a", "v1", "-m", "v1")
	out := filepath.Join(t.TempDir(), "b.bundle")
	git(t, src, "bundle", "create", "-q", out, "--all")
	data, err := os.ReadFile(out) // #nosec G304 -- the test's own temp file
	if err != nil {
		t.Fatal(err)
	}
	if sig, _, _ := bufio.NewReader(bytes.NewReader(data)).ReadLine(); string(sig) != "# v3 git bundle" {
		t.Fatalf("git wrote %q", sig)
	}

	imp := importInto(t, f, "sha256", nil)
	res, pack, err := imp(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetChanges()) != 2 || len(res.GetRejected()) != 1 || res.GetRejected()[0].GetName() != "HEAD" {
		t.Fatalf("import = %v", res)
	}
	f.land(res, pack)
	if got, want := refList(t, f.bare), refList(t, src); got != want {
		t.Fatalf("refs after the import:\n%s\nwant:\n%s", got, want)
	}
}
