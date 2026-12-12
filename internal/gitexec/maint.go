package gitexec

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Maintenance commands (design §8.1). They run in the Maintenance class (its cgroup, or under
// nice/ionice) and never touch refs.

// Expiry is a git approxidate grace ago, "now" for 0.
func Expiry(grace time.Duration) string {
	if grace <= 0 {
		return "now"
	}
	return fmt.Sprintf("%d.seconds.ago", int64(grace/time.Second))
}

func (r *Runner) maint(ctx context.Context, repo string, args ...string) error {
	return r.Run(ctx, Cmd{Dir: repo, Args: args, Class: Maintenance})
}

// threads adds maint_pack_threads to a repack.
func (r *Runner) threads(args ...string) []string {
	if r.maintThread > 0 {
		args = append(args, "--threads="+strconv.Itoa(r.maintThread))
	}
	return args
}

// WriteMIDX writes the multi-pack index and its bitmap.
func (r *Runner) WriteMIDX(ctx context.Context, repo string) error {
	return r.maint(ctx, repo, "multi-pack-index", "write", "--bitmap")
}

// GeometricRepack rolls small packs together so pack sizes grow geometrically. -l keeps
// objects a fork borrows from its pool out of the fork's packs (§8.2).
func (r *Runner) GeometricRepack(ctx context.Context, repo string) error {
	return r.maint(ctx, repo, r.threads("repack", "--geometric=2", "-d", "-l", "--write-midx", "--write-bitmap-index")...)
}

// WriteCommitGraph writes a split, reachable commit-graph with changed-path filters.
func (r *Runner) WriteCommitGraph(ctx context.Context, repo string) error {
	return r.maint(ctx, repo, "commit-graph", "write", "--reachable", "--changed-paths", "--split")
}

// CruftRepack packs everything reachable into one pack and the rest into a cruft pack,
// dropping unreachable objects older than expire.
func (r *Runner) CruftRepack(ctx context.Context, repo, expire string) error {
	return r.maint(ctx, repo, r.threads("repack", "-a", "-d", "-l", "--cruft", "--cruft-expiration="+expire)...)
}

// Prune deletes unreachable loose objects older than expire.
func (r *Runner) Prune(ctx context.Context, repo, expire string) error {
	return r.maint(ctx, repo, "prune", "--expire="+expire)
}

// PackRefs compacts the ref store (the reftable stack).
func (r *Runner) PackRefs(ctx context.Context, repo string) error {
	return r.maint(ctx, repo, "pack-refs", "--all")
}

// ObjectCounts is what git count-objects -v reports.
type ObjectCounts struct {
	Loose int
	Packs int
}

// CountObjects counts loose objects and packs.
func (r *Runner) CountObjects(ctx context.Context, repo string) (ObjectCounts, error) {
	out, err := r.Output(ctx, Cmd{Dir: repo, Args: []string{"count-objects", "-v"}, Class: Maintenance})
	if err != nil {
		return ObjectCounts{}, err
	}
	var c ObjectCounts
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), ": ")
		n, _ := strconv.Atoi(strings.TrimSpace(v))
		switch k {
		case "count":
			c.Loose = n
		case "packs":
			c.Packs = n
		}
	}
	return c, sc.Err()
}

// FetchMember fetches every ref of the member repo at src into the pool at repo under
// prefix (refs/members/<id>/), pruning refs the member no longer has (design §8.2).
func (r *Runner) FetchMember(ctx context.Context, repo, src, prefix string) error {
	return r.maint(ctx, repo, "fetch", "--quiet", "--no-tags", "--prune", "--no-write-fetch-head", "--no-auto-gc",
		"--no-auto-maintenance", src, "+refs/*:"+prefix+"*")
}

// RepackLocal repacks everything the repo reaches into its own packs, including objects it
// borrows through alternates, so the alternates link can be removed.
func (r *Runner) RepackLocal(ctx context.Context, repo string) error {
	return r.maint(ctx, repo, r.threads("repack", "-a", "-d")...)
}
