package gitapi

// M5.T1: the public API's answers compared with the git CLI's on a corpus.
//
// The references come from git commands other than the ones the API runs, parsed here, so
// each comparison checks the API's own parsing and presentation: git diff --raw/--numstat and
// blob-to-blob diffs against the API's diff-tree, blame --line-porcelain against its
// --porcelain parser, git log -1 per path against its LastCommitForPaths walk, archives
// unpacked against ls-tree and cat-file, and the W3 operations against the porcelain (git
// merge, rebase, cherry-pick, revert, and edits in a worktree).
//
// The read corpus is built with plumbing, so it can hold what a checkout can't on every
// filesystem: a non-UTF-8 path, a gitlink, exact modes. The operations corpus uses a
// worktree, since the porcelain needs one, and keeps to UTF-8 paths.

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
)

// gitRaw runs git in dir and returns stdout untrimmed; ok is false on a non-zero exit.
func gitRaw(t *testing.T, dir string, stdin []byte, env []string, args ...string) ([]byte, bool) {
	t.Helper()
	if dir == "" {
		t.Fatal("gitRaw: no directory: git would run in the source tree")
	}
	git(t, dir, "--version") // initializes clientGit
	full := append([]string{"-c", "user.name=Ada", "-c", "user.email=ada@example.com", "-c", "core.hooksPath=/dev/null",
		"-c", "core.quotePath=false"}, args...)
	var out, stderr bytes.Buffer
	cmd := gitexec.Cmd{Dir: dir, Args: full, Env: env, Stdout: &out, Stderr: &stderr}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	if err := clientGit.Run(context.Background(), cmd); err != nil {
		return out.Bytes(), false
	}
	return out.Bytes(), true
}

func mustRaw(t *testing.T, dir string, stdin []byte, env []string, args ...string) []byte {
	t.Helper()
	out, ok := gitRaw(t, dir, stdin, env, args...)
	if !ok {
		t.Fatalf("git %v failed", args)
	}
	return out
}

// ent is one tree entry of the plumbing corpus: data is the blob, or a gitlink's commit id.
type ent struct {
	mode string
	data string
}

// plumbCommit writes a commit whose tree is exactly files, with parents.
func plumbCommit(t *testing.T, dir string, files map[string]ent, msg string, parents ...string) string {
	t.Helper()
	idx := filepath.Join(t.TempDir(), "index")
	env := []string{"GIT_INDEX_FILE=" + idx}
	var info bytes.Buffer
	for _, p := range slices.Sorted(maps.Keys(files)) {
		e := files[p]
		id := e.data
		if e.mode != "160000" {
			id = strings.TrimSpace(string(mustRaw(t, dir, []byte(e.data), nil, "hash-object", "-w", "--stdin")))
		}
		fmt.Fprintf(&info, "%s %s\t%s\x00", e.mode, id, p)
	}
	mustRaw(t, dir, info.Bytes(), env, "update-index", "--add", "-z", "--index-info")
	tree := strings.TrimSpace(string(mustRaw(t, dir, nil, env, "write-tree")))
	// The commit object by hand, so each one is a minute newer than the last: walk order, and
	// so what a date-ordered walk finds first, is fixed.
	plumbClock++
	when := fmt.Sprintf("%d +0000", 1700000000+60*plumbClock)
	var obj strings.Builder
	fmt.Fprintf(&obj, "tree %s\n", tree)
	for _, p := range parents {
		fmt.Fprintf(&obj, "parent %s\n", p)
	}
	fmt.Fprintf(&obj, "author Ada <ada@example.com> %s\ncommitter Ada <ada@example.com> %s\n\n%s\n", when, when, msg)
	return strings.TrimSpace(string(mustRaw(t, dir, []byte(obj.String()), nil, "hash-object", "-t", "commit", "-w", "--stdin")))
}

var plumbClock int

func lines(n int, tag string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "%s line %d\n", tag, i)
	}
	return b.String()
}

// readCorpus is a repo whose history has every kind of change the spec lists.
type readCorpus struct {
	f                   *fixture
	c0, c1, side, merge string
	unrelated           string
	nonUTF8             string
	large, text, moved  string
	gitlinkA, gitlinkB  string
	paths               []string // paths LastCommitForPaths is asked about
	expectStatus        map[string]gitv1.FileStatus
}

