//go:build integration

package testcluster

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil/promlint"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/hyperspike/gitdb/internal/reconciler"
	"github.com/hyperspike/gitdb/internal/store"
)

// The metrics design §13 names, and the alerts of M4.O1 need, by the service that exports
// them. Each must be present after a push, a backup and a status pass.
var requiredMetrics = map[string][]string{
	"router": {
		"gitdb_push_phase_seconds", "gitdb_pushes_total", "gitdb_read_freshness_violations_total",
		"gitdb_tee_buffer_bytes_in_use", "gitdb_tee_admissions_total", "gitdb_tee_admission_rejections_total",
		"gitdb_tee_admission_wait_seconds_total", "gitdb_grpc_client_duration_seconds",
	},
	"node": {
		"gitdb_node_quarantine_bytes", "gitdb_node_prepare_queue_depth", "gitdb_node_upload_packs_active",
		"gitdb_grpc_server_control_duration_seconds", "gitdb_grpc_server_bulk_streams", "gitdb_secret_scan_seconds",
		"gitdb_node_identity_violations_total",
	},
	"reconciler": {
		"gitdb_replicas_behind", "gitdb_replicas_behind_max_age_seconds", "gitdb_repos_below_quorum", "gitdb_repos_deleted_pending",
		"gitdb_maintenance_due_replicas", "gitdb_node_heartbeat_age_seconds", "gitdb_nodes",
		"gitdb_backup_oldest_unbacked_seconds", "gitdb_backup_overdue_repos", "gitdb_restore_tests_total",
		"gitdb_kek_errors_total", "gitdb_secret_findings", "gitdb_reconciler_loop_last_success_timestamp_seconds",
		"gitdb_reconciler_leader",
	},
}

// M4.O1: every service's metrics pass promlint, carry the gitdb_ prefix (beside the Go
// runtime's own), have no label that could hold a path or ref name (§11.6), and include what
// design §13 and the alerts need.
func TestMetricsLintAndPresence(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1, Reconciler: true, Backups: true, Env: reconcilerEnv})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	tick(t, c, 15*time.Second, "a backup and a status pass", func() bool {
		return c.count(t, `SELECT count(*) FROM backups WHERE repo_id = $1`, int64(repo)) == 1 &&
			bytes.Contains(fetchMetrics(t, c.MetricsURLs()["reconciler/0"]), []byte(`gitdb_nodes{state="active"} 3`))
	})
	for name, url := range c.MetricsURLs() {
		service, _, _ := strings.Cut(name, "/")
		body := fetchMetrics(t, url)
		problems, err := promlint.New(bytes.NewReader(body)).Lint()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, p := range problems {
			if strings.HasPrefix(p.Metric, "gitdb_") {
				t.Errorf("%s: %s: %s", name, p.Metric, p.Text)
			}
		}
		parser := expfmt.NewTextParser(model.LegacyValidation)
		families, err := parser.TextToMetricFamilies(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for fam, mf := range families {
			if !strings.HasPrefix(fam, "gitdb_") && !strings.HasPrefix(fam, "go_") && !strings.HasPrefix(fam, "process_") &&
				!strings.HasPrefix(fam, "promhttp_") {
				t.Errorf("%s: metric %s lacks the gitdb_ prefix", name, fam)
			}
			for _, m := range mf.GetMetric() {
				for _, l := range m.GetLabel() {
					if n := l.GetName(); n == "path" || n == "ref" || n == "repo" || n == "refname" {
						t.Errorf("%s: %s has a %q label; telemetry carries ids only (design §11.6)", name, fam, n)
					}
				}
			}
		}
		for _, want := range requiredMetrics[service] {
			if _, ok := families[want]; !ok && !slices.Contains(optionalUntilUsed, want) {
				t.Errorf("%s: missing %s", name, want)
			}
		}
	}
}

