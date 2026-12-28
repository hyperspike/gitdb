// Package cli is the gitdb command line (M1.I3): a thin client for the routers' /api/v1. Its
// config lives in ~/.config/gitdb/config.yaml (server and token); GITDB_SERVER and GITDB_TOKEN
// override it.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"go.yaml.in/yaml/v3"
)

const usage = `usage: gitdb <command> [args]

  login [--server <url>] [--issuer <id>]      log in with the IdP (device flow); saves a session
  login --server <url> --token <token>        save the server and a token instead
  credential install                          make git use git-credential-gitdb for the server
  whoami
  org create <org> [--protection standard|restricted]
  org list
  org member list <org>
  org member add <org> <user>
  org member remove <org> <user>
  org leave <org>
  repo create <org>/<name> [--public]
  repo list <org>
  repo delete <org>/<name> [--now]           restorable for delete_grace (30d); --now purges at once
  repo deleted <org>                          deleted repos, with their ids
  repo restore <org> <repo-id> [--name <name>]   bring a deleted repo back (M6.D1)
  repo fork <org>/<name> [--to <org>] [--name <name>]   fork into a fork network sharing objects
  repo rename <org>/<name> <new-name> [--redirect 30d]   the old name redirects meanwhile (M5.M1)
  repo transfer <org>/<name> <to-org>[/<new-name>] [--expires 7d]   offer the repo to another org (M5.M1)
  transfer list <org>                         transfers from or to the org
  transfer accept <org> <repo-id>             accept an offer as an admin of the receiving org
  transfer cancel <org> <repo-id>             withdraw an offer, or decline it
  repo detach <org>/<name>                    give a fork its own copy and leave the network
  repo quorum <org>/<name> <n|default>        replicas a push waits for, above write_quorum (F14)
  repo protection set <org>/<name> <level>    raise, or ask to lower (a second admin confirms); alias: repo protect
  org protection-default set <org> <level>    the level new repos start at
  user create <login> [--site-admin]
  user get <login>
  service-account create <org> <name>
  service-account act-as <org> <name> on|off   (site admin; M5.A3)
  service-account site-admin <org> <name> on|off   (site admin)
  token create [--for <principal>] [--expires 90d] [--repo <id>]... [--max-role read|write|admin]
               [--ref-pattern <glob>]... [--description <text>]
  token revoke <id>
  ssh-key add <public-key-file|-> [--for <principal>] [--repo <id>]... [--max-role read|write|admin] [--description <text>]
  ssh-key list [--for <principal>]
  ssh-key remove <id>
  issuer add --ssh-ca <public-key-file> [--org <org>] [--principal-pattern <glob>]
  issuer add --oidc <issuer-url> --audience <aud> [--org <org>] [--login] [--user-tokens] [--auto-provision]
             [--jwks-url <url>] [--ca-file <pem-file|->]
  issuer list
  issuer set <id> [--jwks-url <url>] [--ca-file <pem-file|->]
                                              where an OIDC issuer's keys are fetched, and the CA
                                              that fetch trusts; an omitted one is cleared
  issuer remove <id>                          disable the issuer
  trust-policy add <org> --issuer <id> --service-account <name> --claim <name>=<value|glob>...
                   [--repo <id>]... [--max-role read|write|admin] [--ref-pattern <glob>]... [--description <text>]
  trust-policy list <org>
  trust-policy disable <org> <id>
  ssh-cert revoke --issuer <id> [--key-id <id>] [--serial <n>]
  grant add <org> --principal <name>|--team <team> --role read|write|admin [--repo <name>]
  grant remove <org> <id>
  ref-rule add <org>[/<repo>] --pattern <glob> [--allow-force] [--allow-delete] [--min-role write|admin] [--admin-bypass]
  ref-rule list <org>[/<repo>]
  ref-rule remove <org> <id>
  secret-bypass approve <org>/<name> [--note <text>] [--expires 24h]   one bypass on a restricted repo
  secret-finding list <org>[/<name>] [--state open|bypassed|blocked|...]
  secret-finding resolve <org> <id> [--as resolved|false_positive|used_in_tests|revoked]
  team create <org> <team> [--idp-group <group>]
  team list <org>
  team member add|remove <org> <team> <user>  (teams without --idp-group)
  identity link <user> --issuer <id> --subject <sub>
  identity unlink --issuer <id> --subject <sub>
`

