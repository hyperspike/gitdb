package grpc

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"google.golang.org/grpc/credentials"
)

// TLSFiles names the PEM files of one service's mTLS identity (config.TLS).
type TLSFiles struct {
	CAFile, CertFile, KeyFile string
}

// Empty reports whether no TLS files are configured.
func (f TLSFiles) Empty() bool { return f.CAFile == "" && f.CertFile == "" && f.KeyFile == "" }

func (f TLSFiles) load() (*x509.CertPool, tls.Certificate, error) {
	ca, err := os.ReadFile(f.CAFile)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, tls.Certificate{}, fmt.Errorf("tls: no certificates in %s", f.CAFile)
	}
	cert, err := tls.LoadX509KeyPair(f.CertFile, f.KeyFile)
	if err != nil {
		return nil, tls.Certificate{}, err
	}
	return pool, cert, nil
}

// ServerTLS returns server credentials that require a client certificate signed by the CA
// (mTLS between services, design §10.2). TLS 1.3 only.
func ServerTLS(f TLSFiles) (credentials.TransportCredentials, error) {
	if f.Empty() {
		return nil, errors.New("tls: no files configured")
	}
	pool, cert, err := f.load()
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(&tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}), nil
}

// ClientTLS returns client credentials that present this service's certificate and verify the
// node's against the CA.
func ClientTLS(f TLSFiles) (credentials.TransportCredentials, error) {
	if f.Empty() {
		return nil, errors.New("tls: no files configured")
	}
	pool, cert, err := f.load()
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(&tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
	}), nil
}
