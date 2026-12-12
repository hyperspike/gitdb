//go:build integration && failpoints

// Package soak is the long-running fault soak (plan M2.F3).
package soak

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/testcluster"
	"github.com/hyperspike/gitdb/test/linearizability"
)

func TestMain(m *testing.M) { os.Exit(testcluster.Main(m)) }

// TestSoak runs the linearizability workload with the nemesis for SOAK_DURATION (e.g. 1h;
// skipped when unset), plus a background client that clones and fscks a repo over and over.
// It runs in windows of SOAK_WINDOW (default 5m), each on fresh repos:
//
//  1. the workload and the nemesis run for the window; the window's history must be
//     linearizable;
//  2. the faults stop, and every replica must be current within heal_after + 1 min of the
//     last fault (the M2 exit criterion);
//  3. the fast invariant check (PostgreSQL only) runs; every hour, and after the last window,
//     the full check (I1, I2: every replica's repo) runs too.
//
// The report (violations, fault timeline, time to converge after each window, push and
// fetch error rates) goes to SOAK_REPORT, default soak-report.md in the test's temp dir.
func TestSoak(t *testing.T) {
	total, err := time.ParseDuration(os.Getenv("SOAK_DURATION"))
	if err != nil {
		t.Skip("set SOAK_DURATION (e.g. 1h) to run the soak")
	}
	window := 5 * time.Minute
	if w, err := time.ParseDuration(os.Getenv("SOAK_WINDOW")); err == nil && w > 0 {
		window = w
	}
	const healAfter = 200 * time.Millisecond
	c := testcluster.New(t, testcluster.Options{Nodes: 3, Routers: 2, Reconciler: true, Env: linearizability.NemesisEnv})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go linearizability.AdvanceClock(ctx, c)

	rep := &report{start: time.Now(), counts: map[string]int{}}
	clones := startCloner(ctx, t, c)

	lastFull := time.Now()
	for i := 0; time.Since(rep.start) < total; i++ {
		w := windowResult{n: i + 1, start: time.Now()}
		var faults []linearizability.Fault
		var mu sync.Mutex
		counts := linearizability.Run(t, c, linearizability.Options{
			Ops: 1 << 30, Duration: min(window, total-time.Since(rep.start)), Clients: linearizability.EnvInt("LIN_CLIENTS", 16),
			Org: fmt.Sprintf("w%d", i+1),
			Nemesis: linearizability.Nemesis(t, c, func(f linearizability.Fault) {
				mu.Lock()
				faults = append(faults, f)
				mu.Unlock()
			}),
		})
		w.counts, w.faults = counts, faults
		var lastFault time.Time
		for _, f := range faults {
			if f.End.After(lastFault) {
				lastFault = f.End
			}
		}
		if _, err := linearizability.Converge(ctx, c, healAfter+time.Minute); err != nil {
			w.violations = append(w.violations, "convergence: "+err.Error())
		}
		if !lastFault.IsZero() {
			w.healAfterLastFault = time.Since(lastFault)
		}
		full := time.Since(lastFull) >= time.Hour || time.Since(rep.start) >= total
		cctx, ccancel := context.WithTimeout(ctx, 10*time.Minute)
		r, err := c.CheckReport(cctx, full)
		ccancel()
		w.full = full
		if full {
			lastFull = time.Now()
		}
		switch {
		case err != nil:
			w.violations = append(w.violations, "invariant checker: "+err.Error())
		case !r.OK():
			w.violations = append(w.violations, "invariants: "+r.String())
		}
		w.end = time.Now()
		rep.add(w)
		t.Logf("window %d: %v, %d faults, converged %v after the last fault, %s check: %v",
			w.n, counts, len(faults), w.healAfterLastFault.Round(time.Millisecond), map[bool]string{true: "full", false: "fast"}[full],
			map[bool]string{true: "ok", false: strings.Join(w.violations, "; ")}[len(w.violations) == 0])
	}
	cancel()
	rep.clones, rep.cloneFailures = clones()
	path := os.Getenv("SOAK_REPORT")
	if path == "" {
		path = filepath.Join(t.TempDir(), "soak-report.md")
	}
	if err := os.WriteFile(path, []byte(rep.markdown()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("soak report: %s", path)
	for _, w := range rep.windows {
		for _, v := range w.violations {
			t.Errorf("window %d: %s", w.n, v)
		}
	}
}

// startCloner clones and fscks a repo every second until ctx ends, through either router.
// Failed clones are expected during faults and are counted; a clone that succeeds but fails
// fsck is a test failure. The returned func waits for it and gives the counts.
func startCloner(ctx context.Context, t *testing.T, c *testcluster.Cluster) func() (int, int) {
	t.Helper()
	c.Seed("soak/clones", false)
	tok := c.Token("soak-cloner", "soak", "write")
	git, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir(), Client: true})
	if err != nil {
		t.Fatal(err)
	}
	run := func(dir string, args ...string) error {
		var out strings.Builder
		full := append([]string{"-c", "user.name=s", "-c", "user.email=s@example.com", "-c", "core.askPass=false", "-c", "credential.helper="}, args...)
		err := git.Run(ctx, gitexec.Cmd{Dir: dir, Args: full, Stdout: &out, Stderr: &out})
		if err != nil {
			return fmt.Errorf("%w\n%s", err, out.String())
		}
		return nil
	}
	src := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "seed"},
		{"push", "-q", c.RepoURL(0, "soak/clones", tok), "HEAD:refs/heads/main"}} {
		if err := run(src, args...); err != nil {
			t.Fatal(err)
		}
	}
	var n, failed atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ctx.Err() == nil; i++ {
			dir := filepath.Join(t.TempDir(), "c")
			n.Add(1)
			if err := run(filepath.Dir(dir), "clone", "-q", "--mirror", c.RepoURL(i%2, "soak/clones", tok), dir); err != nil {
				failed.Add(1)
			} else if err := run(dir, "fsck", "--strict"); err != nil {
				t.Errorf("a clone that succeeded fails fsck: %v", err)
			}
			_ = os.RemoveAll(dir)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}()
	return func() (int, int) { <-done; return int(n.Load()), int(failed.Load()) }
}

