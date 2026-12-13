//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestGameDayLoad is the load that scripts/gameday.sh runs while it injects each game-day
// fault (M4.G1). It runs only with GITDB_E2E_GAMEDAY set to the workload's length.
//
// The mix is the M2 one, scaled to compose: GITDB_E2E_GAMEDAY_REPOS repos (default 4), each
// with GITDB_E2E_GAMEDAY_PUSHERS clients (default 2) pushing a linear chain of small commits
// to their own branch, and GITDB_E2E_GAMEDAY_CLONERS clients (default 4) cloning random repos.
// Failed operations are retried after a pause, as a client would.
//
// Afterwards, as in TestF12Failover, each branch must be at the last acknowledged commit or
// at one attempted after it: never behind, which would be an acknowledged push lost. A push
// lost on purpose (the restore scenario rolls a repo back to its backup) is pushed again by
// its client, since the client's chain still holds it, so the check holds there too. Every
// repo must then clone and pass fsck.
//
// The script reads two lines from stdout: "GAMEDAY_ORG <org>" when the repos exist, and
// "GAMEDAY_RESULT <json>" at the end.
func TestGameDayLoad(t *testing.T) {
	d, err := time.ParseDuration(os.Getenv("GITDB_E2E_GAMEDAY"))
	if err != nil {
		t.Skip("GITDB_E2E_GAMEDAY not set; scripts/gameday.sh runs this")
	}
	nRepos := envInt(t, "GITDB_E2E_GAMEDAY_REPOS", 4)
	nPushers := envInt(t, "GITDB_E2E_GAMEDAY_PUSHERS", 2)
	nCloners := envInt(t, "GITDB_E2E_GAMEDAY_CLONERS", 4)
	e := setup(t)
	o := e.newOrg(t, "gameday")
	urls := make([]string, nRepos)
	for i := range urls {
		urls[i] = e.gitURL(e.repo(t, o, fmt.Sprintf("r%d", i), false), o.writer)
	}
	_, _ = fmt.Fprintf(os.Stdout, "GAMEDAY_ORG %s\n", o.name) // read by scripts/gameday.sh

	type pusher struct {
		repo, branch string
		acked        string   // last acknowledged commit
		after        []string // commits attempted after it, outcome unknown
		ok, fails    int
		lat          []time.Duration
	}
	var (
		mu       sync.Mutex
		lastOK   = time.Now() // the last acknowledged push, any client
		longest  time.Duration
		clonesOK int
		clonesNo int
		started  = time.Now()
		deadline = started.Add(d)
	)
	noteOK := func() {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		longest = max(longest, now.Sub(lastOK))
		lastOK = now
	}
	pushers := make([]*pusher, 0, nRepos*nPushers)
	for r := range nRepos {
		for p := range nPushers {
			pushers = append(pushers, &pusher{repo: urls[r], branch: fmt.Sprintf("refs/heads/p%d", p)})
		}
	}
	var wg sync.WaitGroup
	for i, p := range pushers {
		wg.Go(func() {
			g := newGit(t, e)
			dir := t.TempDir()
			g.run(dir, "init", "-q")
			for n := 0; time.Now().Before(deadline); n++ {
				c := g.commit(dir, map[string]string{"f": strconv.Itoa(n), fmt.Sprintf("c%d", i): strconv.Itoa(n)}, strconv.Itoa(n))
				start := time.Now()
				if out, err := g.try(dir, "push", "-q", p.repo, "HEAD:"+p.branch); err != nil {
					p.after = append(p.after, c)
					p.fails++
					if p.fails <= 3 || p.fails%20 == 0 {
						t.Logf("push %d/%s failed (%d so far): %v %s", i, p.branch, p.fails, err, strings.TrimSpace(out))
					}
					time.Sleep(time.Second)
					continue
				}
				p.lat = append(p.lat, time.Since(start))
				p.acked, p.after = c, nil
				p.ok++
				noteOK()
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
	for range nCloners {
		wg.Go(func() {
			g := newGit(t, e)
			for time.Now().Before(deadline) {
				dir := filepath.Join(t.TempDir(), "c")
				_, err := g.try(".", "clone", "-q", "--bare", urls[rand.IntN(len(urls))], dir) // #nosec G404 -- load mix
				mu.Lock()
				if err != nil {
					clonesNo++
				} else {
					clonesOK++
				}
				mu.Unlock()
				_ = os.RemoveAll(dir)
				if err != nil {
					time.Sleep(time.Second)
				}
			}
		})
	}
	wg.Wait()
	mu.Lock()
	longest = max(longest, time.Since(lastOK))
	mu.Unlock()

	// The cluster has to be readable again by now; give it a little longer if it isn't.
	g := newGit(t, e)
	refs := make([]map[string]string, len(urls))
	for i, u := range urls {
		for start := time.Now(); ; time.Sleep(2 * time.Second) {
			out, err := g.try(".", "ls-remote", u)
			if err == nil {
				refs[i] = map[string]string{}
				for l := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
					if oid, name, ok := strings.Cut(l, "\t"); ok {
						refs[i][name] = oid
					}
				}
				break
			}
			if time.Since(start) > 3*time.Minute {
				t.Fatalf("repo %d not readable 3m after the workload: %v\n%s", i, err, out)
			}
		}
	}
	var (
		lat            []time.Duration
		pushOK, pushNo int
	)
	for i, p := range pushers {
		lat = append(lat, p.lat...)
		pushOK += p.ok
		pushNo += p.fails
		if p.ok == 0 {
			t.Errorf("pusher %d: no push succeeded", i)
			continue
		}
		got := refs[slices.Index(urls, p.repo)][p.branch]
		if got != p.acked && !slices.Contains(p.after, got) {
			t.Errorf("pusher %d: %s at %q, but %s was acknowledged and only %v were attempted after it", i, p.branch, got, p.acked, p.after)
		}
	}
	for _, u := range urls {
		dir := t.TempDir()
		g.run(dir, "clone", "-q", "--mirror", u, ".")
		g.run(dir, "fsck", "--strict")
	}
	slices.Sort(lat)
	var sum time.Duration
	for _, l := range lat {
		sum += l
	}
	mean := 0.0
	if len(lat) > 0 {
		mean = float64((sum / time.Duration(len(lat))).Milliseconds())
	}
	pct := func(q float64) float64 {
		if len(lat) == 0 {
			return 0
		}
		return float64(lat[min(len(lat)-1, int(q*float64(len(lat))))].Milliseconds())
	}
	res, _ := json.Marshal(map[string]any{
		"seconds": int(time.Since(started).Seconds()), "pushes_ok": pushOK, "pushes_failed": pushNo,
		"clones_ok": clonesOK, "clones_failed": clonesNo, "push_mean_ms": mean, "push_p50_ms": pct(0.5), "push_p99_ms": pct(0.99),
		"longest_push_gap_s": int(longest.Seconds()), "failed": t.Failed(),
	})
	_, _ = fmt.Fprintf(os.Stdout, "GAMEDAY_RESULT %s\n", res) // read by scripts/gameday.sh
}

func envInt(t *testing.T, k string, def int) int {
	t.Helper()
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("%s: %v", k, err)
	}
	return n
}
