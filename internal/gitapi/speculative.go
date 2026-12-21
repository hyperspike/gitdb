package gitapi

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	gitv1 "github.com/hyperspike/gitdb/api/gen/gitdb/git/v1"
	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
	"github.com/hyperspike/gitdb/internal/transport"
)

// SpeculativeMerge (M5.W3, Hagane spike 4) builds a merge-queue batch: a stack of
// candidates on the target's tip, each the previous one with the next pull request merged
// in. It is an ordinary compute, so its candidates reach the repo only through the push path
// (Prepare on the write quorum, RunHooks, the CAS), published at refs in the forge's reserved
// namespaces, which the router admits for the forge alone. The target branch is never
// written: landing is the forge's UpdateRefs of target from base to a candidate, a
// fast-forward, so the force-push check and every ref rule still apply to it.
//
// An entry that conflicts, or can't be merged the way it asks, is skipped and the stack goes
// on without it: the forge kicks that pull request out of the queue and the rest of the batch
// still gets its CI run, as GitHub's and GitLab's merge queues do.

// maxBatch caps a batch's entries.
const maxBatch = 100

var pullMergeRef = regexp.MustCompile(`^refs/pull/[1-9][0-9]*/merge$`)

// candidateRef checks that a candidate is published where only the forge writes.
func candidateRef(name string) error {
	switch {
	case !validRefName(name):
		return invalid("bad candidate ref %q", name)
	case strings.HasPrefix(name, "refs/merge-queue/") && len(name) > len("refs/merge-queue/"):
		return nil
	case pullMergeRef.MatchString(name):
		return nil
	}
	return invalid("candidate ref %q is not under refs/merge-queue/ or refs/pull/<n>/merge", name)
}

func (o *op) speculativeMerge(ctx context.Context, gen transport.Generation, req *gitv1.SpeculativeMergeRequest) (*nodev1.ComputeResult, error) {
	entries := req.GetEntries()
	if len(entries) == 0 || len(entries) > maxBatch {
		return nil, invalid("give 1 to %d entries", maxBatch)
	}
	if req.GetExpectedTarget() == "" {
		return nil, invalid("expected_target is required")
	}
	ref, err := branchRef(req.GetTargetBranch())
	if err != nil {
		return nil, err
	}
	if err := checkOID(o.r, req.GetExpectedTarget(), "expected_target"); err != nil {
		return nil, err
	}
	names := []string{ref}
	sources := make([]string, len(entries))
	seen := map[string]bool{}
	for i, e := range entries {
		if e.GetSource() == "" {
			return nil, invalid("entry %d has no source", i)
		}
		sources[i] = e.GetSource()
		if c := e.GetRef(); c != "" {
			if err := candidateRef(c); err != nil {
				return nil, err
			}
			if seen[c] {
				return nil, invalid("candidate ref %s is named twice", c)
			}
			seen[c] = true
			names = append(names, c)
		}
	}
	committer, err := ident(req.GetCommitter(), o.now)
	if err != nil {
		return nil, fmt.Errorf("committer: %w", err)
	}
	tips, ids, err := o.pin(ctx, gen, names, sources)
	if err != nil {
		return nil, err
	}
	tip := req.GetExpectedTarget()
	if err := expect(tips, ref, tip); err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.GetRef() == "" {
			continue
		}
		if err := checkOID(o.r, e.GetRefOldTarget(), "ref_old_target"); err != nil {
			return nil, err
		}
		if err := expect(tips, e.GetRef(), e.GetRefOldTarget()); err != nil {
			return nil, err
		}
	}
	if err := o.isCommit(ctx, tip); err != nil {
		return nil, err
	}
	branch := strings.TrimPrefix(ref, "refs/heads/")
	cur, budget := tip, maxRebase
	curTree, err := o.w.treeOf(ctx, cur)
	if err != nil {
		return nil, err
	}
	var changes []*gitv1.RefChange
	results := make([]*gitv1.SpeculativeResult, len(entries))
	for i, e := range entries {
		res := &gitv1.SpeculativeResult{SourceId: ids[i]}
		results[i] = res
		next, tree, n, err := o.stackOne(ctx, cur, ids[i], e, branch, committer, budget, res)
		if err != nil {
			return nil, err
		}
		budget -= n
		if !res.GetSkipped() && next != cur {
			if tree == "" {
				if tree, err = o.w.treeOf(ctx, next); err != nil {
					return nil, err
				}
			}
			cur, curTree = next, tree
		}
		res.CommitId, res.TreeId = cur, curTree
		if e.GetRef() != "" && !res.GetSkipped() {
			changes = append(changes, &gitv1.RefChange{Name: e.GetRef(), OldTarget: e.GetRefOldTarget(), NewTarget: cur})
		}
	}
	return &nodev1.ComputeResult{CommitId: cur, Changes: changes, Speculative: results}, nil
}

