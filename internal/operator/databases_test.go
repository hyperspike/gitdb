package operator

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/hyperspike/gitdb/internal/operator/api/v1alpha1"
)

// testPKI is a CA and a client certificate it signed, in PEM.
func testPKI(t *testing.T) (ca, cert, key []byte) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: OperatorLogin},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	kb, _ := x509.MarshalECPrivateKey(k)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
}

func secret(name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNS}, Data: data}
}

func TestPoolConfig(t *testing.T) {
	ca, cert, key := testPKI(t)
	pg := v1alpha1.PostgresSpec{Hosts: "pg-a:5432,pg-b:5433", Database: "gitdb",
		Params:        "connect_timeout=5&sslmode=disable&sslcert=/etc/passwd",
		OperatorLogin: &v1alpha1.OperatorLogin{SecretName: "login"}}

	t.Run("certificate", func(t *testing.T) {
		s := secret("login", map[string][]byte{KeyCert: cert, KeyKey: key, KeyCA: ca})
		cfg, err := PoolConfig(pg, s, s)
		if err != nil {
			t.Fatal(err)
		}
		cc := cfg.ConnConfig
		if cc.User != OperatorLogin || cc.Database != "gitdb" || cc.ConnectTimeout != 5*time.Second {
			t.Errorf("user, database, timeout = %q, %q, %s", cc.User, cc.Database, cc.ConnectTimeout)
		}
		if len(cc.Fallbacks) != 1 || cc.ValidateConnect == nil {
			t.Errorf("fallbacks = %d, read-write check %v; want a second host, target_session_attrs=read-write", len(cc.Fallbacks), cc.ValidateConnect != nil)
		}
		// Params can't turn TLS off or point at files.
		for i, tc := range append([]*pgxpoolTLS{{cc.Host, cc.TLSConfig}}, fallbackTLS(cfg)...) {
			if tc.cfg == nil {
				t.Fatalf("host %d (%s): no TLS: sslmode=disable in params was honoured", i, tc.host)
			}
			if tc.cfg.ServerName != tc.host || tc.cfg.RootCAs == nil || len(tc.cfg.Certificates) != 1 || tc.cfg.InsecureSkipVerify {
				t.Errorf("host %d: server name %q (want %q), roots %v, certs %d, insecure %v", i,
					tc.cfg.ServerName, tc.host, tc.cfg.RootCAs != nil, len(tc.cfg.Certificates), tc.cfg.InsecureSkipVerify)
			}
		}
	})

	t.Run("password and a separate CA", func(t *testing.T) {
		p := pg
		p.RootCA = &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "pg-ca"}, Key: "root.pem"}
		p.OperatorLogin = &v1alpha1.OperatorLogin{SecretName: "login", User: "ops"}
		cfg, err := PoolConfig(p, secret("login", map[string][]byte{KeyPassword: []byte("s3cret\n")}),
			secret("pg-ca", map[string][]byte{"root.pem": ca}))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ConnConfig.Password != "s3cret" || cfg.ConnConfig.User != "ops" {
			t.Errorf("password, user = %q, %q", cfg.ConnConfig.Password, cfg.ConnConfig.User)
		}
	})

	t.Run("passfile", func(t *testing.T) {
		s := secret("login", map[string][]byte{KeyCA: ca,
			KeyPassfile: []byte("other:5432:*:*:nope\npg-a:5432:gitdb:gitdb_operator:from-pgpass\n")})
		cfg, err := PoolConfig(pg, s, s)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ConnConfig.Password != "from-pgpass" {
			t.Errorf("password = %q", cfg.ConnConfig.Password)
		}
	})

	for name, tc := range map[string]struct {
		data map[string][]byte
		want string
	}{
		"no CA":          {map[string][]byte{KeyPassword: []byte("x")}, "has no ca.crt"},
		"CA not PEM":     {map[string][]byte{KeyPassword: []byte("x"), KeyCA: []byte("junk")}, "no PEM certificate"},
		"no credentials": {map[string][]byte{KeyCA: ca}, "has none of"},
		"bad key pair":   {map[string][]byte{KeyCA: ca, KeyCert: cert, KeyKey: []byte("junk")}, "client certificate"},
		"pgpass no line": {map[string][]byte{KeyCA: ca, KeyPassfile: []byte("other:1:*:*:x\n")}, "pgpass has no line"},
	} {
		t.Run(name, func(t *testing.T) {
			s := secret("login", tc.data)
			_, err := PoolConfig(pg, s, s)
			if !errors.Is(err, ErrLoginSecret) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want ErrLoginSecret with %q", err, tc.want)
			}
		})
	}
}

type pgxpoolTLS struct {
	host string
	cfg  *tls.Config
}

func fallbackTLS(cfg *pgxpool.Config) []*pgxpoolTLS {
	var out []*pgxpoolTLS
	for _, fb := range cfg.ConnConfig.Fallbacks {
		out = append(out, &pgxpoolTLS{fb.Host, fb.TLSConfig})
	}
	return out
}

