package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	nodev1 "github.com/hyperspike/gitdb/internal/gen/gitdb/node/v1"
)

func TestLoggerStampsAndRedacts(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(LogOptions{Service: "gitdb-router", Instance: "r1", Out: &buf})
	ctx := WithRepoID(WithTxID(context.Background(), "tx-1"), 42)
	ctx = WithRepoID(ctx, 43) // replaces, doesn't duplicate

	key, refKey := "pa"+"th", "Re"+"f" // dynamic keys, which gitdblint can't see
	log.InfoContext(ctx, "push", key, "acme/secret-project", slog.Group("g", slog.String(refKey, "refs/heads/cve-fix")))

	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("%v: %s", err, buf.String())
	}
	if rec["service"] != "gitdb-router" || rec["instance"] != "r1" || rec["txid"] != "tx-1" || rec["repo_id"] != float64(43) {
		t.Errorf("missing stamps: %v", rec)
	}
	if strings.Contains(buf.String(), "secret-project") || strings.Contains(buf.String(), "cve-fix") {
		t.Errorf("path or ref reached the log: %s", buf.String())
	}
	if strings.Count(buf.String(), `"repo_id"`) != 1 {
		t.Errorf("repo_id duplicated: %s", buf.String())
	}
}

// M4.O3: access records go to their own stream, tagged log=access, stamped and redacted like
// any other record.
func TestAccessLogger(t *testing.T) {
	var buf bytes.Buffer
	log := NewAccessLogger("gitdb-router", "r1", &buf)
	key := "pa" + "th" // a dynamic key, which gitdblint can't see
	log.InfoContext(WithRepoID(context.Background(), 7), "read", "principal_id", 3, key, "acme/api")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("%v: %s", err, buf.String())
	}
	if rec["log"] != "access" || rec["service"] != "gitdb-router" || rec["repo_id"] != float64(7) || rec["principal_id"] != float64(3) {
		t.Errorf("record %v", rec)
	}
	if strings.Contains(buf.String(), "acme/api") {
		t.Errorf("path reached the access log: %s", buf.String())
	}
}

func TestLoggerLevel(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(LogOptions{Level: "warn", Format: "text", Out: &buf})
	log.Info("quiet")
	log.Warn("loud")
	if strings.Contains(buf.String(), "quiet") || !strings.Contains(buf.String(), "loud") {
		t.Errorf("level not applied: %q", buf.String())
	}
}

type stubControl struct {
	nodev1.UnimplementedControlServiceServer
}

func (stubControl) Apply(_ context.Context, r *nodev1.ApplyRequest) (*nodev1.ApplyResponse, error) {
	return &nodev1.ApplyResponse{AppliedGeneration: r.Generation}, nil
}

type stubBulk struct {
	nodev1.UnimplementedBulkServiceServer
}

func (stubBulk) Prepare(s grpc.ClientStreamingServer[nodev1.PrepareRequest, nodev1.PrepareResponse]) error {
	var n int64
	for {
		m, err := s.Recv()
		if err != nil {
			return s.SendAndClose(&nodev1.PrepareResponse{Size: n})
		}
		n += int64(len(m.GetChunk()))
	}
}

func TestRPCMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	srvM, cliM := NewRPCMetrics(reg, "server"), NewRPCMetrics(reg, "client")

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(srvM.ServerOptions()...)
	nodev1.RegisterControlServiceServer(srv, stubControl{})
	nodev1.RegisterBulkServiceServer(srv, stubBulk{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	opts := append(cliM.DialOptions(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	cc, err := grpc.NewClient("passthrough:///bufnet", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	ctx := context.Background()

	ctl := nodev1.NewControlServiceClient(cc)
	if _, err := ctl.Apply(ctx, &nodev1.ApplyRequest{RepoId: 1, Generation: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.Promote(ctx, &nodev1.PromoteRequest{}); err == nil {
		t.Fatal("Promote: want Unimplemented")
	}
	ps, err := nodev1.NewBulkServiceClient(cc).Prepare(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := ps.Send(&nodev1.PrepareRequest{Frame: &nodev1.PrepareRequest_Chunk{Chunk: make([]byte, 10)}}); err != nil {
			t.Fatal(err)
		}
	}
	if r, err := ps.CloseAndRecv(); err != nil || r.Size != 30 {
		t.Fatalf("Prepare: %v, %v", r, err)
	}
	srv.GracefulStop()

	for side, rm := range map[string]*RPCMetrics{"server": srvM, "client": cliM} {
		for _, c := range []struct{ method, class, code string }{
			{"Apply", ClassControl, "OK"},
			{"Promote", ClassControl, "Unimplemented"},
			{"Prepare", ClassBulk, "OK"},
		} {
			if got := testutil.ToFloat64(rm.calls.WithLabelValues(c.method, c.class, c.code)); got != 1 {
				t.Errorf("%s %s/%s/%s: %v calls, want 1", side, c.method, c.class, c.code, got)
			}
		}
	}
}

// Design §11.6: no metric label named path or ref, checked on everything registered.
func TestNoForbiddenMetricLabels(t *testing.T) {
	reg := NewRegistry()
	m := NewRPCMetrics(reg, "server")
	m.observe("/gitdb.node.v1.ControlService/Apply", testStart(), nil)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		for _, metric := range mf.GetMetric() {
			for _, l := range metric.GetLabel() {
				if forbiddenKeys[strings.ToLower(l.GetName())] {
					t.Errorf("%s has label %q (design §11.6)", mf.GetName(), l.GetName())
				}
			}
		}
	}
}

func TestPprofLoopbackOnly(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:6060", "[::1]:6060", "localhost:6060"} {
		if _, err := PprofServer(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{":6060", "0.0.0.0:6060", "10.0.0.1:6060"} {
		if _, err := PprofServer(addr); err == nil {
			t.Errorf("%s accepted; want loopback only", addr)
		}
	}
}

func TestInitTracingOffByDefault(t *testing.T) {
	shutdown, err := InitTracing(context.Background(), TraceOptions{Service: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func testStart() time.Time { return time.Now() }
