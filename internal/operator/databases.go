package operator

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgpassfile"
	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/hyperspike/gitdb/internal/operator/api/v1alpha1"
	"github.com/hyperspike/gitdb/internal/store"
)

// OperatorLogin is the operator's own PostgreSQL role (migration 0022).
const OperatorLogin = "gitdb_operator"

// Keys of an operator login Secret (NodeSet spec.postgres.operatorLogin).
const (
	KeyCert     = "tls.crt"
	KeyKey      = "tls.key"
	KeyCA       = "ca.crt"
	KeyPassword = "password"
	KeyPassfile = "pgpass"
)

// ErrNoCredentials is returned for a NodeSet with no spec.postgres.operatorLogin when the
// operator has no pg.dsn of its own.
var ErrNoCredentials = errors.New("spec.postgres.operatorLogin is unset and the operator has no pg.dsn of its own")

// DBSource gives each NodeSet the connection to its GitDB cluster's PostgreSQL.
type DBSource interface {
	For(ctx context.Context, ns *v1alpha1.NodeSet) (DB, error)
	// Forget closes a deleted NodeSet's connection.
	Forget(key types.NamespacedName)
}

// Databases is the DBSource gitdb-operator runs with. A NodeSet with spec.postgres.operatorLogin
// gets a pool of its own, logged in with that Secret's credentials, and reopened whenever the
// Secret or the set's PostgreSQL settings change (a renewed certificate, a new host). One
// without uses Default, the operator's own pg.dsn: a Helm install's operator, which runs one
// GitDB cluster.
type Databases struct {
	// Reader reads Secrets straight from the API server: the operator may get a Secret it is
	// pointed at, but doesn't list or watch them, so no Secret is cached.
	Reader client.Reader
	// Default is the pool for NodeSets without an operator login; nil if there is none.
	Default DB
	// Open connects a pool; nil uses store.OpenConfig and checks the schema.
	Open func(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error)
	// Log gets the schema checks' warnings; nil is slog.Default().
	Log *slog.Logger

	mu    sync.Mutex
	pools map[types.NamespacedName]*setPool
}

type setPool struct {
	fingerprint string
	pool        *pgxpool.Pool
}

// For returns ns's connection, opening or reopening it as needed.
func (d *Databases) For(ctx context.Context, ns *v1alpha1.NodeSet) (DB, error) {
	login := ns.Spec.Postgres.OperatorLogin
	key := types.NamespacedName{Namespace: ns.Namespace, Name: ns.Name}
	if login == nil {
		d.Forget(key)
		if d.Default == nil {
			return nil, ErrNoCredentials
		}
		return d.Default, nil
	}
	secrets, err := d.secrets(ctx, ns)
	if err != nil {
		return nil, err
	}
	fp := fingerprint(ns.Spec.Postgres, secrets)
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, ok := d.pools[key]; ok {
		if p.fingerprint == fp {
			return store.OperatorStore{Pool: p.pool}, nil
		}
		p.pool.Close()
		delete(d.pools, key)
	}
	cfg, err := PoolConfig(ns.Spec.Postgres, secrets[0], secrets[1])
	if err != nil {
		return nil, err
	}
	open := d.Open
	if open == nil {
		open = d.openChecked
	}
	pool, err := open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if d.pools == nil {
		d.pools = map[types.NamespacedName]*setPool{}
	}
	d.pools[key] = &setPool{fingerprint: fp, pool: pool}
	return store.OperatorStore{Pool: pool}, nil
}

// Forget closes key's pool, if it has one.
func (d *Databases) Forget(key types.NamespacedName) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, ok := d.pools[key]; ok {
		p.pool.Close()
		delete(d.pools, key)
	}
}

// Close closes every pool but Default.
func (d *Databases) Close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, p := range d.pools {
		p.pool.Close()
		delete(d.pools, k)
	}
}

// secrets reads the login Secret and, when spec.postgres.rootCA names another, the CA's.
func (d *Databases) secrets(ctx context.Context, ns *v1alpha1.NodeSet) ([2]*corev1.Secret, error) {
	var out [2]*corev1.Secret
	get := func(name string) (*corev1.Secret, error) {
		var s corev1.Secret
		err := d.Reader.Get(ctx, types.NamespacedName{Namespace: ns.Namespace, Name: name}, &s)
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("%w: secret %s/%s not found", ErrLoginSecret, ns.Namespace, name)
		}
		return &s, err
	}
	var err error
	if out[0], err = get(ns.Spec.Postgres.OperatorLogin.SecretName); err != nil {
		return out, err
	}
	if ca := ns.Spec.Postgres.RootCA; ca != nil && ca.Name != out[0].Name {
		if out[1], err = get(ca.Name); err != nil {
			return out, err
		}
	} else {
		out[1] = out[0]
	}
	return out, nil
}

