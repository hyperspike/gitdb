//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
		started  = time.Now()
		deadline = started.Add(d)
	)
	note := func(s *stat, took time.Duration, err error, what, out string) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil && rejectedCleanly(out) {
			s.rejected++
			return
		}
		if err != nil {
			s.failed++
			if len(s.errs) < 10 {
				s.errs = append(s.errs, fmt.Sprintf("%s at +%ds: %v %s", what, int(time.Since(started).Seconds()), err, strings.TrimSpace(out)))
			}
			return
		}
		s.ok++
		s.lat = append(s.lat, took)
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
				note(s, time.Since(start), err, "clone "+transport(u), out)
				_ = os.RemoveAll(dir)
			}
		})
	}
	for i := range nPushers {
		wg.Go(func() {
			g := newGit(t, e)
			dir := t.TempDir()
			g.run(dir, "init", "-q")
			for n := 0; time.Now().Before(deadline); n++ {
				g.commit(dir, map[string]string{"f": strconv.Itoa(n)}, strconv.Itoa(n))
				start := time.Now()
				out, err := g.tryWithin(cloneTimeout, dir, "push", "-q", small, fmt.Sprintf("HEAD:refs/heads/p%d", i))
				note(&pushes, time.Since(start), err, "push", out)
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
	_, _ = fmt.Fprintln(os.Stdout, "FRONTDOOR_READY") // read by scripts/frontdoor-k8s.sh
	wg.Wait()

	res := map[string]any{"seconds": int(time.Since(started).Seconds()), "size": size}
	add := func(name string, s *stat) {
		var longest time.Duration
		for _, l := range s.lat {
			longest = max(longest, l)
		}
		res[name+"_ok"], res[name+"_failed"], res[name+"_max_s"] = s.ok, s.failed, int(longest.Seconds())
		res[name+"_rejected"] = s.rejected
		for _, e := range s.errs {
			t.Errorf("%s", e)
		}
	}
	for tr, s := range clones {
		add("clones_"+tr, s)
	}
	add("pushes", &pushes)
	for tr, s := range clones {
		if s.ok == 0 {
			t.Errorf("no %s clone finished", tr)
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