// Env is what the CLI needs from its surroundings, so tests can run it in-process.
type Env struct {
	Stdout, Stderr io.Writer
	Stdin          io.Reader // for "-" arguments; nil reads nothing
	Getenv         func(string) string
	ConfigPath     string // default ~/.config/gitdb/config.yaml
	HTTP           *http.Client
	// Interactive tells whether a person can follow a login prompt; nil checks for /dev/tty.
	Interactive func() bool
}

// Config is the saved login.
type Config struct {
	Server string `yaml:"server"`
	Token  string `yaml:"token"`
	// ExpiresAt is a login session's end; zero for a token given with --token.
	ExpiresAt time.Time `yaml:"expires_at,omitempty"`
	// Issuer is the login issuer the session came from, for logging in again.
	Issuer int64 `yaml:"issuer,omitempty"`
}

// ErrUsage means the arguments were wrong; usage has been printed.
var ErrUsage = errors.New("usage")

// Main runs the CLI and returns the process exit code.
func Main(ctx context.Context, args []string, env Env) int {
	if err := Run(ctx, args, env); err != nil {
		if errors.Is(err, ErrUsage) || errors.Is(err, flag.ErrHelp) {
			_, _ = fmt.Fprint(env.Stderr, usage)
			return 2
		}
		_, _ = fmt.Fprintln(env.Stderr, "gitdb:", err)
		return 1
	}
	return 0
}

