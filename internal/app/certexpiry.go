package app

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"maps"
	"os"

	"github.com/prometheus/client_golang/prometheus"
)

// certExpiry exports when each certificate file expires, read on every scrape so a rotated
// file shows at once (the cert-expiry alert, M4.O1). A file that can't be read or parsed
// reports 0, which the alert treats as expired.
type certExpiry struct {
	desc  *prometheus.Desc
	files map[string]string // cert role → file
}

func registerCertExpiry(reg prometheus.Registerer, files map[string]string) {
	for role, f := range files {
		if f == "" {
			delete(files, role)
		}
	}
	if len(files) == 0 {
		return
	}
	c := &certExpiry{files: files, desc: prometheus.NewDesc("gitdb_tls_cert_expiry_timestamp_seconds",
		"When the earliest-expiring certificate in each file stops being valid, by role (mtls, ca, https).", []string{"cert"}, nil)}
	err := reg.Register(c)
	var dup prometheus.AlreadyRegisteredError
	if errors.As(err, &dup) {
		if prev, ok := dup.ExistingCollector.(*certExpiry); ok {
			maps.Copy(prev.files, files) // the router's HTTPS certificate joins the common ones
		}
	}
}

func (c *certExpiry) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *certExpiry) Collect(ch chan<- prometheus.Metric) {
	for role, f := range c.files {
		ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, earliestExpiry(f), role)
	}
}

// earliestExpiry is the soonest NotAfter of the certificates in a PEM file, in Unix seconds.
func earliestExpiry(file string) float64 {
	b, err := os.ReadFile(file) // #nosec G304 -- the service's own configured certificate file
	if err != nil {
		return 0
	}
	var earliest float64
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			return 0
		}
		if t := float64(cert.NotAfter.Unix()); earliest == 0 || t < earliest {
			earliest = t
		}
	}
	return earliest
}

// tlsReloads counts reloads of TLS files by cert (mtls, https) and outcome (ok, error). A
// failed reload keeps the old certificate in use while the file on disk, and so the expiry
// metric, already shows the new one; GitDBTLSReloadFailing alerts on it (M4.X1).
func tlsReloads(reg prometheus.Registerer) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "gitdb_tls_reloads_total",
		Help: "Reloads of TLS certificate, key and CA files after they changed, by cert and outcome (ok, error).",
	}, []string{"cert", "outcome"})
	if err := reg.Register(c); err != nil {
		var dup prometheus.AlreadyRegisteredError
		if errors.As(err, &dup) {
			if prev, ok := dup.ExistingCollector.(*prometheus.CounterVec); ok {
				return prev
			}
		}
	}
	return c
}