// stackOne merges src onto cur as e asks and returns the new candidate, its tree when known
// without another git call, and the commits it replayed. An entry that can't go on the stack
// comes back with res.skipped set, not as an error; errors are failures of the call itself.
func (o *op) stackOne(ctx context.Context, cur, src string, e *gitv1.SpeculativeEntry, branch, committer string, budget int,
	res *gitv1.SpeculativeResult,
) (commit, tree string, replayed int, err error) {
	skip := func(err error) (string, string, int, error) {
		if errors.Is(err, errPrecondition) {
			res.Skipped, res.Reason = true, strings.TrimPrefix(err.Error(), errPrecondition.Error()+": ")
			return "", "", 0, nil
		}
		return "", "", 0, err
	}
	upToDate, err := o.ancestor(ctx, src, cur)
	if err != nil {
		return "", "", 0, err
	}
	if upToDate {
		res.UpToDate = true
		return cur, "", 0, nil
	}
	author := committer
	if e.GetAuthor() != nil {
		if author, err = ident(e.GetAuthor(), o.now); err != nil {
			return "", "", 0, fmt.Errorf("author: %w", err)
		}
	}
	switch m := e.GetMethod(); m {
	case gitv1.MergeMethod_MERGE_METHOD_FAST_FORWARD:
		ff, err := o.ancestor(ctx, cur, src)
		if err != nil {
			return "", "", 0, err
		}
		if !ff {
			return skip(precondition("%s is not a fast-forward of the stack", src))
		}
		return src, "", 0, nil
	case gitv1.MergeMethod_MERGE_METHOD_REBASE, gitv1.MergeMethod_MERGE_METHOD_REBASE_MERGE:
		next, conflicts, n, err := o.replay(ctx, cur, src, committer, budget)
		if err != nil {
			return skip(err)
		}
		if len(conflicts) > 0 {
			res.Skipped, res.Conflicts = true, conflicts
			return "", "", 0, nil
		}
		if m == gitv1.MergeMethod_MERGE_METHOD_REBASE_MERGE {
			tree, err := o.w.treeOf(ctx, next)
			if err != nil {
				return skip(err)
			}
			msg := e.GetMessage()
			if len(msg) == 0 {
				msg = fmt.Appendf(nil, "Merge %s into %s\n", src, branch)
			}
			id, err := o.w.commit(ctx, tree, []string{cur, next}, author, committer, msg)
			return id, tree, n, err
		}
		return next, "", n, nil
	case gitv1.MergeMethod_MERGE_METHOD_UNSPECIFIED, gitv1.MergeMethod_MERGE_METHOD_MERGE, gitv1.MergeMethod_MERGE_METHOD_SQUASH:
		mt, err := o.w.mergeTree(ctx, "", cur, src)
		if err != nil {
			return skip(err)
		}
		if len(mt.conflicts) > 0 {
			res.Skipped, res.Conflicts = true, mt.conflicts
			return "", "", 0, nil
		}
		msg, parents := e.GetMessage(), []string{cur, src}
		if m == gitv1.MergeMethod_MERGE_METHOD_SQUASH {
			parents = parents[:1]
			if len(msg) == 0 {
				msg = fmt.Appendf(nil, "Squashed %s into %s\n", src, branch)
			}
		} else if len(msg) == 0 {
			msg = fmt.Appendf(nil, "Merge %s into %s\n", src, branch)
		}
		id, err := o.w.commit(ctx, mt.tree, parents, author, committer, msg)
		return id, mt.tree, 0, err
	default:
		return "", "", 0, invalid("unknown merge method %v", m)
	}
}
