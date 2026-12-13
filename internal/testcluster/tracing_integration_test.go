//go:build integration

package testcluster

import (
	"bufio"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// M4.O3: a push is one trace from the router through every node to PostgreSQL. The router's
// phases are children of git.push, the nodes' RPC server spans join the same trace through
// the gRPC hop, and the commit's queries are spans under push.commit. No span carries the repo
// path or a ref name (design §11.6).
func TestPushTrace(t *testing.T) {
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp), sdktrace.WithSampler(sdktrace.AlwaysSample()))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev); _ = tp.Shutdown(tctx(t)) })

	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main:refs/heads/feature-secret-name")

	spans := exp.GetSpans()
	var root *tracetest.SpanStub
	for i := range spans {
		if spans[i].Name == "git.push" {
			root = &spans[i]
		}
	}
	if root == nil {
		t.Fatalf("no git.push span among %d", len(spans))
	}
	if root.Parent.IsValid() {
		t.Fatalf("git.push has a parent: %v", root.Parent)
	}
	tid := root.SpanContext.TraceID()
	byID := map[trace.SpanID]tracetest.SpanStub{}
	var inTrace []tracetest.SpanStub
	for _, s := range spans {
		if s.SpanContext.TraceID() == tid {
			byID[s.SpanContext.SpanID()] = s
			inTrace = append(inTrace, s)
		}
	}
	// under reports whether s descends from a span named name.
	under := func(s tracetest.SpanStub, name string) bool {
		for p, ok := byID[s.Parent.SpanID()]; ok; p, ok = byID[p.Parent.SpanID()] {
			if p.Name == name {
				return true
			}
		}
		return false
	}
	count := func(pred func(tracetest.SpanStub) bool) int {
		n := 0
		for _, s := range inTrace {
			if pred(s) {
				n++
			}
		}
		return n
	}
	for _, phase := range []string{"push.admit", "push.prepare", "push.hooks", "push.secret_verdict", "push.promote", "push.commit", "push.apply"} {
		if count(func(s tracetest.SpanStub) bool {
			return s.Name == phase && s.Parent.SpanID() == root.SpanContext.SpanID()
		}) != 1 {
			t.Errorf("want one %s span under git.push", phase)
		}
	}
	// Each of the three nodes serves Prepare and Promote under their phases; Apply goes to
	// the promoted replicas, at least one of which answers before the push returns.
	server := func(method, phase string) func(tracetest.SpanStub) bool {
		return func(s tracetest.SpanStub) bool {
			return s.SpanKind == trace.SpanKindServer && strings.HasSuffix(s.Name, "/"+method) && under(s, phase)
		}
	}
	if n := count(server("Prepare", "push.prepare")); n != 3 {
		t.Errorf("Prepare server spans under push.prepare = %d, want 3", n)
	}
	if n := count(server("Promote", "push.promote")); n != 3 {
		t.Errorf("Promote server spans under push.promote = %d, want 3", n)
	}
	if n := count(server("Apply", "push.apply")); n < 1 {
		t.Errorf("Apply server spans under push.apply = %d, want at least 1", n)
	}
	pg := func(phase string) func(tracetest.SpanStub) bool {
		return func(s tracetest.SpanStub) bool { return strings.HasPrefix(s.Name, "pg ") && under(s, phase) }
	}
	if count(pg("push.commit")) == 0 {
		t.Error("no PostgreSQL spans under push.commit")
	}
	if count(pg("push.admit")) == 0 {
		t.Error("no PostgreSQL spans under push.admit")
	}
	// The trace reaches the nodes' own PostgreSQL work: Apply reads the ref log.
	if count(func(s tracetest.SpanStub) bool { return strings.HasPrefix(s.Name, "pg ") && under(s, "push.apply") }) == 0 {
		t.Error("no node PostgreSQL spans under push.apply")
	}
	for _, s := range inTrace {
		for _, a := range s.Attributes {
			if v := a.Value.String(); strings.Contains(v, "acme/api") || strings.Contains(v, "feature-secret-name") {
				t.Errorf("span %s attribute %s carries a path or ref name: %q", s.Name, a.Key, v)
			}
		}
		for _, e := range s.Events {
			for _, a := range e.Attributes {
				if v := a.Value.String(); strings.Contains(v, "acme/api") || strings.Contains(v, "feature-secret-name") {
					t.Errorf("span %s event %s carries a path or ref name: %q", s.Name, e.Name, v)
				}
			}
		}
	}
}