// ErrLoginSecret wraps what is wrong with a NodeSet's operator login Secret.
var ErrLoginSecret = errors.New("operator login")

func fingerprint(pg v1alpha1.PostgresSpec, secrets [2]*corev1.Secret) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", pg.Hosts, pg.Database, pg.Params)
	if pg.RootCA != nil {
		fmt.Fprintf(h, "%s\x00%s\x00", pg.RootCA.Name, pg.RootCA.Key)
	}
	fmt.Fprintf(h, "%s\x00", pg.OperatorLogin.User)
	for _, s := range secrets {
		keys := make([]string, 0, len(s.Data))
		for k := range s.Data {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "%s\x00%d\x00", k, len(s.Data[k]))
			h.Write(s.Data[k])
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PoolConfig is the pool config for an operator login: verify-full TLS against the CA (the
// rootCA Secret's key, else the login Secret's ca.crt), with the login's client certificate,
// password or passfile.
func PoolConfig(pg v1alpha1.PostgresSpec, login, caSecret *corev1.Secret) (*pgxpool.Config, error) {
	user := OperatorLogin
	if pg.OperatorLogin != nil && pg.OperatorLogin.User != "" {
		user = pg.OperatorLogin.User
	}
	q := url.Values{}
	if extra, err := url.ParseQuery(pg.Params); err == nil {
		q = extra
	}
	// TLS is always verify-full, whatever Params say: the operator's credentials must not go
	// to a server it hasn't checked.
	q.Set("sslmode", "verify-full")
	for _, k := range []string{"sslcert", "sslkey", "sslrootcert", "passfile", "password"} {
		q.Del(k)
	}
	if strings.Contains(pg.Hosts, ",") && q.Get("target_session_attrs") == "" {
		q.Set("target_session_attrs", "read-write")
	}
	dsn := (&url.URL{Scheme: "postgres", User: url.User(user), Host: pg.Hosts,
		Path: "/" + pg.Database, RawQuery: q.Encode()}).String()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("%w: postgres settings: %w", ErrLoginSecret, err)
	}

	caKey := KeyCA
	if pg.RootCA != nil {
		caKey = pg.RootCA.Key
	}
	caPEM := caSecret.Data[caKey]
	if len(caPEM) == 0 {
		return nil, fmt.Errorf("%w: secret %s has no %s, the CA to check PostgreSQL's certificate with", ErrLoginSecret, caSecret.Name, caKey)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("%w: secret %s: %s holds no PEM certificate", ErrLoginSecret, caSecret.Name, caKey)
	}
	var certs []tls.Certificate
	switch {
	case len(login.Data[KeyCert]) > 0:
		c, err := tls.X509KeyPair(login.Data[KeyCert], login.Data[KeyKey])
		if err != nil {
			return nil, fmt.Errorf("%w: secret %s: client certificate: %w", ErrLoginSecret, login.Name, err)
		}
		certs = []tls.Certificate{c}
	case len(login.Data[KeyPassword]) > 0:
		cfg.ConnConfig.Password = strings.TrimRight(string(login.Data[KeyPassword]), "\r\n")
	case len(login.Data[KeyPassfile]) > 0:
		pf, err := pgpassfile.ParsePassfile(strings.NewReader(string(login.Data[KeyPassfile])))
		if err != nil {
			return nil, fmt.Errorf("%w: secret %s: pgpass: %w", ErrLoginSecret, login.Name, err)
		}
		cfg.ConnConfig.Password = pf.FindPassword(cfg.ConnConfig.Host, strconv.Itoa(int(cfg.ConnConfig.Port)), cfg.ConnConfig.Database, user)
		if cfg.ConnConfig.Password == "" {
			return nil, fmt.Errorf("%w: secret %s: pgpass has no line for %s@%s:%d/%s", ErrLoginSecret, login.Name, user, cfg.ConnConfig.Host, cfg.ConnConfig.Port, cfg.ConnConfig.Database)
		}
	default:
		return nil, fmt.Errorf("%w: secret %s has none of %s and %s, %s or %s", ErrLoginSecret, login.Name, KeyCert, KeyKey, KeyPassword, KeyPassfile)
	}
	tcs := []*tls.Config{cfg.ConnConfig.TLSConfig}
	for _, fb := range cfg.ConnConfig.Fallbacks {
		tcs = append(tcs, fb.TLSConfig)
	}
	for _, tc := range tcs {
		if tc == nil {
			continue
		}
		// pgx set ServerName for each host; keep it, and check the chain against the CA.
		tc.RootCAs, tc.Certificates, tc.MinVersion = roots, certs, tls.VersionTLS12
	}
	return cfg, nil
}

// openChecked connects and checks the schema is one this operator knows.
func (d *Databases) openChecked(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error) {
	pool, err := store.OpenConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	if _, err := store.CheckSchema(ctx, pool, log); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
