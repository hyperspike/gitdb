package telemetry

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"go.yaml.in/yaml/v3"
)

var metricRef = regexp.MustCompile(`gitdb_[a-z0-9_]+`)

// definedMetrics is every gitdb_ name in the services' Go source (as a string literal) plus
// the gRPC metrics, whose names are built from parts.
func definedMetrics(t *testing.T, root string) map[string]bool {
	t.Helper()
	names := map[string]bool{}
	lit := regexp.MustCompile(`"(gitdb_[a-z0-9_]+)"`)
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p) // #nosec G304,G122 -- the repo's own source, in a test
			if err != nil {
				return err
			}
			for _, m := range lit.FindAllSubmatch(b, -1) {
				names[string(m[1])] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	fq := regexp.MustCompile(`fqName: "([a-z0-9_]+)"`)
	for _, side := range []string{"server", "client", "peer"} {
		reg := prometheus.NewRegistry()
		m := NewRPCMetrics(reg, side)
		ch := make(chan *prometheus.Desc, 16)
		m.calls.Describe(ch)
		m.latency.Describe(ch)
		if m.control != nil {
			m.control.Describe(ch)
		}
		close(ch)
		for d := range ch {
			names[fq.FindStringSubmatch(d.String())[1]] = true
		}
		mfs, err := reg.Gather() // the gauge funcs
		if err != nil {
			t.Fatal(err)
		}
		for _, mf := range mfs {
			names[mf.GetName()] = true
		}
	}
	return names
}

// M4.O1: every metric the alerts and dashboards use exists, so a rename can't silently blind
// an alert. Histogram series (_bucket, _sum, _count) resolve to their histogram.
func TestMonitoringReferencesExist(t *testing.T) {
	root := filepath.Join("..", "..")
	defined := definedMetrics(t, root)
	check := func(where, expr string) {
		for _, ref := range metricRef.FindAllString(expr, -1) {
			base := ref
			for _, s := range []string{"_bucket", "_sum", "_count"} {
				if b, ok := strings.CutSuffix(ref, s); ok && defined[b] {
					base = b
				}
			}
			if !defined[base] {
				t.Errorf("%s: %s is not a metric any service defines", where, ref)
			}
		}
	}

	b, err := os.ReadFile(filepath.Join(root, "deploy", "monitoring", "alerts.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var rules struct {
		Groups []struct {
			Rules []struct {
				Alert, Expr string
				Annotations map[string]string
			}
		}
	}
	if err := yaml.Unmarshal(b, &rules); err != nil {
		t.Fatal(err)
	}
	alerts := 0
	for _, g := range rules.Groups {
		for _, r := range g.Rules {
			alerts++
			check(r.Alert, r.Expr)
			if !strings.HasPrefix(r.Annotations["runbook"], "docs/ops/runbooks.md#") {
				t.Errorf("%s: no runbook annotation", r.Alert)
			}
		}
	}
	if alerts < 15 {
		t.Errorf("only %d alerts parsed", alerts)
	}

	dash, err := filepath.Glob(filepath.Join(root, "deploy", "monitoring", "dashboards", "*.json"))
	if err != nil || len(dash) < 6 {
		t.Fatalf("dashboards: %v, %v", dash, err)
	}
	uids := map[string]bool{}
	for _, f := range dash {
		b, err := os.ReadFile(f) // #nosec G304 -- the repo's own dashboards
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			UID    string `json:"uid"`
			Panels []struct {
				Title   string `json:"title"`
				Targets []struct {
					Expr string `json:"expr"`
				} `json:"targets"`
			} `json:"panels"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if d.UID == "" || uids[d.UID] {
			t.Errorf("%s: uid %q missing or duplicated", f, d.UID)
		}
		uids[d.UID] = true
		for _, p := range d.Panels {
			for _, tg := range p.Targets {
				check(filepath.Base(f)+": "+p.Title, tg.Expr)
			}
		}
	}
}