// M4.O3: every read exchange leaves one access record with the principal, repo, replica,
// bytes and duration, over HTTP and SSH, and none names the repo path.
func TestReadAccessLog(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	reader := c.Token("rita", "acme", "read")
	var rita int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM principals WHERE name = 'rita'`).Scan(&rita); err != nil {
		t.Fatal(err)
	}
	g.run(t.TempDir(), "clone", "-q", c.RepoURL(0, "acme/api", reader), ".")

	type record struct {
		Log, Transport, Op, Node, Outcome, AuthMethod string
		Service                                       string   `json:"service"`
		RepoID                                        int64    `json:"repo_id"`
		PrincipalID                                   int64    `json:"principal_id"`
		BytesIn                                       int64    `json:"bytes_in"`
		BytesOut                                      int64    `json:"bytes_out"`
		Duration                                      *float64 `json:"duration_ms"`
		Generation                                    int64    `json:"generation"`
		ClientAddr                                    string   `json:"client_addr"`
	}
	parse := func() []record {
		var out []record
		sc := bufio.NewScanner(strings.NewReader(c.AccessLog()))
		for sc.Scan() {
			line := sc.Text()
			if strings.Contains(line, "acme/api") {
				t.Errorf("access record names the repo path: %s", line)
			}
			var r record
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("access record %q: %v", line, err)
			}
			r.AuthMethod = jsonField(t, line, "auth_method")
			out = append(out, r)
		}
		return out
	}
	var advertise, fetch int
	for _, r := range parse() {
		if r.PrincipalID != rita {
			continue // the push's own advertisement is alice's
		}
		if r.Log != "access" || r.Service != "gitdb-router" || r.Transport != "http" || r.RepoID != int64(repo) ||
			r.Node == "" || r.Outcome != "ok" || r.Duration == nil || r.Generation != 1 || r.AuthMethod != "token" ||
			r.ClientAddr != "127.0.0.1" {
			t.Errorf("bad record %+v", r)
		}
		switch r.Op {
		case "advertise":
			advertise++
		case "fetch":
			fetch++
			if r.BytesIn == 0 || r.BytesOut == 0 {
				t.Errorf("fetch record without bytes: %+v", r)
			}
		}
	}
	// A v2 HTTP clone: the capability advertisement, ls-refs and the fetch.
	if advertise != 1 || fetch < 2 {
		t.Fatalf("rita's records: %d advertise, %d fetch; log:\n%s", advertise, fetch, c.AccessLog())
	}

	// SSH: protocol v2 logs each command; v0 logs the one stateful exchange.
	needSSH(t)
	key := c.SSHKey("sam", "acme", "read", "")
	var sam int64
	if err := c.DB.Super.QueryRow(tctx(t), `SELECT id FROM principals WHERE name = 'sam'`).Scan(&sam); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"0", "2"} {
		g.ssh(key).run(t.TempDir(), "-c", "protocol.version="+v, "clone", "-q", c.SSHURL(0, "acme/api"), ".")
	}
	ops := map[string]int{}
	for _, r := range parse() {
		if r.PrincipalID != sam {
			continue
		}
		if r.Transport != "ssh" || r.RepoID != int64(repo) || r.Node == "" || r.Outcome != "ok" || r.BytesOut == 0 || r.ClientAddr != "127.0.0.1" {
			t.Errorf("bad SSH record %+v", r)
		}
		ops[r.Op]++
	}
	// v0: one stateful exchange (logged as fetch); v2: the advertisement plus ls-refs and fetch.
	if ops["advertise"] != 1 || ops["fetch"] < 3 {
		t.Fatalf("sam's records by op: %v; log:\n%s", ops, c.AccessLog())
	}
}

func jsonField(t *testing.T, line, key string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatal(err)
	}
	if v, ok := m[key]; ok {
		return fmt.Sprint(v)
	}
	return ""
}
