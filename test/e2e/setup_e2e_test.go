//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/ssh"

	"github.com/hyperspike/gitdb/internal/auth"
)

// env is where the cluster is. The defaults are the compose cluster seen from the host
// (make dev); the e2e client containers set GITDB_E2E_* to the in-network names.
type env struct {
	URL     string // git and admin API base, https://host:port
	DSN     string // a PostgreSQL superuser, to mint the first admin token
	CA      string // PEM file trusted for URL
	Metrics string // router metrics endpoint, for the numbers
	Run     string // unique per run, so repeated runs don't collide
	Large   int64  // bytes in the large push
	Clients map[string]bool
	// Transports are https and ssh (M3.T1); SSH is the router's SSH address.
	Transports []string
	SSH        *sshEnv

	caPEM []byte
	http  *http.Client
	admin string // site-admin token
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func setup(t *testing.T) *env {
	t.Helper()
	e := &env{
		URL:     getenv("GITDB_E2E_URL", "https://127.0.0.1:8443"),
		DSN:     getenv("GITDB_E2E_DSN", "postgres://postgres:dev@127.0.0.1:5432,127.0.0.1:5433/gitdb?target_session_attrs=read-write"),
		CA:      getenv("GITDB_E2E_CA", "../../deploy/compose/certs/ca.pem"),
		Metrics: getenv("GITDB_E2E_METRICS", "http://127.0.0.1:19090/metrics"),
		Run:     getenv("GITDB_E2E_RUN", strconv.FormatInt(time.Now().UnixNano()%1e9, 36)),
		Clients: map[string]bool{},
	}
	e.Large, _ = strconv.ParseInt(getenv("GITDB_E2E_LARGE", strconv.Itoa(64<<20)), 10, 64)
	for c := range strings.SplitSeq(getenv("GITDB_E2E_CLIENTS", "git,go-git"), ",") {
		e.Clients[strings.TrimSpace(c)] = true
	}
	var err error
	if e.CA, err = filepath.Abs(e.CA); err != nil {
		t.Fatal(err)
	}
	if e.caPEM, err = os.ReadFile(e.CA); err != nil {
		t.Fatalf("CA: %v (run make dev, or set GITDB_E2E_CA)", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(e.caPEM)
	e.http = &http.Client{Timeout: time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	e.admin = mintAdmin(t, e.DSN, "e2e-admin-"+e.Run)
	for tr := range strings.SplitSeq(getenv("GITDB_E2E_TRANSPORTS", "https,ssh"), ",") {
		e.Transports = append(e.Transports, strings.TrimSpace(tr))
	}
	if slices.Contains(e.Transports, "ssh") {
		hostKeys := strings.Split(getenv("GITDB_E2E_SSH_HOSTKEYS",
			"../../deploy/compose/certs/ssh_host_ed25519_key.pub,../../deploy/compose/certs/ssh_host_ecdsa_key.pub"), ",")
		e.SSH = newSSHEnv(t, getenv("GITDB_E2E_SSH", "127.0.0.1:2222"), hostKeys)
	}
	return e
}

// mintAdmin makes a site admin with a token straight in PostgreSQL, as bootstrap does, but
// under its own name so it works on a cluster that is already bootstrapped.
func mintAdmin(t *testing.T, dsn, name string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("postgres: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	tok, lookup, err := auth.NewToken(auth.Personal)
	if err != nil {
		t.Fatal(err)
	}
	var pid int64
	if err := conn.QueryRow(ctx, `INSERT INTO principals (kind, name, is_site_admin) VALUES ('user', $1, true) RETURNING id`, name).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO credentials (principal_id, kind, lookup, expires_at, description)
		VALUES ($1, 'token', $2, now() + interval '1 day', 'e2e')`, pid, lookup); err != nil {
		t.Fatal(err)
	}
	return tok
}

// api calls the admin API as tok and decodes the JSON answer into out (may be nil).
func (e *env) api(t *testing.T, tok, method, path string, in, out any) {
	t.Helper()
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, e.URL+"/api/v1"+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		t.Fatalf("%s %s: %s\n%s", method, path, resp.Status, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s %s: %v\n%s", method, path, err, b)
		}
	}
}

// org is a fresh org with a writer and a reader, each with a token and, when SSH is on, an
// SSH key behind the aliases sshWriter and sshReader.
type org struct {
	name                 string
	writer, reader       string // tokens
	sshWriter, sshReader string // ssh_config aliases
	users                map[string]string
}

// url is path's URL on transport tr as who ("writer", "reader", or "" for anonymous, which SSH
// doesn't have: it returns "").
func (e *env) url(tr string, o org, path, who string) string {
	if tr == "ssh" {
		switch who {
		case "writer":
			return e.SSH.url(o.sshWriter, path)
		case "reader":
			return e.SSH.url(o.sshReader, path)
		}
		return ""
	}
	switch who {
	case "writer":
		return e.gitURL(path, o.writer)
	case "reader":
		return e.gitURL(path, o.reader)
	}
	return e.gitURL(path, "")
}

func (e *env) newOrg(t *testing.T, name string) org {
	t.Helper()
	o := org{name: name + "-" + e.Run, users: map[string]string{}}
	e.api(t, e.admin, "POST", "/orgs", map[string]any{"name": o.name}, nil)
	tok := func(who, role string) string {
		user := who + "-" + o.name
		o.users[who] = user
		e.api(t, e.admin, "POST", "/users", map[string]any{"name": user}, nil)
		e.api(t, e.admin, "POST", "/orgs/"+o.name+"/grants", map[string]any{"principal": user, "role": role}, nil)
		var r struct{ Token string }
		e.api(t, e.admin, "POST", "/tokens", map[string]any{"principal": user, "expires_in": "24h"}, &r)
		return r.Token
	}
	o.writer, o.reader = tok("writer", "write"), tok("reader", "read")
	if e.SSH != nil {
		key := func(who string) string {
			user := o.users[who]
			file, signer := e.SSH.newKey(t, user)
			e.api(t, e.admin, "POST", "/ssh-keys", map[string]any{"principal": user,
				"public_key": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))}, nil)
			e.SSH.alias(t, user, file, "")
			return user
		}
		o.sshWriter, o.sshReader = key("writer"), key("reader")
	}
	return o
}

// repo creates a repo and returns its path, "org/name".
func (e *env) repo(t *testing.T, o org, name string, public bool) string {
	t.Helper()
	e.api(t, e.admin, "POST", "/orgs/"+o.name+"/repos", map[string]any{"name": name, "public_read": public}, nil)
	return o.name + "/" + name
}

// gitURL is the repo's URL, with tok as the password when tok isn't empty.
func (e *env) gitURL(path, tok string) string {
	u := e.URL + "/" + path + ".git"
	if tok != "" {
		u = strings.Replace(u, "://", fmt.Sprintf("://git:%s@", tok), 1)
	}
	return u
}
