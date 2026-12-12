//go:build integration

package linearizability

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/testcluster"
)

func TestMain(m *testing.M) { os.Exit(testcluster.Main(m)) }

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// client is one workload client: its own local repo for building commits, and its last view
// of each repo's refs, which its pushes use as leases.
type client struct {
	id   int
	git  *gitexec.Runner
	dir  string
	rng  *rand.Rand
	seq  int
	view map[string]Refs
	tree string // the empty tree
}

func (c *client) run(ctx context.Context, stdin string, args ...string) (string, error) {
	var out, errb strings.Builder
	full := append([]string{"-c", "user.name=lin", "-c", "user.email=lin@example.com", "-c", "core.askPass=false",
		"-c", "credential.helper=", "-c", "protocol.version=2"}, args...)
	cmd := gitexec.Cmd{Dir: c.dir, Args: full, Stdout: &out, Stderr: &errb}
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	err := c.git.Run(ctx, cmd)
	return out.String() + errb.String(), err
}

func (c *client) must(ctx context.Context, stdin string, args ...string) string {
	out, err := c.run(ctx, stdin, args...)
	if err != nil {
		panic(fmt.Sprintf("git %v: %v\n%s", args, err, out))
	}
	return strings.TrimSpace(out)
}

// commit builds a fresh root commit, sometimes carrying a 1 MiB random blob.
func (c *client) commit(ctx context.Context) string {
	c.seq++
	tree := c.tree
	if c.rng.IntN(20) == 0 {
		blob := make([]byte, 1<<20)
		_, _ = crand.Read(blob)
		f := filepath.Join(c.dir, "blob")
		if err := os.WriteFile(f, blob, 0o600); err != nil {
			panic(err)
		}
		oid := c.must(ctx, "", "hash-object", "-w", f)
		tree = c.must(ctx, "100644 blob "+oid+"\tblob\n", "mktree")
	}
	return c.must(ctx, "", "commit-tree", tree, "-m", fmt.Sprintf("c%d-%d", c.id, c.seq))
}

func parseLsRemote(out string) Refs {
	r := Refs{}
	for line := range strings.SplitSeq(out, "\n") {
		oid, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && strings.HasPrefix(name, "refs/heads/") {
			r[name] = oid
		}
	}
	return r
}

// pushedAll reports whether git's --porcelain output marks every ref in cmds as updated
// (flags ' ', '+', '-', '*'). git can exit 0 when the connection dropped after the pack was
// sent; it then reports no ref, and the push is Unknown.
func pushedAll(out string, cmds []Command) bool {
	done := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		if len(line) < 2 || line[1] != '\t' || !strings.ContainsRune(" +-*", rune(line[0])) {
			continue
		}
		spec, _, _ := strings.Cut(line[2:], "\t")
		_, dst, _ := strings.Cut(spec, ":")
		done[dst] = true
	}
	for _, c := range cmds {
		if !done[c.Ref] {
			return false
		}
	}
	return true
}

// classify turns a failed git push's output into an outcome.
func classify(out string) Outcome {
	switch {
	case strings.Contains(out, "stale info"), strings.Contains(out, "fetch first"), strings.Contains(out, "atomic transaction failed"):
		return Rejected
	case strings.Contains(out, "internal error"):
		return Unknown // the commit may have run
	case strings.Contains(out, "retry the push"):
		return Failed // refused before the commit point
	}
	return Unknown
}

// M1.T3: many clients push and fetch real git against a cluster; the history must be
// linearizable per repo (plan §4.5). Read-your-writes (I3) needs no separate check here: a
// client's fetch starts after its push returned, so real-time order already puts the fetch after
// the push, and porcupine rejects any read of an older state. Reads go through both routers. LIN_OPS (default 1000) and LIN_CLIENTS (default 16) size
// it; the M1 exit run uses LIN_OPS=10000.
func TestLinearizable(t *testing.T) {
	c := testcluster.New(t, testcluster.Options{Nodes: 3, Routers: 2})
	counts := workload(t, c, envInt("LIN_OPS", 1000), envInt("LIN_CLIENTS", 16), nil)
	if counts["push-applied"] == 0 || counts["push-rejected"] == 0 || counts["read"] == 0 {
		t.Errorf("workload didn't exercise every outcome: %v", counts)
	}
}