type windowResult struct {
	n                  int
	start, end         time.Time
	counts             map[string]int
	faults             []linearizability.Fault
	healAfterLastFault time.Duration
	full               bool
	violations         []string
}

type report struct {
	start                 time.Time
	windows               []windowResult
	counts                map[string]int
	clones, cloneFailures int
}

func (r *report) add(w windowResult) {
	r.windows = append(r.windows, w)
	for k, v := range w.counts {
		r.counts[k] += v
	}
}

func (r *report) markdown() string {
	var b strings.Builder
	elapsed := time.Since(r.start).Round(time.Second)
	fmt.Fprintf(&b, "# GitDB soak report\n\nStarted %s, ran %v in %d windows.\n\n", r.start.Format(time.RFC3339), elapsed, len(r.windows))
	violations := 0
	for _, w := range r.windows {
		violations += len(w.violations)
	}
	fmt.Fprintf(&b, "## Verdict\n\n")
	if violations == 0 {
		fmt.Fprintf(&b, "No linearizability or invariant violations; every window converged within heal_after + 1 min of its last fault.\n\n")
	} else {
		fmt.Fprintf(&b, "**%d violations** (listed per window below).\n\n", violations)
	}
	pushes := r.counts["push-applied"] + r.counts["push-rejected"] + r.counts["push-failed"] + r.counts["push-unknown"]
	reads := r.counts["read"] + r.counts["read-failed"]
	fmt.Fprintf(&b, "## Error rates\n\n| | count | errors | rate |\n|---|---|---|---|\n")
	fmt.Fprintf(&b, "| pushes (failed or ambiguous; rejected leases are not errors) | %d | %d | %s |\n", pushes,
		r.counts["push-failed"]+r.counts["push-unknown"], pct(r.counts["push-failed"]+r.counts["push-unknown"], pushes))
	fmt.Fprintf(&b, "| reads (ls-remote) | %d | %d | %s |\n", reads, r.counts["read-failed"], pct(r.counts["read-failed"], reads))
	fmt.Fprintf(&b, "| background clones | %d | %d | %s |\n\n", r.clones, r.cloneFailures, pct(r.cloneFailures, r.clones))
	fmt.Fprintf(&b, "Outcomes: %v\n\n", r.counts)

	kinds := map[string]int{}
	var heals []time.Duration
	for _, w := range r.windows {
		for _, f := range w.faults {
			kinds[f.Kind]++
		}
		if w.healAfterLastFault > 0 {
			heals = append(heals, w.healAfterLastFault)
		}
	}
	fmt.Fprintf(&b, "## Faults\n\n| kind | count |\n|---|---|\n")
	names := make([]string, 0, len(kinds))
	for k := range kinds {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		fmt.Fprintf(&b, "| %s | %d |\n", k, kinds[k])
	}
	if len(heals) > 0 {
		slices.Sort(heals)
		fmt.Fprintf(&b, "\nTime from a window's last fault to every replica current: median %v, max %v.\n",
			heals[len(heals)/2].Round(time.Millisecond), heals[len(heals)-1].Round(time.Millisecond))
	}
	fmt.Fprintf(&b, "\n## Windows\n\n| # | start | ops | faults | converged after last fault | check | violations |\n|---|---|---|---|---|---|---|\n")
	for _, w := range r.windows {
		ops := 0
		for _, v := range w.counts {
			ops += v
		}
		check := "fast"
		if w.full {
			check = "full"
		}
		fmt.Fprintf(&b, "| %d | %s | %d | %d | %v | %s | %s |\n", w.n, w.start.Format("15:04:05"), ops, len(w.faults),
			w.healAfterLastFault.Round(time.Millisecond), check, strings.Join(w.violations, "; "))
	}
	fmt.Fprintf(&b, "\n## Fault timeline\n\n| start | end | kind | target |\n|---|---|---|---|\n")
	for _, w := range r.windows {
		for _, f := range w.faults {
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", f.Start.Format("15:04:05.000"), f.End.Format("15:04:05.000"), f.Kind, f.Target)
		}
	}
	return b.String()
}

func pct(n, d int) string {
	if d == 0 {
		return "—"
	}
	return fmt.Sprintf("%.2f%%", 100*float64(n)/float64(d))
}
