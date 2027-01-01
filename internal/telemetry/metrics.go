package telemetry

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewRegistry returns a Prometheus registry with the Go runtime and process collectors. Each
// service owns one registry; nothing registers on the global default. Metric labels carry ids
// only, never repo paths or ref names (design §11.6).
func NewRegistry() *prometheus.Registry {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return reg
}

// MetricsHandler serves reg, and any extra gatherers (a library's own registry, such as
// controller-runtime's), in the Prometheus exposition format.
func MetricsHandler(reg *prometheus.Registry, extra ...prometheus.Gatherer) http.Handler {
	if len(extra) == 0 {
		return promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg})
	}
	return promhttp.HandlerFor(append(prometheus.Gatherers{reg}, extra...), promhttp.HandlerOpts{Registry: reg})
}