// Vectors with no children yet export nothing: these appear on first use.
var optionalUntilUsed = []string{
	"gitdb_read_freshness_violations_total", "gitdb_kek_errors_total", "gitdb_tee_admission_rejections_total",
	"gitdb_restore_tests_total", "gitdb_secret_scan_seconds",
	// The testcluster gives routers its own fault-injecting dialer, without the app's interceptors.
	"gitdb_grpc_client_duration_seconds",
}

func fetchMetrics(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url) //nolint:noctx,gosec // a test against a local listener
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// M4.O1: the status query behind the quorum, lag and heartbeat alerts.
func TestClusterStatus(t *testing.T) {
	c := New(t, Options{Nodes: 3, Routers: 1})
	g, u, src := pushSetup(t, c)
	g.run(src, "push", "-q", u, "main")
	repo := repoID(t, c)
	eventually(t, "every replica applied", func() bool {
		return c.count(t, `SELECT count(*) FROM replicas WHERE repo_id = $1 AND applied_generation = 1`, int64(repo)) == 3
	})
	st := store.ReconcilerStore{Pool: c.DB.Super}
	status := func() reconciler.ClusterStatus {
		t.Helper()
		s, err := st.ClusterStatus(tctx(t), 2, 30*time.Second, 7*24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := status()
	if s.BelowQuorum != 0 || s.BehindMaxAge != 0 || len(s.Nodes) != 3 || s.MaintenanceDue != 0 || s.Lost != 0 {
		t.Fatalf("healthy cluster: %+v", s)
	}
	// Two stale heartbeats leave one live replica, under Q=2.
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE nodes SET last_heartbeat = now() - interval '1 hour' WHERE id IN ('n2', 'n3')`); err != nil {
		t.Fatal(err)
	}
	// A replica a generation behind, the commit it lacks ten minutes old. Faked by rolling
	// applied_generation back, which the invariant check would rightly flag.
	c.SkipFinalCheck()
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE ref_log SET committed_at = now() - interval '10 minutes' WHERE repo_id = $1`, int64(repo)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET applied_generation = applied_generation - 1 WHERE repo_id = $1 AND node_id = 'n1'`, int64(repo)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET maintained_at = now() - interval '8 days' WHERE repo_id = $1 AND node_id = 'n2'`, int64(repo)); err != nil {
		t.Fatal(err)
	}
	s = status()
	if s.BelowQuorum != 1 {
		t.Errorf("below quorum = %d, want 1", s.BelowQuorum)
	}
	if s.MaintenanceDue != 1 {
		t.Errorf("maintenance due = %d, want 1", s.MaintenanceDue)
	}
	if s.BehindMaxAge < 9*time.Minute || s.BehindMaxAge > 11*time.Minute {
		t.Errorf("behind max age = %v, want about 10m", s.BehindMaxAge)
	}
	for _, n := range s.Nodes {
		if stale := n.ID != "n1"; stale != (n.HeartbeatAge > 50*time.Minute) {
			t.Errorf("node %s heartbeat age %v", n.ID, n.HeartbeatAge)
		}
	}
	// Every replica stamped missing from disk: the repo is lost. One back is enough.
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET lost_at = now() WHERE repo_id = $1`, int64(repo)); err != nil {
		t.Fatal(err)
	}
	if s = status(); s.Lost != 1 {
		t.Errorf("lost = %d with every replica stamped, want 1", s.Lost)
	}
	if _, err := c.DB.Super.Exec(tctx(t), `UPDATE replicas SET lost_at = NULL WHERE repo_id = $1 AND node_id = 'n1'`, int64(repo)); err != nil {
		t.Fatal(err)
	}
	if s = status(); s.Lost != 0 {
		t.Errorf("lost = %d with one replica back, want 0", s.Lost)
	}
	if len(s.Standbys) != 0 || s.Archive != nil {
		t.Errorf("standbys or archiving on a lone test PostgreSQL: %+v, %+v", s.Standbys, s.Archive)
	}
}