func newReadCorpus(t *testing.T) *readCorpus {
	work := t.TempDir()
	git(t, work, "init", "-q", "--initial-branch=main", ".")
	dir := filepath.Join(work, ".git")
	rc := &readCorpus{nonUTF8: "odd/caf\xe9.txt", gitlinkA: strings.Repeat("a", 40), gitlinkB: strings.Repeat("b", 40),
		text: "text.txt", moved: "moved.txt"}
	base := map[string]ent{
		"text.txt":       {"100644", lines(60, "base")},
		"mv-me.txt":      {"100644", lines(30, "rename me")},
		"copy-src.txt":   {"100644", lines(30, "copy me")},
		"bin.dat":        {"100644", "a\x00b\x00c"},
		"script.sh":      {"100644", "#!/bin/sh\necho hi\n"},
		"link":           {"120000", "text.txt"},
		"dir/nested.txt": {"100644", "nested\n"},
		"tc":             {"100644", "becomes a link\n"},
		"sub":            {"160000", rc.gitlinkA},
	}
	rc.c0 = plumbCommit(t, dir, base, "base")
	next := maps.Clone(base)
	edited := strings.Split(lines(60, "base"), "\n")
	edited[5], edited[40] = "changed five", "changed forty"
	next["text.txt"] = ent{"100644", strings.Join(append(edited[:20:20], append([]string{"inserted"}, edited[20:]...)...), "\n")}
	delete(next, "mv-me.txt")
	next["moved.txt"] = ent{"100644", strings.Replace(lines(30, "rename me"), "rename me line 3\n", "edited after the move\n", 1)}
	next["copy-dst.txt"] = ent{"100644", lines(30, "copy me")}
	next["bin.dat"] = ent{"100644", "a\x00b\x00d"}
	next["script.sh"] = ent{"100755", "#!/bin/sh\necho hi\n"}
	next["link"] = ent{"120000", "moved.txt"}
	delete(next, "dir/nested.txt")
	next["tc"] = ent{"120000", "text.txt"}
	next["sub"] = ent{"160000", rc.gitlinkB}
	rc.large = "large.txt"
	next["large.txt"] = ent{"100644", lines(60000, "large")} // ~1 MiB: past the patch cap
	next[rc.nonUTF8] = ent{"100644", "caf\xe9\n"}
	rc.c1 = plumbCommit(t, dir, next, "change everything", rc.c0)
	side := maps.Clone(base)
	side["side.txt"] = ent{"100644", "side\n"}
	side["text.txt"] = ent{"100644", lines(60, "base") + "appended on the side\n"}
	rc.side = plumbCommit(t, dir, side, "side", rc.c0)
	merged := maps.Clone(next)
	merged["side.txt"] = ent{"100644", "side\n"}
	rc.merge = plumbCommit(t, dir, merged, "merge side", rc.c1, rc.side)
	rc.unrelated = plumbCommit(t, dir, map[string]ent{"other.txt": {"100644", "other\n"}}, "unrelated root")
	mustRaw(t, dir, nil, nil, "update-ref", "refs/heads/main", rc.merge)
	mustRaw(t, dir, nil, nil, "update-ref", "refs/heads/unrelated", rc.unrelated)
	rc.paths = []string{"text.txt", "moved.txt", "side.txt", "dir", "sub", rc.nonUTF8, "copy-src.txt", "link", "bin.dat"}

	f := &fixture{t: t, work: work, ids: map[string]string{}, scratchDir: filepath.Join(t.TempDir(), "scratch")}
	f.serve()
	rc.f = f
	return rc
}

// gitFile is one file of git diff --raw -z with its --numstat counts.
type gitFile struct {
	status           byte
	oldPath, newPath string
	oldID, newID     string
	oldMode, newMode string
	adds, dels       int
	binary           bool
}

// gitDiffFiles parses git diff --raw -z -M and --numstat -z -M for base..head.
func gitDiffFiles(t *testing.T, dir, base, head string) []gitFile {
	t.Helper()
	raw := mustRaw(t, dir, nil, nil, "diff", "--raw", "-z", "-M", "--full-index", "--no-abbrev", base, head)
	var files []gitFile
	fields := bytes.Split(bytes.TrimSuffix(raw, []byte{0}), []byte{0})
	for i := 0; i < len(fields); {
		meta := strings.Fields(strings.TrimPrefix(string(fields[i]), ":"))
		f := gitFile{oldMode: meta[0], newMode: meta[1], oldID: meta[2], newID: meta[3], status: meta[4][0]}
		f.oldPath = string(fields[i+1])
		i += 2
		if f.status == 'R' || f.status == 'C' {
			f.newPath = string(fields[i])
			i++
		} else {
			f.newPath = f.oldPath
		}
		files = append(files, f)
	}
	num := mustRaw(t, dir, nil, nil, "diff", "--numstat", "-z", "-M", base, head)
	stats := map[string][3]int{} // new path -> adds, dels, binary
	rest := num
	for len(rest) > 0 {
		end := bytes.IndexByte(rest, 0)
		rec := string(rest[:end])
		rest = rest[end+1:]
		parts := strings.SplitN(rec, "\t", 3)
		path := parts[2]
		if path == "" { // a rename: the two paths follow as fields of their own
			end = bytes.IndexByte(rest, 0)
			rest = rest[end+1:]
			end = bytes.IndexByte(rest, 0)
			path = string(rest[:end])
			rest = rest[end+1:]
		}
		a, errA := strconv.Atoi(parts[0])
		d, _ := strconv.Atoi(parts[1])
		bin := 0
		if errA != nil {
			bin = 1
		}
		// A type change lists the path twice: delete and add. Sum them, as the API does.
		s := stats[path]
		stats[path] = [3]int{s[0] + a, s[1] + d, max(s[2], bin)}
	}
	for i := range files {
		s := stats[files[i].newPath]
		files[i].adds, files[i].dels, files[i].binary = s[0], s[1], s[2] == 1
	}
	return files
}