// workload runs the clients against c until ops operations are done, with nemesis (if any)
// running alongside until they finish, and checks the history. Reads that fail are not
// operations: they returned nothing.
func workload(t *testing.T, c *testcluster.Cluster, ops, clients int, nemesis func(ctx context.Context)) map[string]int {
	t.Helper()
	const repos, refsPerRepo = 2, 4
	var urls []string
	for i := range repos {
		path := fmt.Sprintf("lin/r%d", i)
		c.Seed(path, false)
		urls = append(urls, path)
	}
	tok := c.Token("lin", "lin", "write")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	git, err := gitexec.New(ctx, gitexec.Options{Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	var (
		mu      sync.Mutex
		history []porcupine.Operation
		left    atomic.Int64
		counts  = map[string]int{}
	)
	left.Store(int64(ops))
	record := func(op porcupine.Operation, kind string) {
		mu.Lock()
		history = append(history, op)
		counts[kind]++
		mu.Unlock()
	}
	record0 := func(kind string) {
		mu.Lock()
		counts[kind]++
		mu.Unlock()
	}
	nctx, stopNemesis := context.WithCancel(ctx)
	var nwg sync.WaitGroup
	if nemesis != nil {
		nwg.Go(func() { nemesis(nctx) })
	}
	var wg sync.WaitGroup
	for id := range clients {
		// #nosec G404 -- workload choices, not secrets
		cl := &client{id: id, git: git, dir: t.TempDir(), rng: rand.New(rand.NewPCG(uint64(id), uint64(start.UnixNano()))), view: map[string]Refs{}}
		cl.must(ctx, "", "init", "-q")
		cl.tree = cl.must(ctx, "", "mktree")
		wg.Go(func() {
			for left.Add(-1) >= 0 {
				repo := urls[cl.rng.IntN(len(urls))]
				u := c.RepoURL(cl.rng.IntN(2), repo, tok)
				if cl.view[repo] == nil || cl.rng.IntN(3) == 0 {
					call := time.Since(start).Nanoseconds()
					out, err := cl.run(ctx, "", "ls-remote", u)
					ret := time.Since(start).Nanoseconds()
					if err != nil {
						if nemesis == nil {
							t.Errorf("client %d ls-remote: %v\n%s", cl.id, err, out)
							return
						}
						record0("read-failed")
						delete(cl.view, repo)
						continue
					}
					refs := parseLsRemote(out)
					cl.view[repo] = refs
					record(porcupine.Operation{ClientId: cl.id, Call: call, Return: ret, Input: Input{Repo: repo}, Output: Output{Refs: refs}}, "read")
					continue
				}
				// A push of one ref, or an atomic push of two, leased on this client's view.
				n := 1
				if cl.rng.IntN(4) == 0 {
					n = 2
				}
				perm := cl.rng.Perm(refsPerRepo)[:n]
				var cmds []Command
				args := []string{"push", "--porcelain"}
				if n > 1 {
					args = append(args, "--atomic")
				}
				var specs []string
				for _, k := range perm {
					ref := fmt.Sprintf("refs/heads/b%d", k)
					old := cl.view[repo][ref]
					var nw string
					if old != "" && cl.rng.IntN(10) == 0 {
						nw = "" // delete
					} else {
						nw = cl.commit(ctx)
					}
					cmds = append(cmds, Command{Ref: ref, Old: old, New: nw})
					args = append(args, "--force-with-lease="+ref+":"+old)
					specs = append(specs, nw+":"+ref)
				}
				args = append(append(args, u), specs...)
				call := time.Since(start).Nanoseconds()
				out, err := cl.run(ctx, "", args...)
				ret := time.Since(start).Nanoseconds()
				outcome := Applied
				if err == nil && !pushedAll(out, cmds) {
					outcome = Unknown
				} else if err != nil {
					var ge *gitexec.Error
					if !errors.As(err, &ge) {
						t.Errorf("client %d push: %v", cl.id, err)
						return
					}
					outcome = classify(out)
					if outcome == Failed && os.Getenv("LIN_DEBUG") != "" {
						t.Logf("client %d push failed:\n%s", cl.id, out)
					}
				}
				record(porcupine.Operation{ClientId: cl.id, Call: call, Return: ret, Input: Input{Repo: repo, Commands: cmds}, Output: Output{Outcome: outcome}}, "push-"+outcome.String())
				if outcome == Applied {
					cl.view[repo] = apply(cl.view[repo], cmds)
				} else {
					delete(cl.view, repo) // re-read before the next lease
				}
			}
		})
	}
	wg.Wait()
	stopNemesis()
	nwg.Wait()
	elapsed := time.Since(start)
	t.Logf("%d operations by %d clients in %v (%.0f ops/s): %v", len(history), clients, elapsed.Round(time.Millisecond),
		float64(len(history))/elapsed.Seconds(), counts)

	res, info := porcupine.CheckOperationsVerbose(Model.ToModel(), history, 10*time.Minute)
	switch res {
	case porcupine.Ok:
	case porcupine.Illegal:
		f := filepath.Join(t.TempDir(), "linearizability.html")
		if os.Getenv("LIN_VISUALIZE") != "" {
			f = os.Getenv("LIN_VISUALIZE")
		}
		_ = porcupine.VisualizePath(Model.ToModel(), info, f)
		t.Fatalf("history is not linearizable; visualization in %s", f)
	default:
		t.Fatalf("linearizability check timed out")
	}
	return counts
}
