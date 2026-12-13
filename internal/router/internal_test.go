package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// PostgreSQL unreachable (a failover, F12) is 503 "retry"; anything else stays 500 (M4.G1).
func TestInternalErrorWording(t *testing.T) {
	r := &Router{cfg: Config{Log: slog.New(slog.DiscardHandler)}}
	for _, c := range []struct {
		err    error
		status int
		msg    string
	}{
		// internal/pgerr covers the PostgreSQL codes; router code stays off pgx (design §10.2).
		{fmt.Errorf("resolve: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, "retry"},
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, http.StatusServiceUnavailable, "retry"},
		{errors.New("a bug"), http.StatusInternalServerError, "internal error"},
	} {
		w := httptest.NewRecorder()
		r.internal(w, httptest.NewRequest(http.MethodGet, "/", nil), "resolve repo", c.err)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.msg) {
			t.Errorf("%v: %d %q, want %d containing %q", c.err, w.Code, w.Body.String(), c.status, c.msg)
		}
		if got := internalMsg(c.err); !strings.Contains(got, c.msg) {
			t.Errorf("ssh message for %v: %q", c.err, got)
		}
	}
}
