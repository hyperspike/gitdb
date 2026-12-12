//go:build failpoints

package failpoint

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func reset(t *testing.T) {
	Reset()
	t.Cleanup(Reset)
}

func TestInjectActions(t *testing.T) {
	reset(t)
	ctx := context.Background()
	if err := Inject(ctx, NodeHeartbeat); err != nil {
		t.Fatalf("no rule: %v", err)
	}

	must(t, Set(Rule{Name: NodeHeartbeat, Action: Action{Kind: Error, Msg: "boom"}}))
	if err := Inject(ctx, NodeHeartbeat); !errors.Is(err, ErrInjected) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error: %v", err)
	}

	must(t, Set(Rule{Name: NodeHeartbeat, Action: Action{Kind: Delay, Duration: 20 * time.Millisecond}}))
	start := time.Now()
	if err := Inject(ctx, NodeHeartbeat); err != nil || time.Since(start) < 20*time.Millisecond {
		t.Fatalf("delay: %v after %v", err, time.Since(start))
	}

	must(t, Set(Rule{Name: NodeHeartbeat, Action: Action{Kind: Hang}}))
	hctx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if err := Inject(hctx, NodeHeartbeat); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hang: %v", err)
	}

	must(t, Set(Rule{Name: NodeHeartbeat}))
	if err := Inject(ctx, NodeHeartbeat); err != nil {
		t.Fatalf("off: %v", err)
	}
}

func TestCrashHookAndScope(t *testing.T) {
	reset(t)
	var crashed []string
	SetCrashHook(func(scope, name string) { crashed = append(crashed, scope+":"+name) })
	t.Cleanup(func() { SetCrashHook(func(string, string) {}) })

	must(t, Set(Rule{Scope: "n2", Name: NodeControlRPC, Action: Action{Kind: Crash}}))
	if err := Inject(WithScope(context.Background(), "n1"), NodeControlRPC); err != nil {
		t.Fatalf("n1 hit n2's rule: %v", err)
	}
	if err := Inject(WithScope(context.Background(), "n2"), NodeControlRPC); !errors.Is(err, ErrCrashed) {
		t.Fatalf("n2: %v", err)
	}
	if len(crashed) != 1 || crashed[0] != "n2:"+NodeControlRPC {
		t.Fatalf("crash hook calls: %v", crashed)
	}
}

func TestNthHit(t *testing.T) {
	reset(t)
	must(t, Set(Rule{Name: NodeBulkRPC, Action: Action{Kind: Error, Msg: "third", Nth: 3}}))
	var fired []int
	for i := 1; i <= 5; i++ {
		if Inject(context.Background(), NodeBulkRPC) != nil {
			fired = append(fired, i)
		}
	}
	if len(fired) != 1 || fired[0] != 3 {
		t.Fatalf("fired on hits %v, want [3]", fired)
	}
}

func TestUnknownName(t *testing.T) {
	reset(t)
	if err := Set(Rule{Name: "node/typo", Action: Action{Kind: Crash}}); err == nil {
		t.Fatal("unknown name accepted")
	}
}

func TestHandler(t *testing.T) {
	reset(t)
	srv := httptest.NewServer(Handler())
	defer srv.Close()
	do := func(method, path, body string) int {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if c := do(http.MethodPut, "/"+NodeHeartbeat+"?scope=n1", "error(x)"); c != http.StatusNoContent {
		t.Fatalf("PUT: %d", c)
	}
	if err := Inject(WithScope(context.Background(), "n1"), NodeHeartbeat); err == nil {
		t.Fatal("PUT rule didn't fire")
	}
	if c := do(http.MethodPut, "/node/typo", "crash"); c != http.StatusBadRequest {
		t.Fatalf("PUT unknown: %d", c)
	}
	if c := do(http.MethodDelete, "/"+NodeHeartbeat+"?scope=n1", ""); c != http.StatusNoContent {
		t.Fatalf("DELETE: %d", c)
	}
	if err := Inject(WithScope(context.Background(), "n1"), NodeHeartbeat); err != nil {
		t.Fatalf("after DELETE: %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
