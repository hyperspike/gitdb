//go:build integration

package testcluster

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Design §10.3's drain: on a stop, /readyz fails at once, the listeners keep accepting for
// drain_delay, then close, and a request already in flight still completes.
func TestRouterDrain(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Env: []string{"GITDB_DRAIN_DELAY=2s"}})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	tip := strings.TrimSpace(g.run(src, "rev-parse", "HEAD"))
	ready := strings.TrimSuffix(c.MetricsURLs()["router/0"], "/metrics") + "/readyz"
	status := func(url string) int {
		t.Helper()
		cl := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
		resp, err := cl.Get(url) //nolint:noctx // a local test listener
		if err != nil {
			return -1
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	eventually(t, "router ready", func() bool { return status(ready) == http.StatusOK })

	// An upload-pack request that is still sending its body when the drain starts.
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, u+"/git-upload-pack", pr) //nolint:noctx // ended by the pipe
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-git-upload-pack-request")
	type result struct {
		resp *http.Response
		body []byte
		err  error
	}
	res := make(chan result, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			res <- result{err: err}
			return
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		res <- result{resp: resp, body: b, err: err}
	}()
	if _, err := fmt.Fprintf(pw, "%04xwant %s\n", 4+len("want \n")+len(tip), tip); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the request reaches the handler

	stopped := c.StopRouter(0)
	eventually(t, "/readyz failing", func() bool { return status(ready) == http.StatusServiceUnavailable })
	// Within drain_delay the front door may still send new connections: they are served.
	if s := status(u + "/info/refs?service=git-upload-pack"); s != http.StatusOK {
		t.Fatalf("new connection during drain_delay: status %d", s)
	}
	pu, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the git listener closed after drain_delay", func() bool {
		conn, err := net.DialTimeout("tcp", pu.Host, time.Second)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	})

	// The request in flight still completes, and its connection is not kept alive.
	if _, err := io.WriteString(pw, "00000009done\n"); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	r := <-res
	if r.err != nil {
		t.Fatalf("request in flight: %v", r.err)
	}
	if r.resp.StatusCode != http.StatusOK || !bytes.Contains(r.body, []byte("PACK")) {
		t.Fatalf("request in flight: status %d, %d bytes", r.resp.StatusCode, len(r.body))
	}
	if !r.resp.Close {
		t.Error("the drained response didn't close its connection")
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("router stopped with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("router did not stop after its last request")
	}
}
