package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// login saves a server and credentials: a token given with --token, or a session from the
// OIDC device authorization grant (RFC 8628) against the server's login issuer (M3.O1).
func (c *client) login(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	server := fs.String("server", "", "router URL, e.g. https://git.example.com (default: the saved one)")
	token := fs.String("token", "", "personal access token, instead of logging in with the IdP")
	issuer := fs.Int64("issuer", 0, "login issuer id, when the server has more than one")
	scope := fs.String("scope", "openid profile email", "OIDC scopes to ask for")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		return ErrUsage
	}
	cfg, err := c.saved()
	if err != nil {
		return err
	}
	if *server != "" {
		cfg.Server = strings.TrimSuffix(*server, "/")
	}
	if cfg.Server == "" {
		return ErrUsage
	}
	if *token != "" {
		cfg.Token, cfg.ExpiresAt, cfg.Issuer = *token, time.Time{}, 0
	} else {
		if *issuer == 0 {
			*issuer = cfg.Issuer
		}
		s, err := c.deviceLogin(ctx, cfg.Server, *issuer, *scope)
		if err != nil {
			return err
		}
		cfg.Token, cfg.ExpiresAt, cfg.Issuer = s.Token, s.ExpiresAt, s.issuer
		_, _ = fmt.Fprintf(c.env.Stderr, "logged in as %s until %s\n", s.User, s.ExpiresAt.Local().Format(time.RFC1123))
	}
	if err := c.save(cfg); err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.env.Stdout, "saved %s\n", c.env.ConfigPath)
	return err
}

func (c *client) save(cfg Config) error {
	b, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.env.ConfigPath), 0o700); err != nil {
		return err
	}
	tmp := c.env.ConfigPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.env.ConfigPath)
}

type session struct {
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
	User      string    `json:"user"`
	issuer    int64
}

