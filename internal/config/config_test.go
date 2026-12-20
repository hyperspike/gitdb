package config

import (
	"bytes"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Rows of design §13 whose label isn't a list of `setting` names.
var (
	labelSettings = map[string][]string{
		"Replication factor / write quorum": {"replication_factor", "write_quorum"},
		"Max pack input size":               {"max_pack_input_size"},
		"Bulk chunk size":                   {"bulk_chunk_size"},
		"Bulk stream / connection window":   {"bulk_stream_window", "bulk_conn_window"},
	}
	// Facts about the deployment, not settings a service reads.
	notSettings = map[string]bool{
		"Git version on nodes": true,
		"Internal transport":   true,
		"Node listeners":       true,
		"Front-door balancing": true,
		"Disk encryption":      true,
		"Restore-test sample":  true,
	}
	backticked = regexp.MustCompile("`([a-z0-9_]+)`")
	paren      = regexp.MustCompile(`\([^)]*\)`)
	leadValue  = regexp.MustCompile(`^([\d,]+(?:\.\d+)?)\s*(ms|s|m|h|d|y|KiB|MiB|GiB|TiB)?\b`)
)

// designDefaults parses the settings table of design §13 into setting → default.
func designDefaults(t *testing.T) map[string]string {
	t.Helper()
	doc, err := os.ReadFile("../../docs/design.md")
	if err != nil {
		t.Fatal(err)
	}
	_, sec, ok := strings.Cut(string(doc), "\n## 13. Operational defaults\n")
	if !ok {
		t.Fatal("design.md has no §13")
	}
	sec, _, _ = strings.Cut(sec, "\n## ")
	out := map[string]string{}
	for _, line := range strings.Split(sec, "\n") {
		cells := strings.Split(strings.Trim(line, "|"), "|")
		if !strings.HasPrefix(line, "|") || len(cells) != 2 {
			continue
		}
		label, value := strings.TrimSpace(cells[0]), strings.TrimSpace(cells[1])
		if label == "Setting" || strings.HasPrefix(label, "---") || strings.Contains(label, "(v2)") || notSettings[label] {
			continue
		}
		names := labelSettings[label]
		if names == nil {
			for _, m := range backticked.FindAllStringSubmatch(label, -1) {
				names = append(names, m[1])
			}
		}
		if names == nil {
			t.Errorf("design §13 row %q: unknown label; map it in labelSettings or notSettings", label)
			continue
		}
		values := strings.Split(paren.ReplaceAllString(value, ""), " / ")
		if len(values) != len(names) {
			t.Errorf("design §13 row %q: %d names but %d values", label, len(names), len(values))
			continue
		}
		for i, n := range names {
			m := leadValue.FindStringSubmatch(strings.TrimSpace(values[i]))
			if m == nil {
				t.Errorf("design §13 %s: can't parse value %q", n, values[i])
				continue
			}
			out[n] = strings.TrimSpace(m[0])
		}
	}
	return out
}

func sameValue(a, b string) bool {
	a, b = strings.ReplaceAll(a, ",", ""), strings.ReplaceAll(b, ",", "")
	if a == b {
		return true
	}
	if da, err := ParseDuration(a); err == nil {
		db, err := ParseDuration(b)
		return err == nil && da == db
	}
	if sa, err := ParseSize(a); err == nil {
		sb, err := ParseSize(b)
		return err == nil && sa == sb
	}
	return false
}

// M0.2 done-when: the defaults match design §13, in both directions.
func TestDefaultsMatchDesign(t *testing.T) {
	design := designDefaults(t)
	for name, want := range design {
		got, ok := Defaults[name]
		switch {
		case !ok:
			t.Errorf("design §13 sets %s = %s, but config.Defaults has no entry", name, want)
		case !sameValue(got, want):
			t.Errorf("%s: config.Defaults = %q, design §13 = %q", name, got, want)
		}
	}
	for name := range Defaults {
		if _, ok := design[name]; !ok {
			t.Errorf("config.Defaults has %s, which design §13 doesn't list", name)
		}
	}
}

// Every default is used by at least one service, and every default parses.
func TestDefaultsAreUsed(t *testing.T) {
	used := map[string]bool{}
	for _, cfg := range []any{&Router{}, &Node{}, &Reconciler{}, &Operator{}} {
		fs, err := fields(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			if f.def != "" {
				if err := f.set(f.def); err != nil {
					t.Errorf("%T %s: default %q: %v", cfg, f.key, f.def, err)
				}
			}
		}
		for _, f := range fs {
			for name, d := range Defaults {
				if f.def == d && strings.HasSuffix(f.key, name) {
					used[name] = true
				}
			}
		}
	}
	for name := range Defaults {
		if !used[name] {
			t.Errorf("default %s is not used by any service", name)
		}
	}
}

func TestLoadOrder(t *testing.T) {
	files := map[string][]byte{"/etc/gitdb.yaml": []byte(`
pg:
  dsn: postgres://file
apply_timeout: 7s
read_wait: 3s
tee_buffer_budget: 2 GiB
`)}
	var c Router
	err := Load("gitdb-router", &c, Options{
		Args:     []string{"--config", "/etc/gitdb.yaml", "--read-wait", "4s"},
		Environ:  []string{"GITDB_APPLY_TIMEOUT=9s", "GITDB_READ_WAIT=8s", "UNRELATED=1"},
		ReadFile: func(p string) ([]byte, error) { return files[p], nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"default", c.HeartbeatTTL.D(), 30 * time.Second},
		{"file", c.PG.DSN, "postgres://file"},
		{"file size", c.TeeBufferBudget, Size(2 << 30)},
		{"env over file", c.ApplyTimeout.D(), 9 * time.Second},
		{"flag over env", c.ReadWait.D(), 4 * time.Second},
	}
	for _, ck := range checks {
		if ck.got != ck.want {
			t.Errorf("%s: got %v, want %v", ck.name, ck.got, ck.want)
		}
	}
}

// The single-node profile (M5.S1) sets replication_factor and write_quorum to 1, except where
// a file, the environment or a flag set them.
func TestProfile(t *testing.T) {
	load := func(args []string, env ...string) Router {
		t.Helper()
		var c Router
		err := Load("gitdb-router", &c, Options{Args: args, Environ: append([]string{"GITDB_PG_DSN=x"}, env...),
			ReadFile: func(string) ([]byte, error) { return []byte("write_quorum: 1\n"), nil }})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := load(nil, "GITDB_PROFILE=single-node"); c.ReplicationFactor != 1 || c.WriteQuorum != 1 {
		t.Fatalf("single-node: rf %d, quorum %d", c.ReplicationFactor, c.WriteQuorum)
	}
	if c := load(nil); c.ReplicationFactor != 3 || c.WriteQuorum != 2 {
		t.Fatalf("no profile: rf %d, quorum %d", c.ReplicationFactor, c.WriteQuorum)
	}
	if c := load([]string{"--profile=single-node", "--replication-factor=3"}); c.ReplicationFactor != 3 || c.WriteQuorum != 1 {
		t.Fatalf("flag over profile: rf %d, quorum %d", c.ReplicationFactor, c.WriteQuorum)
	}
	if c := load([]string{"--config=f"}, "GITDB_PROFILE=single-node", "GITDB_REPLICATION_FACTOR=3"); c.ReplicationFactor != 3 || c.WriteQuorum != 1 {
		t.Fatalf("file and env over profile: rf %d, quorum %d", c.ReplicationFactor, c.WriteQuorum)
	}
	var c Router
	if err := Load("gitdb-router", &c, Options{Environ: []string{"GITDB_PG_DSN=x", "GITDB_PROFILE=tiny"}}); err == nil || !strings.Contains(err.Error(), `unknown profile "tiny"`) {
		t.Fatalf("unknown profile: %v", err)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]struct {
		args, env []string
		file      string
		want      string
	}{
		"missing dsn":          {want: "pg.dsn is required"},
		"quorum above rf":      {env: []string{"GITDB_PG_DSN=x", "GITDB_WRITE_QUORUM=4"}, want: "write_quorum (4) must not exceed replication_factor (3)"},
		"replica over budget":  {env: []string{"GITDB_PG_DSN=x", "GITDB_TEE_REPLICA_BUFFER=2 GiB"}, want: "tee_replica_buffer (2 GiB) must not exceed tee_buffer_budget (1 GiB)"},
		"zero duration":        {args: []string{"--pg-dsn=x", "--apply-timeout=0s"}, want: "apply_timeout must be positive"},
		"bad duration":         {args: []string{"--pg-dsn=x", "--apply-timeout=soon"}, want: `invalid duration "soon"`},
		"unknown yaml key":     {args: []string{"--config=f"}, file: "pg: {dsn: x}\napply_timout: 1s\n", want: `unknown setting "apply_timout"`},
		"unknown flag":         {args: []string{"--nope"}, want: "flag provided but not defined"},
		"partial tls":          {env: []string{"GITDB_PG_DSN=x", "GITDB_TLS_CA_FILE=ca.pem"}, want: "must be set together"},
		"bad log level":        {env: []string{"GITDB_PG_DSN=x", "GITDB_LOG_LEVEL=loud"}, want: "log.level must be"},
		"sample ratio above 1": {env: []string{"GITDB_PG_DSN=x", "GITDB_TELEMETRY_TRACE_SAMPLE_RATIO=1.5"}, want: "trace_sample_ratio must be between 0 and 1"},
		"bad sample ratio":     {env: []string{"GITDB_PG_DSN=x", "GITDB_TELEMETRY_TRACE_SAMPLE_RATIO=most"}, want: `invalid number "most"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			var r Router
			err := Load("gitdb-router", &r, Options{Args: c.args, Environ: c.env,
				ReadFile: func(string) ([]byte, error) { return []byte(c.file), nil }})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestNodeRequiresIdentity(t *testing.T) {
	var n Node
	err := Load("gitdb-node", &n, Options{Environ: []string{"GITDB_PG_DSN=x"}})
	for _, want := range []string{"node_id is required", "data_dir is required"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
}

func TestPrintConfigRedactsSecrets(t *testing.T) {
	var out bytes.Buffer
	var c Router
	err := Load("gitdb-router", &c, Options{
		Args:    []string{"--print-config"},
		Environ: []string{"GITDB_PG_DSN=postgres://u:hunter2@db/gitdb", "GITDB_TLS_KEY_FILE=/k.pem"},
		Stdout:  &out,
	})
	if !errors.Is(err, ErrPrinted) {
		t.Fatalf("err = %v, want ErrPrinted", err)
	}
	s := out.String()
	if strings.Contains(s, "hunter2") || strings.Contains(s, "/k.pem") {
		t.Errorf("secret printed:\n%s", s)
	}
	for _, want := range []string{"pg.dsn = <redacted>", "tee_buffer_budget = 1 GiB", "token_max_ttl = 1y", "apply_timeout = 5s"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}
}

func TestParseRoundTrip(t *testing.T) {
	for _, s := range []string{"14d", "1y", "90d", "5s", "1h0m0s", "250ms"} {
		d, err := ParseDuration(s)
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := ParseDuration(d.String()); again != d {
			t.Errorf("%s: round trip %s -> %s", s, d, again)
		}
	}
	for _, s := range []string{"1 MiB", "8 MiB", "2 GiB", "1536", "3KiB"} {
		v, err := ParseSize(s)
		if err != nil {
			t.Fatal(err)
		}
		if again, _ := ParseSize(v.String()); again != v {
			t.Errorf("%s: round trip %s -> %s", s, v, again)
		}
	}
	if _, err := ParseSize("-1"); err == nil {
		t.Error("negative size accepted")
	}
}
