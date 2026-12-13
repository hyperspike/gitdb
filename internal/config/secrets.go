package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// CheckSecretFiles refuses secret files that other users can read (M4.X1). It checks every
// setting tagged secretfile (TLS and SSH keys, bucket credentials, KEK and token files) and
// the sslkey and passfile a PostgreSQL DSN names. A file must be a regular file (a symlink to
// one is fine, as Kubernetes mounts Secrets) with no permission bits for others: 0600 or 0400,
// or 0640/0440 for a group the service shares with whatever writes the file.
//
// The keys themselves come from the secret store (Vault/OpenBao agent, cert-manager, a
// Kubernetes Secret, systemd credentials) as files; no setting takes key material inline.
func CheckSecretFiles(cfg any) error {
	fs, err := fields(cfg)
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range fs {
		s, ok := f.v.Interface().(string)
		if !ok || s == "" {
			continue
		}
		switch {
		case f.secretFile == "one":
			errs = append(errs, checkSecretFile(f.key, s))
		case f.secretFile == "list":
			for p := range strings.SplitSeq(s, ",") {
				if p = strings.TrimSpace(p); p != "" {
					errs = append(errs, checkSecretFile(f.key, p))
				}
			}
		case f.key == "pg.dsn":
			for _, kv := range dsnFiles(s) {
				errs = append(errs, checkSecretFile("pg.dsn "+kv[0], kv[1]))
			}
		}
	}
	return errors.Join(errs...)
}

func checkSecretFile(key, path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s: %s is not a regular file", key, path)
	}
	if perm := fi.Mode().Perm(); perm&0o007 != 0 {
		return fmt.Errorf("%s: %s is accessible by others (mode %v); chmod o-rwx it, or set the Secret's defaultMode to 0440", key, path, perm)
	}
	return nil
}

// dsnFiles returns the secret files a DSN names: sslkey and passfile.
func dsnFiles(dsn string) [][2]string {
	var out [][2]string
	p := DSNParams(dsn)
	for _, k := range []string{"sslkey", "passfile"} {
		if v := p[k]; v != "" {
			out = append(out, [2]string{k, v})
		}
	}
	return out
}

// DSNParams returns a DSN's parameters, as URL query parameters or keyword/value pairs.
// Values with quoted spaces aren't supported, as file paths rarely need them; such a value is
// cut at the space rather than misread as another key.
func DSNParams(dsn string) map[string]string {
	out := map[string]string{}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return out
		}
		for k, vs := range u.Query() {
			if len(vs) > 0 {
				out[k] = vs[len(vs)-1]
			}
		}
		return out
	}
	for _, kv := range strings.Fields(dsn) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = strings.Trim(v, "'")
		}
	}
	return out
}

// DSNHasPassword reports whether a DSN carries a password inline, rather than through a
// client certificate or a passfile from the secret store.
func DSNHasPassword(dsn string) bool {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return false
		}
		if _, ok := u.User.Password(); ok {
			return true
		}
		return u.Query().Get("password") != ""
	}
	for _, kv := range strings.Fields(dsn) {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "password" && v != "" {
			return true
		}
	}
	return false
}