var statusOf = map[byte]gitv1.FileStatus{
	'A': gitv1.FileStatus_FILE_STATUS_ADDED, 'D': gitv1.FileStatus_FILE_STATUS_DELETED, 'M': gitv1.FileStatus_FILE_STATUS_MODIFIED,
	'R': gitv1.FileStatus_FILE_STATUS_RENAMED, 'C': gitv1.FileStatus_FILE_STATUS_COPIED, 'T': gitv1.FileStatus_FILE_STATUS_TYPE_CHANGED,
}

// blobHunks is the hunks of git diff between two blobs (an empty id is the empty blob), the part
// of a patch the API returns.
func blobHunks(t *testing.T, dir, oldID, newID string) []byte {
	t.Helper()
	empty := strings.TrimSpace(string(mustRaw(t, dir, []byte{}, nil, "hash-object", "-w", "--stdin")))
	zero := strings.Repeat("0", 40)
	if oldID == "" || oldID == zero {
		oldID = empty
	}
	if newID == "" || newID == zero {
		newID = empty
	}
	out, _ := gitRaw(t, dir, nil, nil, "diff", "--no-color", "--full-index", oldID, newID)
	if i := bytes.Index(out, []byte("\n@@")); i >= 0 {
		return out[i+1:]
	}
	return nil
}

func TestDifferentialDiff(t *testing.T) {
	rc := newReadCorpus(t)
	f, dir := rc.f, filepath.Join(rc.f.work, ".git")
	want := gitDiffFiles(t, dir, rc.c0, rc.c1)
	st, err := gitv1.NewDiffServiceClient(f.conn).CompareDiff(f.ctx, &gitv1.CompareDiffRequest{Header: hdr(), Base: rc.c0, Head: rc.c1})
	if err != nil {
		t.Fatal(err)
	}
	var got []*gitv1.FileDiff
	for {
		r, err := st.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, r.GetFiles()...)
	}
	// git diff lists a type change as T only with -B; without it, as one T record too.
	if len(got) != len(want) {
		t.Fatalf("API lists %d files, git %d:\napi %v\ngit %+v", len(got), len(want), got, want)
	}
	for i, w := range want {
		g := got[i]
		name := w.newPath
		if g.GetStatus() != statusOf[w.status] {
			t.Errorf("%s: status %v, git %c", name, g.GetStatus(), w.status)
		}
		oldPath, newPath := string(g.GetOldPath()), string(g.GetNewPath())
		switch w.status {
		case 'A':
			if newPath != w.newPath || oldPath != "" {
				t.Errorf("%s: paths %q -> %q", name, oldPath, newPath)
			}
		case 'D':
			if oldPath != w.oldPath || newPath != "" {
				t.Errorf("%s: paths %q -> %q", name, oldPath, newPath)
			}
		default:
			if oldPath != w.oldPath || newPath != w.newPath {
				t.Errorf("%s: paths %q -> %q, git %q -> %q", name, oldPath, newPath, w.oldPath, w.newPath)
			}
		}
		zero := strings.Repeat("0", 40)
		if w.oldID != zero && g.GetOldId() != w.oldID || w.newID != zero && g.GetNewId() != w.newID {
			t.Errorf("%s: ids %s -> %s, git %s -> %s", name, g.GetOldId(), g.GetNewId(), w.oldID, w.newID)
		}
		if w.oldMode != "000000" && g.GetOldMode() != entryMode(w.oldMode) || w.newMode != "000000" && g.GetNewMode() != entryMode(w.newMode) {
			t.Errorf("%s: modes %v -> %v, git %s -> %s", name, g.GetOldMode(), g.GetNewMode(), w.oldMode, w.newMode)
		}
		if g.GetBinary() != w.binary || !w.binary && (int(g.GetAdditions()) != w.adds || int(g.GetDeletions()) != w.dels) {
			t.Errorf("%s: binary %v +%d -%d, git binary %v +%d -%d", name, g.GetBinary(), g.GetAdditions(), g.GetDeletions(), w.binary, w.adds, w.dels)
		}
		// The patch: the blob-to-blob diff's hunks (a type change is its delete and its add).
		var ref []byte
		switch {
		case w.binary:
		case w.oldMode == "160000" || w.newMode == "160000":
			ref = fmt.Appendf(nil, "@@ -1 +1 @@\n-Subproject commit %s\n+Subproject commit %s\n", w.oldID, w.newID)
		case w.status == 'T':
			ref = append(blobHunks(t, dir, w.oldID, ""), blobHunks(t, dir, "", w.newID)...)
		default:
			ref = blobHunks(t, dir, w.oldID, w.newID)
		}
		switch {
		case g.GetPatchTruncated():
			if name != rc.large {
				t.Errorf("%s: patch truncated", name)
			}
		case !bytes.Equal(g.GetPatch(), ref):
			t.Errorf("%s: patch differs from git's\napi:\n%s\ngit:\n%s", name, g.GetPatch(), ref)
		}
	}
	if !slices.ContainsFunc(got, func(g *gitv1.FileDiff) bool { return g.GetPatchTruncated() }) {
		t.Error("the large file's patch wasn't truncated")
	}

	// DiffStats and FileList agree with numstat too.
	ds, err := gitv1.NewDiffServiceClient(f.conn).DiffStats(f.ctx, &gitv1.DiffStatsRequest{Header: hdr(), Base: rc.c0, Head: rc.c1})
	if err != nil {
		t.Fatal(err)
	}
	if len(ds.GetFiles()) != len(want) {
		t.Fatalf("DiffStats lists %d files, git %d", len(ds.GetFiles()), len(want))
	}
	for i, w := range want {
		s := ds.GetFiles()[i]
		if s.GetStatus() != statusOf[w.status] || s.GetBinary() != w.binary || !w.binary && (int(s.GetAdditions()) != w.adds || int(s.GetDeletions()) != w.dels) {
			t.Errorf("DiffStats %s = %v, git %+v", w.newPath, s, w)
		}
	}
}

