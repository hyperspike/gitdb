package config

import (
	"errors"
	"fmt"
	"slices"
)

// Validate checks cfg after loading: required settings present, durations and sizes positive,
// and the cross-field rules of design §5.1 and §13. All problems are reported together.
func Validate(cfg any) error {
	fs, err := fields(cfg)
	if err != nil {
		return err
	}
	var optional []string
	if o, ok := cfg.(interface{ OptionalKeys() []string }); ok {
		optional = o.OptionalKeys()
	}
	var errs []error
	for _, f := range fs {
		switch v := f.v.Interface().(type) {
		case Duration:
			if v <= 0 {
				errs = append(errs, fmt.Errorf("%s must be positive, got %s", f.key, v))
			}
		case Size:
			if v <= 0 {
				errs = append(errs, fmt.Errorf("%s must be positive, got %s", f.key, v))
			}
		case int:
			if f.def != "" && v <= 0 {
				errs = append(errs, fmt.Errorf("%s must be positive, got %d", f.key, v))
			}
		case float64:
			if v < 0 || v > 1 {
				errs = append(errs, fmt.Errorf("%s must be between 0 and 1, got %g", f.key, v))
			}
		case string:
			if f.required && v == "" && !slices.Contains(optional, f.key) {
				errs = append(errs, fmt.Errorf("%s is required (flag --%s or env %s)", f.key, f.flagName(), f.envName()))
			}
			if f.key == "log.level" && !slices.Contains([]string{"debug", "info", "warn", "error"}, v) {
				errs = append(errs, fmt.Errorf("log.level must be debug, info, warn or error, got %q", v))
			}
			if f.key == "log.format" && v != "json" && v != "text" {
				errs = append(errs, fmt.Errorf("log.format must be json or text, got %q", v))
			}
		}
	}
	errs = append(errs, crossChecks(cfg)...)
	return errors.Join(errs...)
}

func crossChecks(cfg any) []error {
	var errs []error
	quorum := func(q, rf int) {
		if q > rf {
			errs = append(errs, fmt.Errorf("write_quorum (%d) must not exceed replication_factor (%d)", q, rf))
		}
	}
	tls := func(t TLS) {
		set := 0
		for _, s := range []string{t.CAFile, t.CertFile, t.KeyFile} {
			if s != "" {
				set++
			}
		}
		if set != 0 && set != 3 {
			errs = append(errs, errors.New("tls.ca_file, tls.cert_file and tls.key_file must be set together"))
		}
	}
	switch c := cfg.(type) {
	case *Router:
		quorum(c.WriteQuorum, c.ReplicationFactor)
		tls(c.TLS)
		if c.TeeReplicaBuffer > c.TeeBufferBudget {
			errs = append(errs, fmt.Errorf("tee_replica_buffer (%s) must not exceed tee_buffer_budget (%s)", c.TeeReplicaBuffer, c.TeeBufferBudget))
		}
		if c.BulkChunkSize > c.TeeReplicaBuffer {
			errs = append(errs, fmt.Errorf("bulk_chunk_size (%s) must not exceed tee_replica_buffer (%s)", c.BulkChunkSize, c.TeeReplicaBuffer))
		}
		if c.BulkStreamWindow > c.BulkConnWindow {
			errs = append(errs, fmt.Errorf("bulk_stream_window (%s) must not exceed bulk_conn_window (%s)", c.BulkStreamWindow, c.BulkConnWindow))
		}
	case *Node:
		tls(c.TLS)
		if c.BulkStreamWindow > c.BulkConnWindow {
			errs = append(errs, fmt.Errorf("bulk_stream_window (%s) must not exceed bulk_conn_window (%s)", c.BulkStreamWindow, c.BulkConnWindow))
		}
	case *Reconciler:
		quorum(c.WriteQuorum, c.ReplicationFactor)
		tls(c.TLS)
		if c.HealAfter >= c.TxnTTL {
			errs = append(errs, fmt.Errorf("heal_after (%s) must be shorter than txn_ttl (%s)", c.HealAfter, c.TxnTTL))
		}
	}
	return errs
}
