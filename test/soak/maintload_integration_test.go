//go:build integration && failpoints

package soak

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/testcluster"
	"github.com/hyperspike/gitdb/internal/transport"
)

// TestMaintenanceUnderLoad is M3.T3: the load mix (small pushes and clones over several
// repos, scaled down from M2.B1's to fit one machine) runs in alternating phases, idle and
// with maintenance forced on every replica of every repo in a loop: geometric repack,
// commit-graph, pack-refs and the weekly cruft repack and prune, the last on one replica of a
// repo at a time as the reconciler runs it. MAINTLOAD_NO_WEEKLY=1 leaves the weekly job out. The upload-pack p99 of the
// forced phases may be at most MAINTLOAD_MAX_RISE (default 1.25) times the idle phases'.
//
// MAINTLOAD_DURATION is the total time (skipped when unset; e.g. 8m). MAINTLOAD_PHASE is one
// phase (default 1m). MAINTLOAD_REPOS, MAINTLOAD_PUSHERS, MAINTLOAD_CLONERS and
// MAINTLOAD_REPO_MIB size the mix (defaults 4, 4, 8, 8). The report goes to MAINTLOAD_REPORT.
func TestMaintenanceUnderLoad(t *testing.T) {
	total, err := time.ParseDuration(os.Getenv("MAINTLOAD_DURATION"))
	if err != nil || total <= 0 {
		t.Skip("set MAINTLOAD_DURATION (e.g. 8m) to run the maintenance load test")
	}
	phase := envDuration("MAINTLOAD_PHASE", time.Minute)
	repos, pushers, cloners := envInt("MAINTLOAD_REPOS", 4), envInt("MAINTLOAD_PUSHERS", 4), envInt("MAINTLOAD_CLONERS", 8)
	mib := envInt("MAINTLOAD_REPO_MIB", 8)
	maxRise, _ := strconv.ParseFloat(os.Getenv("MAINTLOAD_MAX_RISE"), 64)
	if maxRise == 0 {
		maxRise = 1.25
	}

	c := testcluster.New(t, testcluster.Options{Nodes: 3, Routers: 2})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	git, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir(), Client: true})
	if err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) error {
		var out strings.Builder
		full := append([]string{"-c", "user.name=m", "-c", "user.email=m@example.com", "-c", "core.askPass=false",
			"-c", "credential.helper=", "-c", "init.defaultBranch=main"}, args...)
		if err := git.Run(ctx, gitexec.Cmd{Dir: dir, Args: full, Stdout: &out, Stderr: &out}); err != nil {
			return fmt.Errorf("git %s: %w\n%s", args[0], err, out.String())
		}
		return nil
	}
	must := func(dir string, args ...string) {
		t.Helper()
		if err := run(dir, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Each repo gets mib MiB of history over 16 pushes (16 packs), and a deleted branch whose
	// objects the cruft repack has to carry.
	ids := make([]transport.RepoID, repos)
	paths := make([]string, repos)
	for i := range repos {
		paths[i] = fmt.Sprintf("load/r%d", i)
		ids[i] = c.Seed(paths[i], false)
	}
	tok := c.Token("maintload", "load", "write") // after the org exists
	for i := range repos {
		src := t.TempDir()
		must(src, "init", "-q")
		u := c.RepoURL(0, paths[i], tok)
		for p := range 16 {
			writeRandom(t, filepath.Join(src, fmt.Sprintf("blob%02d", p)), int64(mib)<<20/16)
			must(src, "add", "-A")
			must(src, "commit", "-q", "-m", strconv.Itoa(p))
			must(src, "push", "-q", u, "main")
		}
		must(src, "checkout", "-q", "-b", "gone")
		writeRandom(t, filepath.Join(src, "gone"), 1<<20)
		must(src, "add", "-A")
		must(src, "commit", "-q", "-m", "gone")
		must(src, "push", "-q", u, "gone")
		must(src, "push", "-q", u, ":gone")
	}

	// Phases alternate, idle first. forced is true while the current phase forces maintenance.
	var forced atomic.Bool
	type sample struct {
		forced bool
		d      time.Duration
	}
	var (
		mu                   sync.Mutex
		clones, pushes       []sample
		cleanup, tempdir     []sample
		cloneErrs, pushErrs  atomic.Int64
		maintRuns, maintErrs atomic.Int64
		guarded              atomic.Int64
	)
	record := func(s *[]sample, f bool, d time.Duration) {
		mu.Lock()
		*s = append(*s, sample{f, d})
		mu.Unlock()
	}
	var wg sync.WaitGroup
	for w := range cloners {
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				iter := time.Now()
				dir := filepath.Join(t.TempDir(), "c")
				f, start := forced.Load(), time.Now()
				record(&tempdir, f, start.Sub(iter))
				err := run(filepath.Dir(dir), "clone", "-q", "--mirror", c.RepoURL((w+i)%2, paths[(w+i)%repos], tok), dir)
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					cloneErrs.Add(1)
					t.Logf("clone: %v", err)
				} else {
					// A clone counts in the phase it started in, even if it ends in the next.
					record(&clones, f, time.Since(start))
				}
				rm := time.Now()
				_ = os.RemoveAll(dir)
				record(&cleanup, f, time.Since(rm))
			}
		})
	}
	for w := range pushers {
		wg.Go(func() {
			src := t.TempDir()
			if err := run(src, "init", "-q"); err != nil {
				t.Error(err)
				return
			}
			for i := 0; ctx.Err() == nil; i++ {
				u := c.RepoURL(i%2, paths[(w+i)%repos], tok)
				if err := os.WriteFile(filepath.Join(src, "f"), []byte(fmt.Sprintf("%d %d\n", w, i)), 0o600); err != nil {
					t.Error(err)
					return
				}
				f, start := forced.Load(), time.Now()
				err := run(src, "add", "-A")
				if err == nil {
					err = run(src, "commit", "-q", "-m", strconv.Itoa(i))
				}
				if err == nil {
					err = run(src, "push", "-q", "--force", u, fmt.Sprintf("main:refs/heads/w%d", w))
				}
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					pushErrs.Add(1)
					t.Logf("push: %v", err)
				} else {
					record(&pushes, f, time.Since(start))
				}
			}
		})
	}
	// One maintainer per node, looping over its repos while the phase is forced.
	tasks := []transport.MaintenanceTask{transport.MaintGeometricRepack, transport.MaintCommitGraph,
		transport.MaintPackRefs, transport.MaintFullRepack}
	if os.Getenv("MAINTLOAD_NO_WEEKLY") != "" {
		tasks = tasks[:3]
	}
	// The weekly cruft repack and prune runs on one replica of a repo at a time, as the
	// reconciler leases it (M3.M1); a replica whose turn is taken moves on to the next repo.
	weekly := make([]sync.Mutex, repos)
	for _, id := range c.Nodes() {
		cl := c.Client(0, id)
		wg.Go(func() {
			for i := 0; ctx.Err() == nil; i++ {
				if !forced.Load() {
					select {
					case <-ctx.Done():
					case <-time.After(100 * time.Millisecond):
					}
					continue
				}
				repo, task := i%repos, tasks[(i/repos)%len(tasks)]
				if task == transport.MaintFullRepack {
					if !weekly[repo].TryLock() {
						continue // the next task in the loop is for another repo, so this doesn't spin
					}
				}
				err := cl.RunMaintenance(ctx, ids[repo], task, 0)
				if task == transport.MaintFullRepack {
					weekly[repo].Unlock()
				}
				switch {
				case ctx.Err() != nil:
					return
				case errors.Is(err, transport.ErrConflict): // the prune guard refuses a lagging replica (I5)
					guarded.Add(1)
				case err != nil:
					maintErrs.Add(1)
					t.Logf("maintenance on %s: %v", id, err)
				case err == nil:
					maintRuns.Add(1)
				}
			}
		})
	}

	// An even number of phases, so idle and forced get the same time.
	phases := max(2, int(total/phase)) &^ 1
	start := time.Now()
	for n := range phases {
		forced.Store(n%2 == 1)
		time.Sleep(phase)
	}
	cancel()
	wg.Wait()

	split := func(s []sample, f bool) []time.Duration {
		var out []time.Duration
		for _, x := range s {
			if x.forced == f {
				out = append(out, x.d)
			}
		}
		slices.Sort(out)
		return out
	}
	idleC, forcedC := split(clones, false), split(clones, true)
	idleP, forcedP := split(pushes, false), split(pushes, true)
	rise := float64(quantile(forcedC, 0.99)) / float64(quantile(idleC, 0.99))
	var b strings.Builder
	fmt.Fprintf(&b, "# Maintenance under load (M3.T3)\n\n%s, %d repos of %d MiB, %d pushers, %d cloners, %v phases over %v.\n\n",
		start.UTC().Format(time.RFC3339), repos, mib, pushers, cloners, phase, time.Duration(phases)*phase)
	fmt.Fprintf(&b, "| | idle | maintenance forced |\n|---|---|---|\n")
	fmt.Fprintf(&b, "| clones (upload-pack) | %d | %d |\n", len(idleC), len(forcedC))
	for _, q := range []float64{0.5, 0.9, 0.99, 1} {
		fmt.Fprintf(&b, "| clone p%g | %v | %v |\n", q*100, quantile(idleC, q).Round(time.Millisecond), quantile(forcedC, q).Round(time.Millisecond))
	}
	fmt.Fprintf(&b, "| clone mean | %v | %v |\n", mean(idleC).Round(time.Millisecond), mean(forcedC).Round(time.Millisecond))
	idleR, forcedR := split(cleanup, false), split(cleanup, true)
	fmt.Fprintf(&b, "| clone cleanup mean, max | %v, %v | %v, %v |\n", mean(idleR).Round(time.Millisecond), quantile(idleR, 1).Round(time.Millisecond),
		mean(forcedR).Round(time.Millisecond), quantile(forcedR, 1).Round(time.Millisecond))
	idleT, forcedT := split(tempdir, false), split(tempdir, true)
	fmt.Fprintf(&b, "| clone TempDir mean, max | %v, %v | %v, %v |\n", mean(idleT).Round(time.Millisecond), quantile(idleT, 1).Round(time.Millisecond),
		mean(forcedT).Round(time.Millisecond), quantile(forcedT, 1).Round(time.Millisecond))
	fmt.Fprintf(&b, "| pushes | %d | %d |\n", len(idleP), len(forcedP))
	for _, q := range []float64{0.5, 0.99} {
		fmt.Fprintf(&b, "| push p%g | %v | %v |\n", q*100, quantile(idleP, q).Round(time.Millisecond), quantile(forcedP, q).Round(time.Millisecond))
	}
	fmt.Fprintf(&b, "\nupload-pack p99 rise: %.2fx (limit %.2fx). Maintenance runs: %d (%d refused by the prune guard, errors %d). Clone errors: %d, push errors: %d.\n",
		rise, maxRise, maintRuns.Load(), guarded.Load(), maintErrs.Load(), cloneErrs.Load(), pushErrs.Load())
	t.Log("\n" + b.String())
	if path := os.Getenv("MAINTLOAD_REPORT"); path != "" {
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			t.Error(err)
		}
	}
	if len(idleC) < 20 || len(forcedC) < 20 {
		t.Fatalf("too few clones to compare (%d idle, %d forced): lengthen MAINTLOAD_DURATION", len(idleC), len(forcedC))
	}
	if maintRuns.Load() == 0 {
		t.Fatal("no maintenance ran")
	}
	if cloneErrs.Load()+pushErrs.Load()+maintErrs.Load() > 0 {
		t.Errorf("errors under maintenance: %d clones, %d pushes, %d maintenance runs", cloneErrs.Load(), pushErrs.Load(), maintErrs.Load())
	}
	if rise > maxRise || math.IsNaN(rise) {
		t.Errorf("upload-pack p99 rose %.2fx under forced maintenance, limit %.2fx", rise, maxRise)
	}
}

func quantile(s []time.Duration, q float64) time.Duration {
	if len(s) == 0 {
		return 0
	}
	return s[min(len(s)-1, int(math.Ceil(q*float64(len(s))))-1)]
}

func mean(s []time.Duration) time.Duration {
	if len(s) == 0 {
		return 0
	}
	var t time.Duration
	for _, d := range s {
		t += d
	}
	return t / time.Duration(len(s))
}

func writeRandom(t *testing.T, path string, n int64) {
	t.Helper()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return def
}

func envDuration(k string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(k)); err == nil && v > 0 {
		return v
	}
	return def
}