// gitBlameLine is one line of git blame --line-porcelain.
type gitBlameLine struct {
	commit, file, text string
	orig               int
}

func gitBlame(t *testing.T, dir, rev, path string) []gitBlameLine {
	t.Helper()
	out := mustRaw(t, dir, nil, nil, "blame", "--line-porcelain", rev, "--", path)
	var res []gitBlameLine
	var cur gitBlameLine
	for _, l := range strings.SplitAfter(string(out), "\n") {
		switch {
		case l == "":
		case strings.HasPrefix(l, "\t"):
			cur.text = strings.TrimSuffix(l[1:], "\n")
			res = append(res, cur)
			cur = gitBlameLine{}
		case cur.commit == "":
			f := strings.Fields(l)
			cur.commit = f[0]
			cur.orig, _ = strconv.Atoi(f[1])
		case strings.HasPrefix(l, "filename "):
			cur.file = strings.TrimSuffix(strings.TrimPrefix(l, "filename "), "\n")
		}
	}
	return res
}

func TestDifferentialBlame(t *testing.T) {
	rc := newReadCorpus(t)
	f, dir := rc.f, filepath.Join(rc.f.work, ".git")
	for _, path := range []string{rc.text, rc.moved, rc.nonUTF8} {
		want := gitBlame(t, dir, rc.merge, path)
		st, err := gitv1.NewBlameServiceClient(f.conn).Blame(f.ctx, &gitv1.BlameRequest{Header: hdr(), Revision: rc.merge, Path: []byte(path)})
		if err != nil {
			t.Fatal(err)
		}
		var got []gitBlameLine
		for {
			r, err := st.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, rg := range r.GetRanges() {
				for i, l := range rg.GetLines() {
					got = append(got, gitBlameLine{commit: rg.GetCommitId(), file: string(rg.GetOrigPath()),
						orig: int(rg.GetOrigFirstLine()) + i, text: strings.TrimSuffix(string(l), "\n")})
				}
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("blame %q differs from git's:\napi %v\ngit %v", path, got, want)
		}
	}
}

func TestDifferentialCommits(t *testing.T) {
	rc := newReadCorpus(t)
	f, dir := rc.f, filepath.Join(rc.f.work, ".git")
	commits := gitv1.NewCommitServiceClient(f.conn)
	for _, revs := range [][]string{{rc.c1, rc.side}, {rc.merge, rc.side}, {rc.c1, rc.unrelated}, {rc.merge, rc.c0}} {
		out, _ := gitRaw(t, dir, nil, nil, append([]string{"merge-base"}, revs...)...)
		mb, err := commits.MergeBase(f.ctx, &gitv1.MergeBaseRequest{Header: hdr(), Revisions: revs})
		if err != nil {
			t.Fatal(err)
		}
		if mb.GetId() != strings.TrimSpace(string(out)) {
			t.Errorf("MergeBase %v = %q, git %q", revs, mb.GetId(), strings.TrimSpace(string(out)))
		}
	}
	var paths [][]byte
	for _, p := range rc.paths {
		paths = append(paths, []byte(p))
	}
	lc, err := commits.LastCommitForPaths(f.ctx, &gitv1.LastCommitForPathsRequest{Header: hdr(), Revision: rc.merge, Paths: paths})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, pc := range lc.GetCommits() {
		got[string(pc.GetPath())] = pc.GetCommit().GetId()
	}
	for _, p := range rc.paths {
		want := strings.TrimSpace(string(mustRaw(t, dir, nil, nil, "--literal-pathspecs", "log", "-1", "--format=%H", rc.merge, "--", p)))
		if got[p] != want {
			name := map[string]string{rc.c0: "c0", rc.c1: "c1", rc.side: "side", rc.merge: "merge"}
			t.Errorf("LastCommitForPaths %q = %s (%s), git log -1 %s (%s)", p, got[p], name[got[p]], want, name[want])
		}
	}
}

// archived is one archive entry: its mode bits that matter and its content (a link target).
type archived struct {
	kind byte // f file, x executable, l symlink
	data string
}

func TestDifferentialArchive(t *testing.T) {
	rc := newReadCorpus(t)
	f, dir := rc.f, filepath.Join(rc.f.work, ".git")
	// The reference: every blob and link in the tree, from ls-tree and cat-file.
	want := map[string]archived{}
	out := mustRaw(t, dir, nil, nil, "ls-tree", "-r", "-z", "--full-tree", rc.c1)
	for _, rec := range bytes.Split(bytes.TrimSuffix(out, []byte{0}), []byte{0}) {
		meta, path, _ := strings.Cut(string(rec), "\t")
		m := strings.Fields(meta)
		if m[1] != "blob" {
			continue // the gitlink: git archive writes an empty directory
		}
		data := string(mustRaw(t, dir, nil, nil, "cat-file", "blob", m[2]))
		kind := map[string]byte{"100644": 'f', "100755": 'x', "120000": 'l'}[m[0]]
		want["p/"+path] = archived{kind, data}
	}
	for _, format := range []gitv1.ArchiveFormat{gitv1.ArchiveFormat_ARCHIVE_FORMAT_TAR, gitv1.ArchiveFormat_ARCHIVE_FORMAT_ZIP} {
		st, err := gitv1.NewArchiveServiceClient(f.conn).GetArchive(f.ctx, &gitv1.GetArchiveRequest{Header: hdr(), Revision: rc.c1, Format: format, Prefix: "p/"})
		if err != nil {
			t.Fatal(err)
		}
		var data []byte
		for {
			r, err := st.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, r.GetData()...)
		}
		got := map[string]archived{}
		if format == gitv1.ArchiveFormat_ARCHIVE_FORMAT_TAR {
			tr := tar.NewReader(bytes.NewReader(data))
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				switch h.Typeflag {
				case tar.TypeReg:
					b, _ := io.ReadAll(tr)
					kind := byte('f')
					if h.Mode&0o111 != 0 {
						kind = 'x'
					}
					got[h.Name] = archived{kind, string(b)}
				case tar.TypeSymlink:
					got[h.Name] = archived{'l', h.Linkname}
				}
			}
		} else {
			zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
			if err != nil {
				t.Fatal(err)
			}
			for _, zf := range zr.File {
				if zf.FileInfo().IsDir() {
					continue
				}
				rd, err := zf.Open()
				if err != nil {
					t.Fatal(err)
				}
				b, _ := io.ReadAll(rd)
				_ = rd.Close()
				kind := byte('f')
				switch {
				case zf.Mode()&os.ModeSymlink != 0:
					kind = 'l'
				case zf.Mode()&0o111 != 0:
					kind = 'x'
				}
				got[zf.Name] = archived{kind, string(b)}
			}
		}
		if !maps.Equal(got, want) {
			for p := range maps.Keys(want) {
				if got[p] != want[p] {
					t.Errorf("%v: %q = %c %d bytes, tree has %c %d bytes", format, p, got[p].kind, len(got[p].data), want[p].kind, len(want[p].data))
				}
			}
			for p := range maps.Keys(got) {
				if _, ok := want[p]; !ok {
					t.Errorf("%v: %q isn't in the tree", format, p)
				}
			}
		}
	}
}