// Run runs one command.
func Run(ctx context.Context, args []string, env Env) error {
	if err := defaults(&env); err != nil {
		return err
	}
	if len(args) == 0 {
		return ErrUsage
	}
	c := &client{env: env}
	cmd := args[0]
	if len(args) > 1 && cmd != "login" && cmd != "whoami" {
		cmd += " " + args[1]
		args = args[2:]
	} else {
		args = args[1:]
	}
	threeWord := map[string]bool{"org member": true, "team member": true, "repo protection": true, "org protection-default": true}
	if threeWord[cmd] && len(args) > 0 {
		cmd += " " + args[0]
		args = args[1:]
	}
	switch cmd {
	case "login":
		return c.login(ctx, args)
	case "credential install":
		if len(args) != 0 {
			return ErrUsage
		}
		return c.credentialInstall(ctx)
	case "team create":
		fs := newFlags("team create")
		group := fs.String("idp-group", "", "take members from this IdP group at login")
		if err := parse(fs, args, 2); err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(fs.Arg(0))+"/teams",
			map[string]any{"name": fs.Arg(1), "idp_group": *group}))
	case "team list":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(args[0])+"/teams", nil))
	case "team member add", "team member remove":
		if len(args) != 3 {
			return ErrUsage
		}
		method := http.MethodPut
		if cmd == "team member remove" {
			method = http.MethodDelete
		}
		return c.print(c.call(ctx, method, "/api/v1/orgs/"+url.PathEscape(args[0])+"/teams/"+url.PathEscape(args[1])+
			"/members/"+url.PathEscape(args[2]), nil))
	case "identity link", "identity unlink":
		fs := newFlags(cmd)
		issuer := fs.Int64("issuer", 0, "login issuer id")
		subject := fs.String("subject", "", "the IdP's sub for the user")
		n := 1
		if cmd == "identity unlink" {
			n = 0
		}
		if err := parse(fs, args, n); err != nil || *issuer <= 0 || *subject == "" {
			return ErrUsage
		}
		if cmd == "identity unlink" {
			return c.print(c.call(ctx, http.MethodDelete, "/api/v1/identities", map[string]any{"issuer": *issuer, "subject": *subject}))
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/identities",
			map[string]any{"user": fs.Arg(0), "issuer": *issuer, "subject": *subject}))
	case "whoami":
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/whoami", nil))
	case "org create":
		fs := newFlags("org create")
		prot := fs.String("protection", "", "default protection level for new repos")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs", map[string]any{"name": fs.Arg(0), "default_protection_level": *prot}))
	case "org list":
		var orgs []struct {
			Name  string `json:"name"`
			Level string `json:"default_protection_level"`
		}
		if err := c.into(ctx, http.MethodGet, "/api/v1/orgs", nil, &orgs); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(env.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "ORG\tDEFAULT PROTECTION")
		for _, o := range orgs {
			_, _ = fmt.Fprintf(tw, "%s\t%s\n", o.Name, o.Level)
		}
		return tw.Flush()
	case "repo create":
		fs := newFlags("repo create")
		public := fs.Bool("public", false, "anyone may clone")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		org, name, err := splitRepo(fs.Arg(0))
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+org+"/repos", map[string]any{"name": name, "public_read": *public}))
	case "repo list":
		if len(args) != 1 {
			return ErrUsage
		}
		var repos []struct {
			Path       string `json:"path"`
			Public     bool   `json:"public_read"`
			Level      string `json:"protection_level"`
			Generation int64  `json:"generation"`
		}
		if err := c.into(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(args[0])+"/repos", nil, &repos); err != nil {
			return err
		}
		tw := tabwriter.NewWriter(env.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(tw, "REPO\tPUBLIC\tPROTECTION\tGENERATION")
		for _, r := range repos {
			_, _ = fmt.Fprintf(tw, "%s\t%v\t%s\t%d\n", r.Path, r.Public, r.Level, r.Generation)
		}
		return tw.Flush()
	case "repo delete":
		fs := newFlags("repo delete")
		now := fs.Bool("now", false, "purge the replicas at once instead of after delete_grace")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		org, name, err := splitRepo(fs.Arg(0))
		if err != nil {
			return err
		}
		q := ""
		if *now {
			q = "?now=true"
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/orgs/"+org+"/repos/"+name+q, nil))
	case "repo deleted":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(args[0])+"/deleted-repos", nil))
	case "repo restore":
		fs := newFlags("repo restore")
		name := fs.String("name", "", "restore under this name (default: the name it had)")
		if err := parse(fs, args, 2); err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(fs.Arg(0))+"/deleted-repos/"+url.PathEscape(fs.Arg(1))+"/restore",
			map[string]any{"name": *name}))
	case "repo protect", "repo protection set":
		if len(args) != 2 {
			return ErrUsage
		}
		org, name, err := splitRepo(args[0])
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPut, "/api/v1/orgs/"+org+"/repos/"+name+"/protection", map[string]any{"level": args[1]}))
	case "repo fork":
		fs := newFlags(cmd)
		to := fs.String("to", "", "the org to fork into (default: the same org)")
		name := fs.String("name", "", "the fork's name (default: the repo's)")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		org, repo, err := splitRepo(fs.Arg(0))
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+org+"/repos/"+repo+"/forks", map[string]any{"org": *to, "name": *name}))
	case "repo quorum":
		if len(args) != 2 {
			return ErrUsage
		}
		org, name, err := splitRepo(args[0])
		if err != nil {
			return err
		}
		q := 0
		if args[1] != "default" {
			if q, err = strconv.Atoi(args[1]); err != nil || q < 1 {
				return fmt.Errorf("%w: quorum %q: a number or default", ErrUsage, args[1])
			}
		}
		return c.print(c.call(ctx, http.MethodPut, "/api/v1/orgs/"+org+"/repos/"+name+"/write-quorum", map[string]any{"quorum": q}))
	case "repo rename":
		fs := newFlags("repo rename")
		redirect := fs.String("redirect", "30d", "how long the old name keeps working, e.g. 30d or 0")
		if err := parse(fs, args, 2); err != nil {
			return err
		}
		org, name, err := splitRepo(fs.Arg(0))
		if err != nil {
			return err
		}
		d, err := parseDays(*redirect)
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+org+"/repos/"+name+"/rename",
			map[string]any{"name": strings.TrimSuffix(fs.Arg(1), ".git"), "redirect_seconds": int64(d.Seconds())}))
	case "repo transfer":
		fs := newFlags("repo transfer")
		expires := fs.String("expires", "7d", "how long the receiving org has to accept")
		if err := parse(fs, args, 2); err != nil {
			return err
		}
		org, name, err := splitRepo(fs.Arg(0))
		if err != nil {
			return err
		}
		d, err := parseDays(*expires)
		if err != nil {
			return err
		}
		to, newName, _ := strings.Cut(fs.Arg(1), "/")
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+org+"/repos/"+name+"/transfer",
			map[string]any{"to_org": to, "name": strings.TrimSuffix(newName, ".git"), "expires_seconds": int64(d.Seconds())}))
	case "transfer list":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(args[0])+"/transfers", nil))
	case "transfer accept", "transfer cancel":
		if len(args) != 2 {
			return ErrUsage
		}
		path := "/api/v1/orgs/" + url.PathEscape(args[0]) + "/transfers/" + url.PathEscape(args[1])
		if cmd == "transfer accept" {
			return c.print(c.call(ctx, http.MethodPost, path+"/accept", nil))
		}
		return c.print(c.call(ctx, http.MethodDelete, path, nil))
	case "repo detach":
		if len(args) != 1 {
			return ErrUsage
		}
		org, name, err := splitRepo(args[0])
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+org+"/repos/"+name+"/detach", nil))
	case "org protection-default set":
		if len(args) != 2 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodPut, "/api/v1/orgs/"+url.PathEscape(args[0])+"/protection-default",
			map[string]any{"level": args[1]}))
	case "secret-bypass approve":
		fs := newFlags(cmd)
		note := fs.String("note", "", "why the bypass is approved")
		expires := fs.String("expires", "24h", "how long the approval is valid (at most 168h)")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		org, name, err := splitRepo(fs.Arg(0))
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+org+"/repos/"+name+"/bypass-approvals",
			map[string]any{"note": *note, "expires_in": *expires}))
	case "secret-finding list":
		fs := newFlags(cmd)
		state := fs.String("state", "", "only findings in this state, e.g. open")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		org, repo, _ := strings.Cut(fs.Arg(0), "/")
		q := url.Values{}
		if repo != "" {
			q.Set("repo", repo)
		}
		if *state != "" {
			q.Set("state", *state)
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(org)+"/secret-findings?"+q.Encode(), nil))
	case "secret-finding resolve":
		fs := newFlags(cmd)
		as := fs.String("as", "resolved", "resolved, false_positive, used_in_tests or revoked")
		if err := parse(fs, args, 2); err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(fs.Arg(0))+"/secret-findings/"+
			url.PathEscape(fs.Arg(1))+"/resolve", map[string]any{"state": *as}))
	case "user create":
		fs := newFlags("user create")
		admin := fs.Bool("site-admin", false, "make the user a site admin")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/users", map[string]any{"name": fs.Arg(0), "site_admin": *admin}))
	case "user get":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/users/"+url.PathEscape(args[0]), nil))
	case "service-account create":
		if len(args) != 2 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(args[0])+"/service-accounts", map[string]any{"name": args[1]}))
	case "service-account site-admin":
		if len(args) != 3 || (args[2] != "on" && args[2] != "off") {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodPut, "/api/v1/orgs/"+url.PathEscape(args[0])+"/service-accounts/"+
			url.PathEscape(args[1])+"/site-admin", map[string]any{"enabled": args[2] == "on"}))
	case "service-account act-as":
		if len(args) != 3 || (args[2] != "on" && args[2] != "off") {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodPut, "/api/v1/orgs/"+url.PathEscape(args[0])+"/service-accounts/"+
			url.PathEscape(args[1])+"/act-as", map[string]any{"enabled": args[2] == "on"}))
	case "token create":
		fs := newFlags("token create")
		forP := fs.String("for", "", "principal to create the token for (default: you)")
		expires := fs.String("expires", "90d", "lifetime, e.g. 30d or 12h")
		maxRole := fs.String("max-role", "", "cap the token's role")
		desc := fs.String("description", "", "what the token is for")
		var repos repoList
		var refs stringList
		fs.Var(&repos, "repo", "limit the token to this repo id (repeatable)")
		fs.Var(&refs, "ref-pattern", "limit pushes to refs matching this glob, e.g. refs/tags/v* (repeatable)")
		if err := parse(fs, args, 0); err != nil {
			return err
		}
		d, err := parseDays(*expires)
		if err != nil {
			return err
		}
		body := map[string]any{"principal": *forP, "expires_in": d.String(), "description": *desc}
		if *maxRole != "" || len(repos) > 0 || len(refs) > 0 {
			body["scope"] = map[string]any{"max_role": *maxRole, "repos": []int64(repos), "ref_patterns": []string(refs)}
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/tokens", body))
	case "token revoke":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/tokens/"+url.PathEscape(args[0]), nil))
	case "ssh-key add":
		fs := newFlags("ssh-key add")
		forP := fs.String("for", "", "principal to add the key for (default: you)")
		maxRole := fs.String("max-role", "", "cap the key's role")
		desc := fs.String("description", "", "what the key is for")
		var repos repoList
		fs.Var(&repos, "repo", "limit the key to this repo id (repeatable); one repo makes a deploy key")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		key, err := c.readFileArg(fs.Arg(0))
		if err != nil {
			return err
		}
		body := map[string]any{"principal": *forP, "public_key": key, "description": *desc}
		if *maxRole != "" || len(repos) > 0 {
			body["scope"] = map[string]any{"max_role": *maxRole, "repos": []int64(repos)}
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/ssh-keys", body))
	case "ssh-key list":
		fs := newFlags("ssh-key list")
		forP := fs.String("for", "", "whose keys (default: yours)")
		if err := parse(fs, args, 0); err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/ssh-keys?principal="+url.QueryEscape(*forP), nil))
	case "ssh-key remove":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/ssh-keys/"+url.PathEscape(args[0]), nil))
	case "issuer add":
		fs := newFlags("issuer add")
		caFile := fs.String("ssh-ca", "", "the SSH CA's public key file")
		oidc := fs.String("oidc", "", "the OIDC issuer URL (the tokens' iss)")
		aud := fs.String("audience", "", "oidc: the aud tokens must carry")
		login := fs.Bool("login", false, "oidc: use this issuer for gitdb login")
		provision := fs.Bool("auto-provision", false, "oidc: create users on their first login or user token")
		userTokens := fs.Bool("user-tokens", false, "oidc: the issuer's tokens authenticate the users their subjects are linked to (a forge)")
		org := fs.String("org", "", "trust the issuer for this org only (default: site-wide)")
		pattern := fs.String("principal-pattern", "", "glob the certified user names must match")
		jwksURL := fs.String("jwks-url", "", "oidc: fetch the keys here, not through the issuer's discovery document (an in-cluster address)")
		fetchCA := fs.String("ca-file", "", "oidc: the PEM CA bundle the key fetch trusts, in place of the system roots")
		if err := parse(fs, args, 0); err != nil {
			return err
		}
		if *oidc != "" {
			ca, err := c.optionalFileArg(*fetchCA)
			if err != nil {
				return err
			}
			return c.print(c.call(ctx, http.MethodPost, "/api/v1/issuers", map[string]any{"kind": "oidc", "issuer": *oidc,
				"audience": *aud, "org": *org, "login": *login, "auto_provision": *provision, "user_tokens": *userTokens,
				"jwks_url": *jwksURL, "ca_pem": ca}))
		}
		if *jwksURL != "" || *fetchCA != "" {
			return errors.New("--jwks-url and --ca-file are for an --oidc issuer")
		}
		if *caFile == "" {
			return ErrUsage
		}
		key, err := c.readFileArg(*caFile)
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/issuers",
			map[string]any{"kind": "ssh_ca", "public_key": key, "org": *org, "principal_pattern": *pattern}))
	case "issuer list":
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/issuers", nil))
	case "issuer set":
		fs := newFlags("issuer set")
		jwksURL := fs.String("jwks-url", "", "fetch the keys here, not through the issuer's discovery document")
		fetchCA := fs.String("ca-file", "", "the PEM CA bundle the key fetch trusts, in place of the system roots")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		ca, err := c.optionalFileArg(*fetchCA)
		if err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPatch, "/api/v1/issuers/"+url.PathEscape(fs.Arg(0)),
			map[string]any{"jwks_url": *jwksURL, "ca_pem": ca}))
	case "issuer remove":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/issuers/"+url.PathEscape(args[0]), nil))
	case "trust-policy add":
		fs := newFlags("trust-policy add")
		issuer := fs.Int64("issuer", 0, "the OIDC issuer's id")
		sa := fs.String("service-account", "", "the service account tokens map to")
		maxRole := fs.String("max-role", "", "cap the role")
		desc := fs.String("description", "", "what the policy is for")
		var claims, refs stringList
		var repos repoList
		fs.Var(&claims, "claim", "name=value; the value may be a glob (repeatable, all must match)")
		fs.Var(&repos, "repo", "limit to this repo id (repeatable)")
		fs.Var(&refs, "ref-pattern", "limit pushes to refs matching this glob (repeatable)")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		cm := map[string]string{}
		for _, kv := range claims {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return fmt.Errorf("bad --claim %q: want name=value", kv)
			}
			cm[k] = v
		}
		body := map[string]any{"issuer": *issuer, "service_account": *sa, "claims": cm, "description": *desc}
		if *maxRole != "" || len(repos) > 0 || len(refs) > 0 {
			body["scope"] = map[string]any{"max_role": *maxRole, "repos": []int64(repos), "ref_patterns": []string(refs)}
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(fs.Arg(0))+"/trust-policies", body))
	case "trust-policy list":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(args[0])+"/trust-policies", nil))
	case "trust-policy disable":
		if len(args) != 2 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/orgs/"+url.PathEscape(args[0])+"/trust-policies/"+url.PathEscape(args[1]), nil))
	case "ssh-cert revoke":
		fs := newFlags("ssh-cert revoke")
		issuer := fs.String("issuer", "", "the CA's issuer id")
		keyID := fs.String("key-id", "", "revoke certificates with this key ID")
		serial := fs.String("serial", "", "revoke certificates with this serial")
		if err := parse(fs, args, 0); err != nil {
			return err
		}
		if *issuer == "" || *keyID == "" && *serial == "" {
			return ErrUsage
		}
		body := map[string]any{}
		if *keyID != "" {
			body["key_id"] = *keyID
		}
		if *serial != "" {
			var n uint64
			if _, err := fmt.Sscan(*serial, &n); err != nil {
				return fmt.Errorf("bad serial %q", *serial)
			}
			body["serial"] = n
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/issuers/"+url.PathEscape(*issuer)+"/revocations", body))
	case "org member list":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(args[0])+"/members", nil))
	case "org member add", "org member remove":
		if len(args) != 2 {
			return ErrUsage
		}
		method := http.MethodPut
		if strings.HasSuffix(cmd, "remove") {
			method = http.MethodDelete
		}
		return c.print(c.call(ctx, method, "/api/v1/orgs/"+url.PathEscape(args[0])+"/members/"+url.PathEscape(args[1]), nil))
	case "org leave":
		if len(args) != 1 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/orgs/"+url.PathEscape(args[0])+"/membership", nil))
	case "grant add":
		fs := newFlags("grant add")
		principal := fs.String("principal", "", "user login or org/service-account")
		team := fs.String("team", "", "team name, instead of --principal")
		role := fs.String("role", "", "read, write or admin")
		repo := fs.String("repo", "", "repo name within the org (default: the whole org)")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(fs.Arg(0))+"/grants",
			map[string]any{"principal": *principal, "team": *team, "role": *role, "repo": *repo}))
	case "ref-rule add":
		fs := newFlags("ref-rule add")
		pattern := fs.String("pattern", "", "refs the rule covers, e.g. refs/heads/main or refs/tags/*")
		allowForce := fs.Bool("allow-force", false, "allow non-fast-forward updates")
		allowDelete := fs.Bool("allow-delete", false, "allow deleting matching refs")
		minRole := fs.String("min-role", "write", "role needed to push matching refs: write or admin")
		bypass := fs.Bool("admin-bypass", false, "repo admins may force-push and delete anyway")
		if err := parse(fs, args, 1); err != nil {
			return err
		}
		org, repo, _ := strings.Cut(fs.Arg(0), "/")
		return c.print(c.call(ctx, http.MethodPost, "/api/v1/orgs/"+url.PathEscape(org)+"/ref-rules", map[string]any{
			"repo": repo, "pattern": *pattern, "block_force": !*allowForce, "block_delete": !*allowDelete,
			"min_role": *minRole, "admin_bypass": *bypass}))
	case "ref-rule list":
		if len(args) != 1 {
			return ErrUsage
		}
		org, repo, _ := strings.Cut(args[0], "/")
		return c.print(c.call(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(org)+"/ref-rules?repo="+url.QueryEscape(repo), nil))
	case "ref-rule remove":
		if len(args) != 2 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/orgs/"+url.PathEscape(args[0])+"/ref-rules/"+url.PathEscape(args[1]), nil))
	case "grant remove":
		if len(args) != 2 {
			return ErrUsage
		}
		return c.print(c.call(ctx, http.MethodDelete, "/api/v1/orgs/"+url.PathEscape(args[0])+"/grants/"+url.PathEscape(args[1]), nil))
	}
	return ErrUsage
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parse lets flags and positionals mix ("repo create acme/x --public"): it moves every flag,
// with its value, ahead of the positionals before parsing.
func parse(fs *flag.FlagSet, args []string, positional int) error {
	var fl, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			fl = append(fl, a)
			name := strings.TrimLeft(a, "-")
			if !strings.Contains(name, "=") {
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							fl = append(fl, args[i+1])
							i++
						}
					}
				}
			}
			continue
		}
		pos = append(pos, a)
	}
	if err := fs.Parse(append(fl, pos...)); err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	if fs.NArg() != positional {
		return ErrUsage
	}
	return nil
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

