package gitapi

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// maxActions caps CommitFiles' actions and ResolveConflicts' resolutions.
const maxActions = 1000

// entry is a path's entry in a tree: mode "040000" for a directory.
type entry struct{ mode, id string }

func (e entry) isDir() bool  { return e.mode == "040000" }
func (e entry) isFile() bool { return e.mode == "100644" || e.mode == "100755" || e.mode == "120000" }

// checkPath refuses paths git would refuse or read as something else.
func checkPath(p []byte) error {
	if len(p) == 0 || len(p) > 4096 || p[0] == '/' || p[len(p)-1] == '/' || bytes.IndexByte(p, 0) >= 0 {
		return invalid("bad path %q", p)
	}
	for part := range bytes.SplitSeq(p, []byte("/")) {
		if len(part) == 0 || string(part) == "." || string(part) == ".." || strings.EqualFold(string(part), ".git") {
			return invalid("bad path %q", p)
		}
	}
	return nil
}

// parents are p's directories, outermost first: "a/b/c" gives "a", "a/b".
func parents(p string) []string {
	var out []string
	for i := 0; i < len(p); i++ {
		if p[i] == '/' {
			out = append(out, p[:i])
		}
	}
	return out
}

// tree is a set of a tree's paths, read with ls-tree and changed as actions apply, so each
// action is checked against the ones before it.
type tree map[string]entry

// lsTree reads the entries of paths (and their parents) in commit; absent paths are absent.
func (w *work) lsTree(ctx context.Context, commit string, paths []string) (tree, error) {
	t := tree{}
	if commit == "" || len(paths) == 0 {
		return t, nil
	}
	seen := map[string]bool{}
	var args []string
	for _, p := range paths {
		for _, q := range append(parents(p), p) {
			if !seen[q] {
				seen[q] = true
				args = append(args, q)
			}
		}
	}
	out, err := w.git(ctx, nil, false, append([]string{"--literal-pathspecs", "ls-tree", "-z", "--full-tree", commit, "--"}, args...)...)
	if err != nil {
		return nil, err
	}
	for rec := range bytes.SplitSeq(out, []byte{0}) {
		meta, path, ok := bytes.Cut(rec, []byte("\t"))
		f := strings.Fields(string(meta))
		if ok && len(f) == 3 {
			t[string(path)] = entry{mode: f[0], id: f[2]}
		}
	}
	return t, nil
}

// put checks that p can hold a file: no parent is a file, and p isn't a directory.
func (t tree) put(p string, e entry) error {
	for _, q := range parents(p) {
		if x, ok := t[q]; ok && !x.isDir() {
			return precondition("%s is a file, so %s can't be created", q, p)
		}
	}
	if x, ok := t[p]; ok && x.isDir() {
		return precondition("%s is a directory", p)
	}
	t[p] = e
	return nil
}

// index applies entries to the work's index: an empty mode removes the path.
func (w *work) index(ctx context.Context, base string, changes []string, set map[string]entry) (string, error) {
	if base == "" {
		if _, err := w.git(ctx, nil, true, "read-tree", "--empty"); err != nil {
			return "", err
		}
	} else if _, err := w.git(ctx, nil, true, "read-tree", base); err != nil {
		return "", err
	}
	var in bytes.Buffer
	for _, p := range changes {
		e := set[p]
		if e.mode == "" {
			fmt.Fprintf(&in, "0 %s\t%s\x00", w.r.zero(), p)
		} else {
			fmt.Fprintf(&in, "%s %s\t%s\x00", e.mode, e.id, p)
		}
	}
	if in.Len() > 0 {
		if _, err := w.git(ctx, &in, true, "update-index", "-z", "--index-info"); err != nil {
			return "", precondition("the tree can't be built: %v", err)
		}
	}
	return w.oid(ctx, nil, true, "write-tree")
}

func fileMode(exec bool) string {
	if exec {
		return "100755"
	}
	return "100644"
}

