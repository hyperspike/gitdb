package store

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hyperspike/gitdb/internal/certs"
	"github.com/hyperspike/gitdb/internal/config"
)

// Open connects a pool. The DSN may list several hosts with target_session_attrs=read-write,
// so that after a Patroni failover new connections reach the new primary (M2).
func Open(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("store: parse dsn: %w", err)
	}
	if err := reloadRootCA(dsn, cfg); err != nil {
		return nil, err
	}
	return OpenConfig(ctx, cfg)
}

// OpenConfig connects a pool from a parsed config, for a caller that fills in credentials
// itself (gitdb-operator, from a NodeSet's Secret), and checks it with a ping.
func OpenConfig(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error) {
	cfg.ConnConfig.Tracer = queryTracer{}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: connect: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: ping: %w", err)
	}
	return pool, nil
}

// rootCACheckEvery is how often sslrootcert is checked for changes; tests shorten it.
var rootCACheckEvery = 5 * time.Second

// reloadRootCA makes a verify-full connection check the server against sslrootcert as the file
// is now, not as it was at startup, so the CA bundle rotates without a restart (M4.X1). pgx
// already reloads sslcert and sslkey on every connection.
func reloadRootCA(dsn string, cfg *pgxpool.Config) error {
	p := config.DSNParams(dsn)
	root := p["sslrootcert"]
	if root == "" {
		root = os.Getenv("PGSSLROOTCERT")
	}
	mode := p["sslmode"]
	if mode == "" {
		mode = os.Getenv("PGSSLMODE")
	}
	if root == "" || root == "system" || mode != "verify-full" {
		return nil
	}
	src, err := certs.Load(certs.Files{CAFile: root}, certs.Options{CheckEvery: rootCACheckEvery})
	if err != nil {
		return fmt.Errorf("store: sslrootcert: %w", err)
	}
	tcs := []*tls.Config{cfg.ConnConfig.TLSConfig}
	for _, fb := range cfg.ConnConfig.Fallbacks {
		tcs = append(tcs, fb.TLSConfig)
	}
	for _, tc := range tcs {
		if tc == nil || tc.RootCAs == nil {
			continue
		}
		// Edited in place: pgx keys its client certificate loader by this pointer.
		host := tc.ServerName
		tc.RootCAs = nil
		tc.InsecureSkipVerify = true // #nosec G402 -- VerifyConnection verifies chain and host
		tc.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return fmt.Errorf("store: %s sent no certificate", host)
			}
			inter := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: src.Pool(), Intermediates: inter, DNSName: host})
			return err
		}
	}
	return nil
}