type repoList []int64

func (r *repoList) String() string { return fmt.Sprint([]int64(*r)) }
func (r *repoList) Set(s string) error {
	var v int64
	if _, err := fmt.Sscan(s, &v); err != nil || v <= 0 {
		return fmt.Errorf("bad repo id %q", s)
	}
	*r = append(*r, v)
	return nil
}

func parseDays(s string) (time.Duration, error) {
	if d, ok := strings.CutSuffix(s, "d"); ok {
		var n int
		if _, err := fmt.Sscan(d, &n); err != nil || n <= 0 {
			return 0, fmt.Errorf("bad duration %q", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	return time.ParseDuration(s)
}

func splitRepo(s string) (org, name string, err error) {
	org, name, ok := strings.Cut(s, "/")
	if !ok || org == "" || name == "" || strings.Contains(name, "/") {
		return "", "", fmt.Errorf("want <org>/<name>, got %q", s)
	}
	return url.PathEscape(org), url.PathEscape(strings.TrimSuffix(name, ".git")), nil
}

type client struct{ env Env }

// saved reads the config file; a missing file is an empty config.
func (c *client) saved() (Config, error) {
	var cfg Config
	b, err := os.ReadFile(c.env.ConfigPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, err
	}
	if err == nil {
		if err := yaml.Unmarshal(b, &cfg); err != nil {
			return cfg, fmt.Errorf("%s: %w", c.env.ConfigPath, err)
		}
	}
	return cfg, nil
}

// config is the saved config with GITDB_SERVER and GITDB_TOKEN applied, for API calls.
func (c *client) config() (Config, error) {
	cfg, err := c.saved()
	if err != nil {
		return cfg, err
	}
	if v := c.env.Getenv("GITDB_SERVER"); v != "" {
		cfg.Server = v
	}
	if v := c.env.Getenv("GITDB_TOKEN"); v != "" {
		cfg.Token = v
	}
	if cfg.Server == "" || cfg.Token == "" {
		return cfg, errors.New("not logged in: run `gitdb login --server <url>`")
	}
	return cfg, nil
}

func (c *client) call(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	var out json.RawMessage
	err := c.into(ctx, method, path, body, &out)
	return out, err
}

func (c *client) into(ctx context.Context, method, path string, body, out any) error {
	cfg, err := c.config()
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.Server+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.env.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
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
	if resp.StatusCode == http.StatusNoContent || out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}

func (c *client) print(raw json.RawMessage, err error) error {
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		_, err := fmt.Fprintln(c.env.Stdout, "ok")
		return err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(c.env.Stdout, string(b))
	return err
}

// optionalFileArg is readFileArg, or "" for no file.
func (c *client) optionalFileArg(name string) (string, error) {
	if name == "" {
		return "", nil
	}
	return c.readFileArg(name)
}

// readFileArg reads a small file argument, or stdin for "-".
func (c *client) readFileArg(name string) (string, error) {
	var r io.Reader
	if name == "-" {
		if c.env.Stdin == nil {
			return "", errors.New("nothing on stdin")
		}
		r = c.env.Stdin
	} else {
		f, err := os.Open(name) // #nosec G304 -- the user names the file
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, 64<<10))
	return strings.TrimSpace(string(b)), err
}
