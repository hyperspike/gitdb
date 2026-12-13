package telemetry

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// TraceOptions configures InitTracing.
type TraceOptions struct {
	Service  string
	Instance string
	// Endpoint is the OTLP/gRPC collector (host:port). Empty disables tracing, the default.
	Endpoint string
	// Insecure sends spans without TLS, for a collector on localhost or in compose.
	Insecure bool
	// SampleRatio is the share of root traces kept. A span with a parent follows the
	// parent's decision, carried in the W3C traceparent, so a push the router samples is
	// sampled on every node it touches (M4.O3).
	SampleRatio float64
}

// Sampler is the sampler InitTracing installs: parent-based, with ratio for roots.
func Sampler(ratio float64) sdktrace.Sampler {
	return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
}

// InitTracing installs the global tracer provider and the W3C trace-context propagator, so
// trace context crosses the router→node gRPC hop. With no endpoint it installs only the
// propagator and tracing costs nothing. The returned function flushes and stops the exporter.
func InitTracing(ctx context.Context, o TraceOptions) (shutdown func(context.Context) error, err error) {
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{}, propagation.Baggage{}))
	if o.Endpoint == "" {
		return func(context.Context) error { return nil }, nil
	}
	opts := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(o.Endpoint)}
	if o.Insecure {
		opts = append(opts, otlptracegrpc.WithInsecure())
	}
	exp, err := otlptracegrpc.New(ctx, opts...)
	if err != nil {
		return nil, err
	}
	res := resource.NewSchemaless(
		attribute.String("service.name", o.Service),
		attribute.String("service.instance.id", o.Instance),
	)
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res),
		sdktrace.WithSampler(Sampler(o.SampleRatio)))
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// TraceID returns the id of ctx's trace when it is sampled, for joining a log record to its
// trace, or "".
func TraceID(ctx context.Context) string {
	if sc := trace.SpanContextFromContext(ctx); sc.IsSampled() {
		return sc.TraceID().String()
	}
	return ""
}
