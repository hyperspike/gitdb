package telemetry

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
)

// RPC classes (design §10.2).
const (
	ClassControl = "control"
	ClassBulk    = "bulk"
)

// RPCClass returns the class of a gRPC method: bulk for BulkService, control for the rest.
func RPCClass(fullMethod string) string {
	if strings.HasPrefix(fullMethod, "/gitdb.node.v1.BulkService/") {
		return ClassBulk
	}
	return ClassControl
}

// RPCMetrics counts and times gRPC calls by method, class and status code. Splitting control
// from bulk is what lets the control-RPC p99 be compared with and without bulk traffic in
// flight, the main input to the transport criteria (design §10.2).
type RPCMetrics struct {
	calls   *prometheus.CounterVec
	latency *prometheus.HistogramVec
	// Server side only: bulk streams open now, and control-call latency split by whether
	// any were open when the call started (design §10.2's transport criterion).
	bulk    atomic.Int64
	control *prometheus.HistogramVec
}

// NewRPCMetrics registers the metrics for one side, "server" or "client".
func NewRPCMetrics(reg prometheus.Registerer, side string) *RPCMetrics {
	m := &RPCMetrics{
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "gitdb", Subsystem: "grpc_" + side, Name: "calls_total",
			Help: "gRPC calls by method, class and status code.",
		}, []string{"method", "class", "code"}),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "gitdb", Subsystem: "grpc_" + side, Name: "duration_seconds",
			Help:    "gRPC call duration by method and class. Streams are timed until they end.",
			Buckets: prometheus.ExponentialBucketsRange(0.0005, 60, 20),
		}, []string{"method", "class"}),
	}
	reg.MustRegister(m.calls, m.latency)
	if side == "server" {
		m.control = prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "gitdb", Subsystem: "grpc_server", Name: "control_duration_seconds",
			Help:    "Control-RPC duration by whether bulk streams were in flight on this server when it started (design §10.2).",
			Buckets: prometheus.ExponentialBucketsRange(0.0005, 60, 20),
		}, []string{"bulk_in_flight"})
		reg.MustRegister(m.control, prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: "gitdb", Subsystem: "grpc_server", Name: "bulk_streams",
			Help: "Bulk streams (Prepare, UploadPack, InternalFetch) open on this server.",
		}, func() float64 { return float64(m.bulk.Load()) }))
	}
	return m
}

// serverStart notes a server call starting: a bulk stream counts as in flight until done; a
// control call remembers whether any bulk stream was.
func (m *RPCMetrics) serverStart(fullMethod string) (done func(time.Time)) {
	if RPCClass(fullMethod) == ClassBulk {
		m.bulk.Add(1)
		return func(time.Time) { m.bulk.Add(-1) }
	}
	busy := "no"
	if m.bulk.Load() > 0 {
		busy = "yes"
	}
	return func(start time.Time) { m.control.WithLabelValues(busy).Observe(time.Since(start).Seconds()) }
}

func (m *RPCMetrics) observe(fullMethod string, start time.Time, err error) {
	class := RPCClass(fullMethod)
	method := fullMethod[strings.LastIndexByte(fullMethod, '/')+1:]
	m.calls.WithLabelValues(method, class, status.Code(err).String()).Inc()
	m.latency.WithLabelValues(method, class).Observe(time.Since(start).Seconds())
}

// ServerOptions returns the server options for metrics and trace propagation.
func (m *RPCMetrics) ServerOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.StatsHandler(otelgrpc.NewServerHandler()),
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			start, done := time.Now(), m.serverStart(info.FullMethod)
			resp, err := h(ctx, req)
			done(start)
			m.observe(info.FullMethod, start, err)
			return resp, err
		}),
		grpc.ChainStreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
			start, done := time.Now(), m.serverStart(info.FullMethod)
			err := h(srv, ss)
			done(start)
			m.observe(info.FullMethod, start, err)
			return err
		}),
	}
}

// DialOptions returns the client dial options for metrics and trace propagation.
func (m *RPCMetrics) DialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			start := time.Now()
			err := invoker(ctx, method, req, reply, cc, opts...)
			m.observe(method, start, err)
			return err
		}),
		grpc.WithChainStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			start := time.Now()
			cs, err := streamer(ctx, desc, cc, method, opts...)
			if err != nil {
				m.observe(method, start, err)
				return nil, err
			}
			return &observedStream{ClientStream: cs, serverStreams: desc.ServerStreams, done: func(err error) { m.observe(method, start, err) }}, nil
		}),
	}
}

// observedStream records a client stream once it ends. A client-streaming RPC (Prepare) ends
// with its single reply; a server or bidirectional stream ends when RecvMsg returns an error,
// io.EOF meaning success.
type observedStream struct {
	grpc.ClientStream
	serverStreams bool
	done          func(error)
	ended         bool
}

func (s *observedStream) RecvMsg(msg any) error {
	err := s.ClientStream.RecvMsg(msg)
	if s.ended {
		return err
	}
	switch {
	case errors.Is(err, io.EOF):
		s.ended = true
		s.done(nil)
	case err != nil:
		s.ended = true
		s.done(err)
	case !s.serverStreams:
		s.ended = true
		s.done(nil)
	}
	return err
}
