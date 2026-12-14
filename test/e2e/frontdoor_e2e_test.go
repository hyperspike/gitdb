//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestFrontDoorDrain is the load that scripts/frontdoor-k8s.sh runs while it drains and rolls
// the routers behind the front door (M4.D1; design §10.3, requirement 1). It runs only with
// GITDB_E2E_FRONTDOOR set to the workload's length.
//
// Unlike TestGameDayLoad, no connection may fail: a router that drains must finish every
// connection it holds, and the front door must send every new one to a router that is ready.
// So one dropped, reset or hung clone or push fails the test. A clean refusal from behind the
// routers ("retry the push", 503 "temporarily unavailable") is not the front door's doing: it
// proves the connection held, and is counted apart as rejected. A clone that takes longer than
// GITDB_E2E_FRONTDOOR_CLONE_TIMEOUT (default 5m, past the routers' drain_timeout) counts as
// hung. Cloners fetch a repo
// holding GITDB_E2E_FRONTDOOR_SIZE random bytes (default 64 MiB), so each clone is a long flow
// that is in the middle of its transfer when its router starts draining; they alternate HTTPS
// and SSH when the SSH transport is set. Pushers push small commits, as in the game day.
//
// A prober runs `git ls-remote` over HTTPS every second, each on a new connection, so the
// result shows when new connections failed as well as which long ones did. It lists the cloned
// repo, which nothing pushes to: a read of the pushed one can wait out read_wait for a replica
// to catch up, which is the backend's latency, not the front door's.
//
// With GITDB_E2E_FRONTDOOR_MIN_CLONE set, the test fails if the median clone took less: the
// client's rate limit wasn't in effect, so clones weren't mid-transfer when the disruptions came.
//
// With GITDB_E2E_FRONTDOOR_TOLERATE set, for F27 (a node that carries the VIP fails), failures
// are expected: they are recorded with their times instead of failing the test, and each worker
// goes on, which is the client's retry. The test then fails only if a worker never succeeds
// again. The result carries when failures began and ended and the longest a worker took to
// recover.
//
// The script reads "FRONTDOOR_READY" from stdout once the repos exist and the load has
// started, and "FRONTDOOR_RESULT <json>" at the end.
func TestFrontDoorDrain(t *testing.T) {
	d, err := time.ParseDuration(os.Getenv("GITDB_E2E_FRONTDOOR"))
	if err != nil {
		t.Skip("GITDB_E2E_FRONTDOOR not set; scripts/frontdoor-k8s.sh runs this")
	}
	size := int64(envInt(t, "GITDB_E2E_FRONTDOOR_SIZE", 64<<20))
	nCloners := envInt(t, "GITDB_E2E_FRONTDOOR_CLONERS", 4)
	nPushers := envInt(t, "GITDB_E2E_FRONTDOOR_PUSHERS", 4)
	tolerate := os.Getenv("GITDB_E2E_FRONTDOOR_TOLERATE") != ""
	minClone, err := time.ParseDuration(getenv("GITDB_E2E_FRONTDOOR_MIN_CLONE", "0s"))
	if err != nil {
		t.Fatal(err)
	}
	cloneTimeout, err := time.ParseDuration(getenv("GITDB_E2E_FRONTDOOR_CLONE_TIMEOUT", "5m"))
	if err != nil {
		t.Fatal(err)
	}
	e := setup(t)
	o := e.newOrg(t, "frontdoor")
	bigPath := e.repo(t, o, "big", false)
	small := e.gitURL(e.repo(t, o, "small", false), o.writer)

	g := newGit(t, e)
	dir := t.TempDir()
	g.run(dir, "init", "-q")
	sum := randomFile(t, filepath.Join(dir, "blob"), size)
	g.run(dir, "add", "blob")
	g.run(dir, "commit", "-q", "-m", "big")
	g.run(dir, "push", "-q", e.gitURL(bigPath, o.writer), "HEAD:refs/heads/main")

	cloneURLs := []string{e.gitURL(bigPath, o.writer)}
	if e.SSH != nil {
		cloneURLs = append(cloneURLs, e.url("ssh", o, bigPath, "writer"))
	}

	type stat struct {
		ok, failed, rejected int
		lat                  []time.Duration
		errs                 []string
	}
	var (
		mu       sync.Mutex
		clones   = map[string]*stat{}
		pushes   stat
		probes   stat
		started  = time.Now()
		deadline = started.Add(d)
		// Failures in seconds since started, the longest a worker took from the start of its
		// first failed attempt to the end of its next success, and workers that never succeeded
		// after failing.
		firstFail, lastFail = -1, -1
		recovery            time.Duration
		unrecovered         int
	)
	// worker tracks one load goroutine's run of failures, so its recovery can be measured.
	type worker struct{ streak time.Time }
	note := func(s *stat, w *worker, start time.Time, err error, what, out string) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil && rejectedCleanly(out) {
			s.rejected++
			return
		}
		at := int(time.Since(started).Seconds())
		if err != nil {
			s.failed++
			if firstFail < 0 {
				firstFail = int(start.Sub(started).Seconds())
			}
			lastFail = at
			if w.streak.IsZero() {
				w.streak = start
			}
			if len(s.errs) < 10 {
				s.errs = append(s.errs, fmt.Sprintf("%s at +%ds: %v %s", what, int(start.Sub(started).Seconds()), err, strings.TrimSpace(out)))
			}
			return
		}
		s.ok++
		s.lat = append(s.lat, time.Since(start))
		if !w.streak.IsZero() {
			recovery = max(recovery, time.Since(w.streak))
			w.streak = time.Time{}
		}
	}
	var workers []*worker
	newWorker := func() *worker {
		mu.Lock()
		defer mu.Unlock()
		w := &worker{}
		workers = append(workers, w)
		return w
	}
	transport := func(u string) string {
		if strings.HasPrefix(u, "https") {
			return "https"
		}
		return "ssh"
	}
	for _, u := range cloneURLs {
		clones[transport(u)] = &stat{}
	}
	var wg sync.WaitGroup
	for i := range nCloners {
		u := cloneURLs[i%len(cloneURLs)]
		s := clones[transport(u)]
		w := newWorker()
		wg.Go(func() {
			g := newGit(t, e)
			for time.Now().Before(deadline) {
				dir := filepath.Join(t.TempDir(), "c")
				start := time.Now()
				out, err := g.tryWithin(cloneTimeout, ".", "clone", "-q", u, dir)
				if err == nil {
					if got := fileSum(t, filepath.Join(dir, "blob")); got != sum {
						err = fmt.Errorf("blob sha256 %s, want %s", got, sum)
					}
				}
				note(s, w, start, err, "clone "+transport(u), out)
				_ = os.RemoveAll(dir)
			}
		})
	}
	for i := range nPushers {
		w := newWorker()
		wg.Go(func() {
			g := newGit(t, e)
			dir := t.TempDir()
			g.run(dir, "init", "-q")
			for n := 0; time.Now().Before(deadline); n++ {
				g.commit(dir, map[string]string{"f": strconv.Itoa(n)}, strconv.Itoa(n))
				start := time.Now()
				out, err := g.tryWithin(cloneTimeout, dir, "push", "-q", small, fmt.Sprintf("HEAD:refs/heads/p%d", i))
				note(&pushes, w, start, err, "push", out)
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
	pw := newWorker()
	wg.Go(func() {
		g := newGit(t, e)
		for time.Now().Before(deadline) {
			start := time.Now()
			out, err := g.tryWithin(5*time.Second, ".", "ls-remote", "-q", cloneURLs[0])
			note(&probes, pw, start, err, "probe", out)
			time.Sleep(time.Until(start.Add(time.Second)))
		}
	})
	_, _ = fmt.Fprintln(os.Stdout, "FRONTDOOR_READY") // read by scripts/frontdoor-k8s.sh
	wg.Wait()

	res := map[string]any{"seconds": int(time.Since(started).Seconds()), "size": size, "started_unix": started.Unix()}
	add := func(name string, s *stat) {
		var longest time.Duration
		for _, l := range s.lat {
			longest = max(longest, l)
		}
		res[name+"_ok"], res[name+"_failed"], res[name+"_max_s"] = s.ok, s.failed, int(longest.Seconds())
		res[name+"_rejected"] = s.rejected
		for _, e := range s.errs {
			if tolerate {
				t.Logf("%s", e)
			} else {
				t.Errorf("%s", e)
			}
		}
	}
	for tr, s := range clones {
		add("clones_"+tr, s)
	}
	add("pushes", &pushes)
	add("probes", &probes)
	for _, w := range workers {
		if !w.streak.IsZero() {
			unrecovered++
		}
	}
	if unrecovered > 0 {
		t.Errorf("%d workers never succeeded again after failing", unrecovered)
	}
	res["first_fail_s"], res["last_fail_s"], res["recovery_max_s"], res["unrecovered"] = firstFail, lastFail, int(recovery.Seconds()), unrecovered
	var cl []time.Duration
	for tr, s := range clones {
		if s.ok == 0 {
			t.Errorf("no %s clone finished", tr)
		}
		cl = append(cl, s.lat...)
	}
	if len(cl) > 0 {
		slices.Sort(cl)
		res["clones_median_s"] = int(cl[len(cl)/2].Seconds())
		if med := cl[len(cl)/2]; med < minClone {
			t.Errorf("the median clone took %v, under %v: the client's rate limit isn't in effect, so the clones weren't long flows", med, minClone)
		}
	}
	res["failed"] = t.Failed()
	out, _ := json.Marshal(res)
	_, _ = fmt.Fprintf(os.Stdout, "FRONTDOOR_RESULT %s\n", out) // read by scripts/frontdoor-k8s.sh
}

// rejectedCleanly reports output in which the cluster refused the operation in words, telling
// the client to retry: the connection carried the answer, so the front door held.
func rejectedCleanly(out string) bool {
	return strings.Contains(out, "retry the push") || strings.Contains(out, "temporarily unavailable") ||
		strings.Contains(out, "no replica available, retry")
}
