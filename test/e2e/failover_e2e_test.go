//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestF12Failover is the push side of F12 (plan M2.P1, M2.F1): clients push while
// scripts/failover.sh kills the Patroni primary and later restarts it. It runs only with
// GITDB_E2E_FAILOVER set to the workload's length (e.g. 90s).
//
// Each client pushes a linear chain of commits to its own branch. A push that failed may
// still have committed (the router lost PostgreSQL around COMMIT), so afterwards each branch
// must be at the last acknowledged commit or at one attempted after it. Never behind: that
// would be an acknowledged push lost in the failover. Then every branch must be fetchable and
// fsck-clean.
func TestF12Failover(t *testing.T) {
	d, err := time.ParseDuration(os.Getenv("GITDB_E2E_FAILOVER"))
	if err != nil {
		t.Skip("GITDB_E2E_FAILOVER not set; scripts/failover.sh runs this")
	}
	e := setup(t)
	o := e.newOrg(t, "failover")
	path := e.repo(t, o, "r", false)
	url := e.gitURL(path, o.writer)

	const clients = 4
	type result struct {
		acked     string   // last acknowledged commit
		after     []string // commits attempted after it, outcome unknown
		ok, fails int
	}
	results := make([]result, clients)
	deadline := time.Now().Add(d)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g := newGit(t, e)
			dir := t.TempDir()
			g.run(dir, "init", "-q")
			branch := fmt.Sprintf("refs/heads/c%d", i)
			r := &results[i]
			for n := 0; time.Now().Before(deadline); n++ {
				c := g.commit(dir, map[string]string{"f": fmt.Sprint(n)}, fmt.Sprint(n))
				if _, err := g.try(dir, "push", "-q", url, "HEAD:"+branch); err != nil {
					r.after = append(r.after, c)
					r.fails++
					time.Sleep(200 * time.Millisecond)
					continue
				}
				r.acked, r.after = c, nil
				r.ok++
			}
		}()
	}
	wg.Wait()

	// The cluster has to be writable again by now; give it a little longer if it isn't.
	g := newGit(t, e)
	var refs map[string]string
	for start := time.Now(); ; time.Sleep(2 * time.Second) {
		out, err := g.try(".", "ls-remote", url)
		if err == nil {
			refs = map[string]string{}
			for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
				if oid, name, ok := strings.Cut(l, "\t"); ok {
					refs[name] = oid
				}
			}
			break
		}
		if time.Since(start) > 2*time.Minute {
			t.Fatalf("cluster not readable 2m after the workload: %v\n%s", err, out)
		}
	}
	for i, r := range results {
		t.Logf("client %d: %d pushes acknowledged, %d failed", i, r.ok, r.fails)
		if r.ok == 0 {
			t.Errorf("client %d: no push succeeded", i)
			continue
		}
		got := refs[fmt.Sprintf("refs/heads/c%d", i)]
		if got != r.acked && !slices.Contains(r.after, got) {
			t.Errorf("client %d: branch at %s, but %s was acknowledged and only %v were attempted after it", i, got, r.acked, r.after)
		}
	}
	dir := t.TempDir()
	g.run(dir, "clone", "-q", "--mirror", url, ".")
	g.run(dir, "fsck", "--strict")
}