// deviceLogin runs the device authorization grant and exchanges the ID token for a session.
// Prompts go to Stderr, so it also works inside git-credential-gitdb.
func (c *client) deviceLogin(ctx context.Context, server string, issuerID int64, scope string) (session, error) {
	var issuers []struct {
		ID       int64  `json:"id"`
		Issuer   string `json:"issuer"`
		ClientID string `json:"client_id"`
	}
	if err := c.getJSON(ctx, server+"/api/v1/login", &issuers); err != nil {
		return session{}, fmt.Errorf("login issuers: %w", err)
	}
	var iss *struct {
		ID       int64  `json:"id"`
		Issuer   string `json:"issuer"`
		ClientID string `json:"client_id"`
	}
	for i := range issuers {
		if issuerID == 0 || issuers[i].ID == issuerID {
			if iss != nil {
				return session{}, errors.New("the server has several login issuers; pick one with --issuer")
			}
			iss = &issuers[i]
		}
	}
	if iss == nil {
		return session{}, errors.New("the server has no login issuer; ask an admin, or use --token")
	}
	var disc struct {
		Device string `json:"device_authorization_endpoint"`
		Token  string `json:"token_endpoint"`
	}
	if err := c.getJSON(ctx, strings.TrimSuffix(iss.Issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
		return session{}, fmt.Errorf("identity provider: %w", err)
	}
	if disc.Device == "" || disc.Token == "" {
		return session{}, fmt.Errorf("identity provider %s doesn't offer the device authorization grant", iss.Issuer)
	}
	var auth struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		Complete        string `json:"verification_uri_complete"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	if _, err := c.postForm(ctx, disc.Device, url.Values{"client_id": {iss.ClientID}, "scope": {scope}}, &auth); err != nil {
		return session{}, fmt.Errorf("device authorization: %w", err)
	}
	if auth.Complete != "" {
		_, _ = fmt.Fprintf(c.env.Stderr, "To log in, open %s\nand check the code is %s\n", auth.Complete, auth.UserCode)
	} else {
		_, _ = fmt.Fprintf(c.env.Stderr, "To log in, open %s\nand enter the code %s\n", auth.VerificationURI, auth.UserCode)
	}
	interval := 5 * time.Second // RFC 8628 §3.2's default
	if auth.Interval > 0 {
		interval = time.Duration(auth.Interval) * time.Second
	}
	deadline := time.Now().Add(time.Duration(max(auth.ExpiresIn, 60)) * time.Second)
	var idToken string
	for idToken == "" {
		if time.Now().After(deadline) {
			return session{}, errors.New("the login code expired; run gitdb login again")
		}
		select {
		case <-ctx.Done():
			return session{}, ctx.Err()
		case <-time.After(interval):
		}
		var tok struct {
			IDToken string `json:"id_token"`
			Error   string `json:"error"`
		}
		_, err := c.postForm(ctx, disc.Token, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
			"device_code": {auth.DeviceCode}, "client_id": {iss.ClientID}}, &tok)
		switch {
		case tok.Error == "authorization_pending":
		case tok.Error == "slow_down":
			interval += 5 * time.Second
		case tok.Error == "access_denied":
			return session{}, errors.New("login denied")
		case tok.Error == "expired_token":
			return session{}, errors.New("the login code expired; run gitdb login again")
		case tok.Error != "":
			return session{}, fmt.Errorf("identity provider: %s", tok.Error)
		case err != nil:
			return session{}, fmt.Errorf("identity provider: %w", err)
		case tok.IDToken == "":
			return session{}, errors.New("identity provider returned no ID token; is the openid scope allowed?")
		default:
			idToken = tok.IDToken
		}
	}
	var s session
	if err := c.unauthenticated(ctx, http.MethodPost, server+"/api/v1/sessions", map[string]string{"id_token": idToken}, &s); err != nil {
		return session{}, err
	}
	s.issuer = iss.ID
	return s, nil
}

func (c *client) getJSON(ctx context.Context, u string, out any) error {
	return c.unauthenticated(ctx, http.MethodGet, u, nil, out)
}

// unauthenticated calls a JSON endpoint without the saved token.
func (c *client) unauthenticated(ctx context.Context, method, u string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	return c.doJSON(req, out)
}

// postForm posts an OAuth form. An OAuth error body ({"error": ...}) is decoded into out too,
// so the caller can tell authorization_pending from a failure.
func (c *client) postForm(ctx context.Context, u string, form url.Values, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.env.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if jerr := json.Unmarshal(b, out); jerr != nil && resp.StatusCode < 300 {
		return resp.StatusCode, jerr
	}
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s", resp.Status)
	}
	return resp.StatusCode, nil
}

func (c *client) doJSON(req *http.Request, out any) error {
	resp, err := c.env.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			return fmt.Errorf("%s: %s", resp.Status, e.Error)
		}
		return fmt.Errorf("%s", resp.Status)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

// credentialInstall makes git ask git-credential-gitdb for the saved server's host.
func (c *client) credentialInstall(ctx context.Context) error {
	cfg, err := c.saved()
	if err != nil {
		return err
	}
	u, err := url.Parse(cfg.Server)
	if err != nil || cfg.Server == "" {
		return errors.New("no server saved; run gitdb login --server <url> first")
	}
	key := "credential." + u.Scheme + "://" + u.Host + ".helper"
	// An empty helper first resets the list, so a general helper (osxkeychain, store) doesn't
	// answer for GitDB with a stale token.
	for _, args := range [][]string{{"--replace-all", key, ""}, {"--add", key, "gitdb"}} {
		cmd := exec.CommandContext(ctx, "git", append([]string{"config", "--global"}, args...)...) //nolint:gosec // fixed git config arguments; the key is built from the saved server URL
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git config: %v: %s", err, out)
		}
	}
	_, err = fmt.Fprintf(c.env.Stdout, "git now asks git-credential-gitdb for %s://%s\n", u.Scheme, u.Host)
	return err
}

// CredentialMain is git-credential-gitdb (gitcredentials(7)). get answers with the saved
// token for the saved server's host, logging in again first when the session has expired and
// a terminal is attached. erase forgets an expired or rejected session; store does nothing:
// the session is already saved.
func CredentialMain(ctx context.Context, args []string, env Env) int {
	if err := credential(ctx, args, env); err != nil {
		_, _ = fmt.Fprintf(env.Stderr, "git-credential-gitdb: %v\n", err)
		return 1
	}
	return 0
}

func credential(ctx context.Context, args []string, env Env) error {
	if len(args) != 1 {
		return errors.New("usage: git-credential-gitdb get|store|erase")
	}
	if err := defaults(&env); err != nil {
		return err
	}
	if env.Stdin == nil {
		env.Stdin = strings.NewReader("")
	}
	attrs := map[string]string{}
	sc := bufio.NewScanner(env.Stdin)
	for sc.Scan() {
		if k, v, ok := strings.Cut(sc.Text(), "="); ok {
			attrs[k] = v
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	c := &client{env: env}
	cfg, err := c.saved()
	if err != nil {
		return err
	}
	u, err := url.Parse(cfg.Server)
	if err != nil || cfg.Server == "" || attrs["protocol"] != u.Scheme || attrs["host"] != u.Host {
		return nil // not ours: say nothing and let git ask the next helper
	}
	isSession := strings.HasPrefix(cfg.Token, "gdb_ses_")
	switch args[0] {
	case "get":
		live := cfg.Token != "" && (cfg.ExpiresAt.IsZero() || time.Until(cfg.ExpiresAt) > time.Minute)
		if !live && (isSession || cfg.Token == "") {
			if !env.Interactive() {
				return errors.New("the gitdb session has expired; run gitdb login")
			}
			s, err := c.deviceLogin(ctx, cfg.Server, cfg.Issuer, "openid profile email")
			if err != nil {
				return err
			}
			cfg.Token, cfg.ExpiresAt, cfg.Issuer = s.Token, s.ExpiresAt, s.issuer
			if err := c.save(cfg); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintf(env.Stdout, "username=gitdb\npassword=%s\n", cfg.Token)
		if err == nil && !cfg.ExpiresAt.IsZero() {
			_, err = fmt.Fprintf(env.Stdout, "password_expiry_utc=%d\n", cfg.ExpiresAt.Unix())
		}
		return err
	case "erase":
		if isSession && attrs["password"] == cfg.Token {
			cfg.Token, cfg.ExpiresAt = "", time.Time{}
			return c.save(cfg)
		}
		return nil
	case "store":
		return nil
	}
	return fmt.Errorf("unknown operation %q", args[0])
}

func defaults(env *Env) error {
	if env.Getenv == nil {
		env.Getenv = os.Getenv
	}
	if env.HTTP == nil {
		env.HTTP = &http.Client{Timeout: 60 * time.Second}
	}
	if env.Interactive == nil {
		env.Interactive = func() bool {
			// git runs helpers with stdin and stdout piped; a terminal on /dev/tty means a person
			// is there to follow the login prompt.
			f, err := os.Open("/dev/tty")
			if err != nil {
				return false
			}
			_ = f.Close()
			return true
		}
	}
	if env.ConfigPath == "" {
		if p := env.Getenv("GITDB_CONFIG"); p != "" {
			env.ConfigPath = p
			return nil
		}
		dir, err := os.UserConfigDir()
		if err != nil {
			return err
		}
		env.ConfigPath = filepath.Join(dir, "gitdb", "config.yaml")
	}
	return nil
}