// opsCorpus is a worktree repo with branches for each operation, and a clone where the
// porcelain does the same operation for reference.
type opsCorpus struct {
	f    *fixture
	ref  string // the reference clone's worktree
	base string
}

func newOpsCorpus(t *testing.T) *opsCorpus {
	work := t.TempDir()
	git(t, work, "init", "-q", "--initial-branch=main", ".")
	write(t, work, "a.txt", lines(40, "a"))
	write(t, work, "b.txt", lines(10, "b"))
	write(t, work, "gone.txt", "deleted on one side\n")
	write(t, work, "ren.txt", lines(20, "renamed on one side"))
	write(t, work, "bin.dat", "\x00one")
	write(t, work, "dir/keep.txt", "keep\n")
	if err := os.Symlink("a.txt", filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "base")
	oc := &opsCorpus{base: git(t, work, "rev-parse", "HEAD")}
	branch := func(name string, edit func()) {
		git(t, work, "checkout", "-q", "-b", name, oc.base)
		edit()
		git(t, work, "add", "-A")
		git(t, work, "commit", "-q", "-m", name)
	}
	edit := func(path string, from, to string) func() {
		return func() {
			b, err := os.ReadFile(filepath.Join(work, path))
			if err != nil {
				t.Fatal(err)
			}
			write(t, work, path, strings.Replace(string(b), from, to, 1))
		}
	}
	// Clean merges: edits far apart, and file-level changes on each side.
	branch("ours", func() {
		edit("a.txt", "a line 2\n", "ours two\n")()
		write(t, work, "ours-only.txt", "ours\n")
		if err := os.Chmod(filepath.Join(work, "b.txt"), 0o755); err != nil {
			t.Fatal(err)
		}
	})
	branch("theirs", func() {
		edit("a.txt", "a line 35\n", "theirs thirty-five\n")()
		git(t, work, "mv", "ren.txt", "renamed.txt")
		write(t, work, "dir/new.txt", "new\n")
	})
	git(t, work, "checkout", "-q", "theirs")
	edit("b.txt", "b line 1\n", "second theirs commit\n")()
	git(t, work, "commit", "-q", "-am", "theirs again")
	// Conflicts of every type against "ours".
	branch("conflicts", func() {
		edit("a.txt", "a line 2\n", "conflicting two\n")()     // content
		write(t, work, "ours-only.txt", "added differently\n") // add/add
		write(t, work, "bin.dat", "\x00two")                   // binary
	})
	// target: ours plus the other side of each conflict, for the conflict checks only.
	git(t, work, "checkout", "-q", "-b", "target", "ours")
	write(t, work, "gone.txt", "modified on ours\n")
	git(t, work, "mv", "ren.txt", "ours-name.txt")
	write(t, work, "fd", "a file on ours\n")
	write(t, work, "bin.dat", "\x00ours")
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "target")
	git(t, work, "checkout", "-q", "conflicts")
	git(t, work, "rm", "-q", "gone.txt")                          // modify/delete
	git(t, work, "mv", "ren.txt", "conflicts-name.txt")           // rename/rename
	write(t, work, "fd/inside.txt", "a directory on conflicts\n") // file/directory
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "conflicts again")
	git(t, work, "checkout", "-q", "main")

	ref := filepath.Join(t.TempDir(), "ref")
	git(t, work, "clone", "-q", "--no-local", work, ref)
	for _, b := range []string{"ours", "theirs", "conflicts", "target"} {
		git(t, ref, "branch", "-q", b, "origin/"+b)
	}
	f := &fixture{t: t, work: work, ids: map[string]string{}, scratchDir: filepath.Join(t.TempDir(), "scratch")}
	f.serve()
	oc.f, oc.ref = f, ref
	return oc
}