func TestDatabases(t *testing.T) {
	ca, cert, key := testPKI(t)
	ns := &v1alpha1.NodeSet{ObjectMeta: metav1.ObjectMeta{Name: "node", Namespace: testNS},
		Spec: v1alpha1.NodeSetSpec{Postgres: v1alpha1.PostgresSpec{Hosts: "pg:5432", Database: "gitdb",
			OperatorLogin: &v1alpha1.OperatorLogin{SecretName: "login"}}}}
	login := secret("login", map[string][]byte{KeyCert: cert, KeyKey: key, KeyCA: ca})
	c := fake.NewClientBuilder().WithObjects(login).Build()
	opened := 0
	d := &Databases{Reader: c, Open: func(ctx context.Context, cfg *pgxpool.Config) (*pgxpool.Pool, error) {
		opened++
		// A pool that never connects: pgxpool connects lazily.
		return pgxpool.NewWithConfig(ctx, cfg)
	}}
	defer d.Close()
	ctx := context.Background()

	if _, err := d.For(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if _, err := d.For(ctx, ns); err != nil || opened != 1 {
		t.Fatalf("second For: opened %d times, %v; want the same pool", opened, err)
	}
	// A renewed certificate reopens it.
	_, cert2, key2 := testPKI(t)
	login.Data[KeyCert], login.Data[KeyKey] = cert2, key2
	if err := c.Update(ctx, login); err != nil {
		t.Fatal(err)
	}
	if _, err := d.For(ctx, ns); err != nil {
		t.Fatal(err)
	}
	if opened != 2 {
		t.Errorf("after the Secret changed: opened %d times, want 2", opened)
	}
	// So does a new host.
	ns2 := ns.DeepCopy()
	ns2.Spec.Postgres.Hosts = "pg2:5432"
	login.Data[KeyCert], login.Data[KeyKey] = cert, key
	if err := c.Update(ctx, login); err != nil {
		t.Fatal(err)
	}
	if _, err := d.For(ctx, ns2); err != nil || opened != 3 {
		t.Errorf("after the host changed: opened %d times, %v; want 3", opened, err)
	}

	// A missing Secret.
	ns3 := ns.DeepCopy()
	ns3.Spec.Postgres.OperatorLogin.SecretName = "missing"
	if _, err := d.For(ctx, ns3); !errors.Is(err, ErrLoginSecret) {
		t.Errorf("missing secret: %v", err)
	}

	// No login: the operator's own pg.dsn, or ErrNoCredentials without one.
	bare := ns.DeepCopy()
	bare.Spec.Postgres.OperatorLogin = nil
	if _, err := d.For(ctx, bare); !errors.Is(err, ErrNoCredentials) {
		t.Errorf("no login, no default: %v", err)
	}
	if len(d.pools) != 0 {
		t.Errorf("a NodeSet that dropped its login keeps its pool")
	}
	fdb := newFakeDB()
	d.Default = fdb
	if db, err := d.For(ctx, bare); err != nil || db != DB(fdb) {
		t.Errorf("no login: got %v, %v; want the default", db, err)
	}
	d.Forget(types.NamespacedName{Namespace: testNS, Name: "node"})
}

// TestDatabaseUnreachable: with no way to reach PostgreSQL, the NodeSet says why, keeps what
// its status says about its nodes, creates nothing, and is looked at again at Resync.
func TestDatabaseUnreachable(t *testing.T) {
	h := newHarness(t)
	for range 3 {
		h.reconcile()
	}
	before := h.nodeSet().Status
	h.r.DBs = failingDB{ErrNoCredentials}
	res, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "node"}})
	if err != nil || res.RequeueAfter != h.r.Resync {
		t.Fatalf("result %+v, %v; want a requeue at Resync and no error", res, err)
	}
	st := h.nodeSet().Status
	c := findCondition(st.Conditions, v1alpha1.ConditionDatabaseReachable)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != v1alpha1.ReasonNoCredentials {
		t.Errorf("DatabaseReachable = %+v", c)
	}
	if st.ActiveNodes != before.ActiveNodes || len(st.Nodes) != len(before.Nodes) || st.NextSerial != before.NextSerial {
		t.Errorf("status lost what it knew: %+v, was %+v", st, before)
	}
	var pvcs corev1.PersistentVolumeClaimList
	if err := h.c.List(context.Background(), &pvcs, client.InNamespace(testNS)); err != nil || len(pvcs.Items) != 3 {
		t.Errorf("disks = %d, %v; want the 3 there were", len(pvcs.Items), err)
	}
}

type failingDB struct{ err error }

func (f failingDB) For(context.Context, *v1alpha1.NodeSet) (DB, error) { return nil, f.err }
func (failingDB) Forget(types.NamespacedName)                          {}

func findCondition(cs []metav1.Condition, typ string) *metav1.Condition {
	for i := range cs {
		if cs[i].Type == typ {
			return &cs[i]
		}
	}
	return nil
}
