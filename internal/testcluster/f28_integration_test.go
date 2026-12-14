//go:build integration && failpoints

package testcluster

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hyperspike/gitdb/internal/failpoint"
)

// F28 (design §12): a drain that exceeds drain_timeout cuts what is left, and each cut
// connection is handled as F26: the client sees an error, the push either landed or didn't, and
// a retry through another router finishes the job. Router r1 is stopped holding a clone whose
// client stalls and a push held before promote (it must not land); r2 is stopped holding a push
// held after its commit (it must land, though the client never hears so).
func TestF28DrainTimeoutCuts(t *testing.T) {
	const delay, timeout = time.Second, 3 * time.Second
	env := append(append([]string{}, sweepEnv...),
		"GITDB_DRAIN_DELAY="+delay.String(), "GITDB_DRAIN_TIMEOUT="+timeout.String())
	c := New(t, Options{Nodes: 3, Routers: 3, Reconciler: true, Env: env})
	g, u1, src := pushSetup(t, c)
	via := func(i int) string {
		return strings.Replace(u1, strings.TrimPrefix(c.GitURL(0), "http://"), strings.TrimPrefix(c.GitURL(i), "http://"), 1)
	}
	g.run(src, "push", "-q", u1, "main")
	base := strings.TrimSpace(g.run(src, "rev-parse", "HEAD"))

	// stop drains router i and checks it waited out drain_timeout, then cut, rather than
	// hanging on its stalled connections or leaving early.
	stop := func(i int) {
		t.Helper()
		start := time.Now()
		select {
		case err := <-c.StopRouter(i):
			if err != nil {
				t.Fatalf("router %d stopped with %v", i, err)
			}
		case <-time.After(delay + timeout + 10*time.Second):
			t.Fatalf("router %d still running past drain_delay + drain_timeout", i)
		}
		if d := time.Since(start); d < delay+timeout-200*time.Millisecond {
			t.Fatalf("router %d stopped after %v, before drain_timeout cut anything", i, d)
		}
	}
	// pushing starts a push of want in the background; its output arrives on the channel.
	pushing := func(u string) <-chan string {
		out := make(chan string, 1)
		go func() {
			o, err := g.try(src, "push", "--porcelain", u, "main")
			out <- fmt.Sprintf("%s\nerr: %v", o, err)
		}()
		return out
	}
	notReported := func(out string) {
		t.Helper()
		for l := range strings.SplitSeq(out, "\n") {
			if strings.HasPrefix(l, " \trefs/heads/main") || strings.HasPrefix(l, "*\trefs/heads/main") {
				t.Fatalf("git reported a push cut by drain_timeout as done:\n%s", out)
			}
		}
	}

	// r1: a clone whose client stops sending (its upload-pack body never ends), and a push
	// held before promote. The clone is written by hand: Go's HTTP client reports nothing
	// until it has finished sending the body, which this one never does.
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	req, err := http.NewRequest(http.MethodPost, u1+"/git-upload-pack", pr) //nolint:noctx // written by hand
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	if pass, ok := req.URL.User.Password(); ok {
		req.SetBasicAuth(req.URL.User.Username(), pass)
	}
	conn, err := net.Dial("tcp", req.URL.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	go func() { _ = req.Write(conn) }() // blocks on the pipe after the first line
	clone := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(conn) // until the router closes or resets the connection
		clone <- b
	}()
	if _, err := fmt.Fprintf(pw, "%04xwant %s\n", 4+len("want \n")+len(base), base); err != nil {
		t.Fatal(err)
	}

	lost := g.commit(src, "a", "2")
	c.Failpoints(rule(t, "r1", failpoint.RouterBeforePromote, "hang"))
	out := pushing(u1)
	eventually(t, "the push to reach promote", func() bool { return txnStates(t, c)["preparing"] > 0 })
	select {
	case b := <-clone:
		t.Fatalf("the stalled clone ended before the drain:\n%q", b)
	default:
	}
	stop(0)
	select {
	case b := <-clone:
		if strings.Contains(string(b), "PACK") {
			t.Fatalf("the stalled clone got its pack: drain_timeout didn't cut it:\n%q", b)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stalled clone is still open after its router stopped")
	}
	notReported(<-out)
	if got := pgRefs(t, c)["refs/heads/main"]; got != base {
		t.Fatalf("main = %s after a push cut before promote, want %s", got, base)
	}
	tick(t, c, time.Second, "r1's txn aborted and its quarantines swept", func() bool {
		s := txnStates(t, c)
		return s["preparing"] == 0 && s["promoted"] == 0 && len(incomingDirs(t, c, true)) == 0
	})
	g.run(src, "push", "-q", via(2), "main") // the client's retry
	if got := pgRefs(t, c)["refs/heads/main"]; got != lost {
		t.Fatalf("main = %s after the retry, want %s", got, lost)
	}

	// r2: a push held after its commit. It is durable; the client is cut before the report, so
	// it retries, and the retry finds nothing to do.
	landed := g.commit(src, "a", "3")
	c.Failpoints(rule(t, "r2", failpoint.RouterAfterCommit, "hang"))
	out = pushing(via(1))
	eventually(t, "the push to commit", func() bool { return pgRefs(t, c)["refs/heads/main"] == landed })
	stop(1)
	notReported(<-out)
	if o := g.run(src, "push", "--porcelain", via(2), "main"); !strings.Contains(o, "=\trefs/heads/main") {
		t.Fatalf("the retry of a push that landed:\n%s", o)
	}
	gen := generation(t, c)
	for _, n := range c.Nodes() {
		tick(t, c, 200*time.Millisecond, fmt.Sprintf("%s to apply the cut push", n), func() bool { return applied(t, c, n) == gen })
	}
}
