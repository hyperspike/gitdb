//go:build integration

package linearizability

// The workload (M1.T3) and its runner, shared by this package's tests and test/soak (M2.F3).

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	gitv1 "github.com/hyperspike/gitdb/internal/gen/gitdb/git/v1"
	"github.com/hyperspike/gitdb/internal/gitexec"
	"github.com/hyperspike/gitdb/internal/testcluster"
)

// apiOutcome classifies a public API write's result (M5.W5). UNAVAILABLE may come after the
// commit point (a router lost mid-write), so it is Unknown; refusals before any CAS are
// Failed.
func apiOutcome(err error) Outcome {
	switch status.Code(err) {
	case codes.OK:
		return Applied
	case codes.Aborted:
		return Rejected
	case codes.NotFound, codes.PermissionDenied, codes.FailedPrecondition, codes.InvalidArgument:
		return Failed
	}
	return Unknown
}

// apiMove picks an UpdateRefs for ref: to the value another ref has in view (so the target
// is a commit the repo has), or a delete. ok is false when view offers no such target.
func apiMove(rng *rand.Rand, view Refs, ref string) (Command, bool) {
	old := view[ref]
	if old != "" && rng.IntN(5) == 0 {
		return Command{Ref: ref, Old: old}, true
	}
	var targets []string
	for _, v := range view {
		if v != old {
			targets = append(targets, v)
		}
	}
	if len(targets) == 0 {
		return Command{}, false
	}
	slices.Sort(targets)
	return Command{Ref: ref, Old: old, New: targets[rng.IntN(len(targets))]}, true
}

// EnvInt reads a positive integer from the environment, or def.
func EnvInt(name string, def int) int {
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

// Options size one run of the workload.
type Options struct {
	// Ops is how many operations to run; Duration, when set, stops the run earlier.
	Ops      int
	Duration time.Duration
	Clients  int
	// Org names the org the run's repos are created in; each run needs its own.
	Org string
	// Nemesis, when set, runs alongside the clients until they finish. With a nemesis, reads
	// that fail are counted but are not operations: they returned nothing.
	Nemesis func(ctx context.Context)
}

// Run seeds two repos in o.Org, runs the clients against c, and checks the history is
// linearizable (plan §4.5), failing t if not. It returns the operation counts by outcome.
func Run(t testing.TB, c *testcluster.Cluster, o Options) map[string]int {
	t.Helper()
	const repos, refsPerRepo = 2, 4
	ops, clients, nemesis := o.Ops, o.Clients, o.Nemesis
	if o.Org == "" {
		o.Org = "lin"
	}
	var urls []string
	for i := range repos {
		path := fmt.Sprintf("%s/r%d", o.Org, i)
		c.Seed(path, false)
		urls = append(urls, path)
	}
	tok := c.Token(o.Org+"-writer", o.Org, "write")
	var apis []grpc.ClientConnInterface
	for r := range 2 {
		apis = append(apis, c.APIConn(r))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()
	var deadline time.Time
	if o.Duration > 0 {
		deadline = time.Now().Add(o.Duration)
	}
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
			for left.Add(-1) >= 0 && (deadline.IsZero() || time.Now().Before(deadline)) {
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
				// One in four writes goes through the public API instead of git: an
				// UpdateRefs CAS on the same refs, in the same history.
				if cl.rng.IntN(4) == 0 {
					ref := fmt.Sprintf("refs/heads/b%d", cl.rng.IntN(refsPerRepo))
					if cmd, ok := apiMove(cl.rng, cl.view[repo], ref); ok {
						actx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+tok)
						call := time.Since(start).Nanoseconds()
						_, err := gitv1.NewRefServiceClient(apis[cl.rng.IntN(len(apis))]).UpdateRefs(actx, &gitv1.UpdateRefsRequest{
							Header:  &gitv1.WriteHeader{Repository: &gitv1.Repository{Repo: &gitv1.Repository_Path{Path: repo}}},
							Changes: []*gitv1.RefChange{{Name: cmd.Ref, OldTarget: cmd.Old, NewTarget: cmd.New}}})
						ret := time.Since(start).Nanoseconds()
						outcome := apiOutcome(err)
						if outcome == Failed && nemesis == nil && status.Code(err) != codes.NotFound {
							t.Errorf("client %d UpdateRefs: %v", cl.id, err)
							return
						}
						record(porcupine.Operation{ClientId: cl.id, Call: call, Return: ret, Input: Input{Repo: repo, Commands: []Command{cmd}},
							Output: Output{Outcome: outcome}}, "api-"+outcome.String())
						if outcome == Applied {
							cl.view[repo] = apply(cl.view[repo], []Command{cmd})
						} else {
							delete(cl.view, repo)
						}
						continue
					}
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
		t.Fatalf("history is not linearizable; visualization in %s\n%s", f, explainIllegal(history))
	default:
		t.Fatalf("linearizability check timed out")
	}
	return counts
}

// explainIllegal finds the repo whose history isn't linearizable and the shortest prefix of
// it (by call time) that already isn't, and lists that prefix's last operations.
func explainIllegal(history []porcupine.Operation) string {
	byRepo := map[string][]porcupine.Operation{}
	for _, op := range history {
		r := op.Input.(Input).Repo
		byRepo[r] = append(byRepo[r], op)
	}
	m := Model.ToModel()
	for repo, ops := range byRepo {
		if porcupine.CheckOperations(m, ops) {
			continue
		}
		slices.SortFunc(ops, func(a, b porcupine.Operation) int { return cmp.Compare(a.Call, b.Call) })
		// The first n calls. One still running at the last call may depend on a later call,
		// so a running read is dropped and a running push weakened to Unknown.
		illegal := func(n int) bool {
			cut := ops[n-1].Call
			var pre []porcupine.Operation
			for _, op := range ops[:n] {
				if op.Return > cut && op.Call != cut {
					if op.Output.(Output).Refs != nil {
						continue
					}
					op.Output = Output{Outcome: Unknown}
				}
				pre = append(pre, op)
			}
			return !porcupine.CheckOperations(m, pre)
		}
		n := sort.Search(len(ops), func(i int) bool { return illegal(i + 1) }) + 1
		var b strings.Builder
		fmt.Fprintf(&b, "repo %s: first illegal at operation %d of %d; the operations before it:\n", repo, n, len(ops))
		for _, op := range ops[max(0, n-25):min(n, len(ops))] {
			fmt.Fprintf(&b, "  client %2d [%8.3fs .. %8.3fs] %v -> %v\n", op.ClientId, float64(op.Call)/1e9, float64(op.Return)/1e9,
				op.Input.(Input).Commands, describeOutput(op.Output.(Output)))
		}
		return b.String()
	}
	return "every repo is linearizable on its own (?)"
}

func describeOutput(o Output) string {
	if o.Refs != nil {
		return fmt.Sprintf("read %v", o.Refs)
	}
	return o.Outcome.String()
}