// tree is the tree of commit id in the served repo, after its pack landed.
func (oc *opsCorpus) tree(id string) string {
	return git(oc.f.t, oc.f.work, "rev-parse", id+"^{tree}")
}

func (oc *opsCorpus) refTree(rev string) string {
	return git(oc.f.t, oc.ref, "rev-parse", rev+"^{tree}")
}

// fresh points a new branch at rev in the served repo and returns rev's id.
func (oc *opsCorpus) fresh(name, rev string) string {
	id := git(oc.f.t, oc.f.work, "rev-parse", rev)
	git(oc.f.t, oc.f.work, "branch", "-f", name, id)
	return id
}

func TestDifferentialOperations(t *testing.T) {
	oc := newOpsCorpus(t)
	f := oc.f
	run := func(h *nodev1.ComputeHeader, contents ...string) *nodev1.ComputeResult {
		t.Helper()
		res, pack, err := f.compute(h, contents...)
		if err != nil {
			t.Fatalf("%v: %v", h.GetOp(), err)
		}
		f.land(res, pack)
		return res
	}
	merge := func(target string, method gitv1.MergeMethod, source string) *nodev1.ComputeResult {
		t.Helper()
		exp := oc.fresh(target, "ours")
		return run(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_MergeBranch{MergeBranch: &gitv1.MergeBranchRequest{
			TargetBranch: target, ExpectedTarget: exp, Source: source, Method: method, Committer: bob}}})
	}

	// Merge and squash: the tree git merge makes.
	git(t, oc.ref, "checkout", "-q", "-b", "m1", "ours")
	git(t, oc.ref, "merge", "-q", "--no-ff", "--no-edit", "theirs")
	if got, want := oc.tree(merge("t-merge", gitv1.MergeMethod_MERGE_METHOD_MERGE, "theirs").GetCommitId()), oc.refTree("m1"); got != want {
		t.Errorf("merge tree %s, git merge %s", got, want)
	}
	if got, want := oc.tree(merge("t-squash", gitv1.MergeMethod_MERGE_METHOD_SQUASH, "theirs").GetCommitId()), oc.refTree("m1"); got != want {
		t.Errorf("squash tree %s, git merge %s", got, want)
	}

	// Rebase: each replayed commit's tree and subject, as git rebase leaves them.
	git(t, oc.ref, "checkout", "-q", "-b", "r1", "theirs")
	git(t, oc.ref, "rebase", "-q", "ours")
	res := merge("t-rebase", gitv1.MergeMethod_MERGE_METHOD_REBASE, "theirs")
	oursID := git(t, f.work, "rev-parse", "ours")
	got := git(t, f.work, "log", "--format=%T %s", oursID+".."+res.GetCommitId())
	want := git(t, oc.ref, "log", "--format=%T %s", "ours..r1")
	if got != want {
		t.Errorf("rebase:\n%s\ngit rebase:\n%s", got, want)
	}

	// Cherry-pick and revert, onto a new branch each.
	theirs := git(t, f.work, "rev-parse", "theirs")
	git(t, oc.ref, "checkout", "-q", "-b", "cp", "ours")
	git(t, oc.ref, "cherry-pick", theirs)
	res = run(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CherryPick{CherryPick: &gitv1.CherryPickRequest{
		Branch: "t-cp", StartPoint: "ours", Commit: theirs, Committer: bob}}})
	if got, want := oc.tree(res.GetCommitId()), oc.refTree("cp"); got != want {
		t.Errorf("cherry-pick tree %s, git %s", got, want)
	}
	git(t, oc.ref, "checkout", "-q", "-b", "rv", "theirs")
	git(t, oc.ref, "revert", "--no-edit", theirs+"~1")
	res = run(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_Revert{Revert: &gitv1.RevertRequest{
		Branch: "t-rv", StartPoint: "theirs", Commit: git(t, f.work, "rev-parse", "theirs~1"), Committer: bob}}})
	if got, want := oc.tree(res.GetCommitId()), oc.refTree("rv"); got != want {
		t.Errorf("revert tree %s, git %s", got, want)
	}

	// CommitFiles: the tree the same edits make in a worktree.
	git(t, oc.ref, "checkout", "-q", "-b", "cf", "ours")
	write(t, oc.ref, "new/created.txt", "created\n")
	write(t, oc.ref, "a.txt", "replaced\n")
	git(t, oc.ref, "rm", "-q", "gone.txt")
	if err := os.MkdirAll(filepath.Join(oc.ref, "moved"), 0o750); err != nil {
		t.Fatal(err)
	}
	git(t, oc.ref, "mv", "ren.txt", "moved/ren.txt")
	for path, mode := range map[string]os.FileMode{"dir/keep.txt": 0o755, "b.txt": 0o644} {
		if err := os.Chmod(filepath.Join(oc.ref, path), mode); err != nil {
			t.Fatal(err)
		}
	}
	git(t, oc.ref, "add", "-A")
	exp := oc.fresh("t-cf", "ours")
	res = run(&nodev1.ComputeHeader{Op: &nodev1.ComputeHeader_CommitFiles{CommitFiles: &gitv1.CommitFilesHeader{
		Branch: "t-cf", ExpectedTarget: exp, Author: ada, Committer: bob, Message: []byte("edit"), Actions: []*gitv1.FileAction{
			{Kind: gitv1.FileAction_KIND_CREATE, Path: []byte("new/created.txt")},
			{Kind: gitv1.FileAction_KIND_UPDATE, Path: []byte("a.txt")},
			{Kind: gitv1.FileAction_KIND_DELETE, Path: []byte("gone.txt")},
			{Kind: gitv1.FileAction_KIND_MOVE, PreviousPath: []byte("ren.txt"), Path: []byte("moved/ren.txt")},
			{Kind: gitv1.FileAction_KIND_CHMOD, Path: []byte("dir/keep.txt"), Executable: true},
			{Kind: gitv1.FileAction_KIND_CHMOD, Path: []byte("b.txt"), Executable: false},
		}}}}, "created\n", "replaced\n")
	if got, want := oc.tree(res.GetCommitId()), git(t, oc.ref, "write-tree"); got != want {
		t.Errorf("CommitFiles tree %s, worktree %s\napi:\n%s\nworktree:\n%s", got, want, git(t, f.work, "ls-tree", "-r", got), git(t, oc.ref, "ls-tree", "-r", want))
	}

	// Conflicts: every path git merge leaves unmerged, with the same stages.
	git(t, oc.ref, "reset", "-q", "--hard")
	git(t, oc.ref, "checkout", "-q", "-B", "cx", "target")
	if _, ok := gitRaw(t, oc.ref, nil, nil, "merge", "--no-edit", "conflicts"); ok {
		t.Fatal("git merged the conflicts cleanly")
	}
	type side struct {
		id   string
		mode int32
	}
	wantStages := map[string][3]side{}
	// git names the file side of a file/directory conflict <path>~<branch>: HEAD for the
	// porcelain, the target's commit id for the API's merge-tree.
	sideName := func(path string) string {
		if base, _, ok := strings.Cut(path, "~"); ok {
			return base + "~"
		}
		return path
	}
	for _, rec := range bytes.Split(bytes.TrimSuffix(mustRaw(t, oc.ref, nil, nil, "ls-files", "-u", "-z"), []byte{0}), []byte{0}) {
		meta, path, _ := strings.Cut(string(rec), "\t")
		path = sideName(path)
		m := strings.Fields(meta)
		mode, _ := strconv.ParseInt(m[0], 8, 32)
		stage, _ := strconv.Atoi(m[2])
		s := wantStages[path]
		s[stage-1] = side{m[1], int32(mode)}
		wantStages[path] = s
	}
	lc, err := gitv1.NewConflictServiceClient(f.conn).ListConflicts(f.ctx, &gitv1.ListConflictsRequest{Header: hdr(), Target: "target", Source: "conflicts"})
	if err != nil {
		t.Fatal(err)
	}
	gotStages := map[string][3]side{}
	types := map[string]gitv1.Conflict_Type{}
	for _, c := range lc.GetConflicts() {
		gotStages[sideName(string(c.GetPath()))] = [3]side{{c.GetBase().GetId(), c.GetBase().GetMode()}, {c.GetOurs().GetId(), c.GetOurs().GetMode()},
			{c.GetTheirs().GetId(), c.GetTheirs().GetMode()}}
		types[string(c.GetPath())] = c.GetType()
	}
	if !maps.Equal(gotStages, wantStages) {
		t.Errorf("ListConflicts stages differ from git merge's:\napi %v\ngit %v", gotStages, wantStages)
	}
	for path, want := range map[string]gitv1.Conflict_Type{
		"a.txt": gitv1.Conflict_TYPE_CONTENT, "ours-only.txt": gitv1.Conflict_TYPE_ADD_ADD, "bin.dat": gitv1.Conflict_TYPE_BINARY,
		"gone.txt": gitv1.Conflict_TYPE_MODIFY_DELETE,
	} {
		if types[path] != want {
			t.Errorf("%s: type %v, want %v", path, types[path], want)
		}
	}
	if !slices.ContainsFunc(lc.GetConflicts(), func(c *gitv1.Conflict) bool { return c.GetType() == gitv1.Conflict_TYPE_RENAME }) ||
		!slices.ContainsFunc(lc.GetConflicts(), func(c *gitv1.Conflict) bool { return c.GetType() == gitv1.Conflict_TYPE_FILE_DIRECTORY }) {
		t.Errorf("no rename or file/directory conflict: %v", types)
	}
	cm, err := gitv1.NewConflictServiceClient(f.conn).CheckMergeable(f.ctx, &gitv1.CheckMergeableRequest{Header: hdr(), Target: "target", Source: "conflicts"})
	if err != nil || cm.GetMergeable() || int(cm.GetConflictedPaths()) != len(wantStages) {
		t.Errorf("CheckMergeable = %v, %v; git leaves %d paths unmerged", cm, err, len(wantStages))
	}
}