// commitFiles applies file actions to the branch's tip and commits the result.
func (o *op) commitFiles(ctx context.Context, gen transport.Generation, h *gitv1.CommitFilesHeader) (*nodev1.ComputeResult, error) {
	acts := h.GetActions()
	if len(acts) == 0 || len(acts) > maxActions {
		return nil, invalid("give 1 to %d actions", maxActions)
	}
	var paths []string
	for _, a := range acts {
		if err := checkPath(a.GetPath()); err != nil {
			return nil, err
		}
		paths = append(paths, string(a.GetPath()))
		if a.GetKind() == gitv1.FileAction_KIND_MOVE {
			if err := checkPath(a.GetPreviousPath()); err != nil {
				return nil, err
			}
			paths = append(paths, string(a.GetPreviousPath()))
		}
	}
	author, committer, err := o.idents(h.GetAuthor(), h.GetCommitter())
	if err != nil {
		return nil, err
	}
	ref, tip, _, err := o.base(ctx, gen, h.GetBranch(), h.GetExpectedTarget(), h.GetStartPoint(), true)
	if err != nil {
		return nil, err
	}
	t, err := o.w.lsTree(ctx, tip, paths)
	if err != nil {
		return nil, err
	}
	var order []string
	touch := func(p string) {
		order = append(order, p)
	}
	for _, a := range acts {
		p := string(a.GetPath())
		cur, exists := t[p]
		switch a.GetKind() {
		case gitv1.FileAction_KIND_CREATE, gitv1.FileAction_KIND_UPDATE:
			if a.GetKind() == gitv1.FileAction_KIND_CREATE && exists {
				return nil, precondition("%s already exists", p)
			}
			if a.GetKind() == gitv1.FileAction_KIND_UPDATE && (!exists || !cur.isFile()) {
				return nil, precondition("%s is not a file", p)
			}
			id, err := o.w.oid(ctx, o.contents.next(), false, "hash-object", "-w", "--stdin")
			if err != nil {
				return nil, err
			}
			if err := t.put(p, entry{mode: fileMode(a.GetExecutable()), id: id}); err != nil {
				return nil, err
			}
		case gitv1.FileAction_KIND_DELETE:
			if !exists || cur.isDir() {
				return nil, precondition("%s is not a file", p)
			}
			delete(t, p)
		case gitv1.FileAction_KIND_MOVE:
			prev := string(a.GetPreviousPath())
			from, ok := t[prev]
			if !ok || from.isDir() {
				return nil, precondition("%s is not a file", prev)
			}
			if exists {
				return nil, precondition("%s already exists", p)
			}
			delete(t, prev)
			touch(prev)
			if err := t.put(p, from); err != nil {
				return nil, err
			}
		case gitv1.FileAction_KIND_CHMOD:
			if !exists || (cur.mode != "100644" && cur.mode != "100755") {
				return nil, precondition("%s is not a regular file", p)
			}
			t[p] = entry{mode: fileMode(a.GetExecutable()), id: cur.id}
		default:
			return nil, invalid("action on %s has no kind", p)
		}
		touch(p)
	}
	treeID, err := o.w.index(ctx, tip, order, t)
	if err != nil {
		return nil, err
	}
	var parentIDs []string
	if tip != "" {
		parentIDs = []string{tip}
	}
	id, err := o.w.commit(ctx, treeID, parentIDs, author, committer, h.GetMessage())
	if err != nil {
		return nil, err
	}
	return &nodev1.ComputeResult{CommitId: id, Changes: change(ref, h.GetExpectedTarget(), id)}, nil
}

// resolveConflicts merges source into the branch with the caller's contents for every
// conflicted path, and commits the merge.
func (o *op) resolveConflicts(ctx context.Context, gen transport.Generation, h *gitv1.ResolveConflictsHeader) (*nodev1.ComputeResult, error) {
	if h.GetExpectedTarget() == "" {
		return nil, invalid("expected_target is required")
	}
	res := h.GetResolutions()
	if len(res) == 0 || len(res) > maxActions {
		return nil, invalid("give 1 to %d resolutions", maxActions)
	}
	author, committer, err := o.idents(h.GetAuthor(), h.GetCommitter())
	if err != nil {
		return nil, err
	}
	ref, tip, ids, err := o.base(ctx, gen, h.GetTargetBranch(), h.GetExpectedTarget(), "", false, h.GetSource())
	if err != nil {
		return nil, err
	}
	m, err := o.w.mergeTree(ctx, "", tip, ids[0])
	if err != nil {
		return nil, err
	}
	if len(m.conflicts) == 0 {
		return nil, precondition("%s merges into %s without conflicts; use MergeBranch", h.GetSource(), ref)
	}
	open := map[string]bool{}
	for _, c := range m.conflicts {
		open[string(c.GetPath())] = true
	}
	set := map[string]entry{}
	var order []string
	for _, r := range res {
		p := string(r.GetPath())
		if !open[p] {
			return nil, invalid("%s is not a conflicted path, or is resolved twice", p)
		}
		delete(open, p)
		order = append(order, p)
		if r.GetDelete() {
			set[p] = entry{}
			continue
		}
		id, err := o.w.oid(ctx, o.contents.next(), false, "hash-object", "-w", "--stdin")
		if err != nil {
			return nil, err
		}
		set[p] = entry{mode: fileMode(r.GetExecutable()), id: id}
	}
	if len(open) > 0 {
		var left []string
		for p := range open {
			left = append(left, p)
		}
		return nil, precondition("conflicted paths left unresolved: %s", strings.Join(left, ", "))
	}
	treeID, err := o.w.index(ctx, m.tree, order, set)
	if err != nil {
		return nil, err
	}
	msg := h.GetMessage()
	if len(msg) == 0 {
		msg = fmt.Appendf(nil, "Merge %s into %s\n", h.GetSource(), strings.TrimPrefix(ref, "refs/heads/"))
	}
	id, err := o.w.commit(ctx, treeID, []string{tip, ids[0]}, author, committer, msg)
	if err != nil {
		return nil, err
	}
	return &nodev1.ComputeResult{CommitId: id, Changes: change(ref, tip, id)}, nil
}
