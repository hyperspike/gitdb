//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

// TestNumbers records M1's first numbers on the compose cluster (GITDB_E2E_NUMBERS=1): push
// latency by phase, from the router's gitdb_push_phase_seconds histogram over a run of small
// pushes, and clone throughput of an incompressible repo of GITDB_E2E_LARGE bytes.
func TestNumbers(t *testing.T) {
	if os.Getenv("GITDB_E2E_NUMBERS") == "" {
		t.Skip("set GITDB_E2E_NUMBERS=1")
	}
	e := setup(t)
	g := newGit(t, e)
	o := e.newOrg(t, "numbers")

	for _, conc := range []int{1, 8} {
		const perClient = 50
		paths := make([]string, conc)
		for i := range conc {
			paths[i] = e.repo(t, o, fmt.Sprintf("small-c%d-%d", conc, i), false)
		}
		before := scrape(t, e)
		var mu sync.Mutex
		var lat []time.Duration
		var wg sync.WaitGroup
		start := time.Now()
		for i := range conc {
			wg.Go(func() {
				gc := *g
				dir := t.TempDir()
				gc.run(dir, "init", "-q")
				gc.commit(dir, map[string]string{"f": "start\n"}, "start")
				w := e.gitURL(paths[i], o.writer)
				for n := range perClient {
					write(t, dir, "f", fmt.Sprintf("%d\n", n))
					gc.run(dir, "commit", "-q", "-am", "n")
					s := time.Now()
					gc.run(dir, "push", "-q", w, "main")
					d := time.Since(s)
					mu.Lock()
					lat = append(lat, d)
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		wall := time.Since(start)
		after := scrape(t, e)
		slices.Sort(lat)
		t.Logf("small pushes, %d concurrent client(s): %d pushes in %v (%.1f/s); client-observed p50 %v p90 %v p99 %v",
			conc, len(lat), wall.Round(time.Millisecond), float64(len(lat))/wall.Seconds(),
			pct(lat, 0.5), pct(lat, 0.9), pct(lat, 0.99))
		for _, phase := range []string{"prepare", "promote", "commit", "apply", "total"} {
			b, a := before[phase], after[phase]
			if a == nil {
				continue
			}
			d := delta(a, b)
			t.Logf("  phase %-8s n=%-4d p50 %-8s p90 %-8s p99 %-8s mean %s", phase, d.count,
				fmtSec(d.quantile(0.5)), fmtSec(d.quantile(0.9)), fmtSec(d.quantile(0.99)), fmtSec(d.sum/float64(max(d.count, 1))))
		}
	}

	// Clone throughput.
	path := e.repo(t, o, "clone", false)
	src := t.TempDir()
	g.run(src, "init", "-q")
	for i := range 8 {
		randomFile(t, filepath.Join(src, fmt.Sprintf("b%d", i)), e.Large/8)
	}
	g.run(src, "add", "-A")
	g.run(src, "commit", "-q", "-m", "clone")
	s := time.Now()
	g.run(src, "push", "-q", e.gitURL(path, o.writer), "main")
	pd := time.Since(s)
	t.Logf("push %d MiB: %v (%.1f MiB/s)", e.Large>>20, pd.Round(time.Millisecond), mib(e.Large)/pd.Seconds())
	for _, proto := range []string{"2", "0"} {
		var ds []time.Duration
		for range 3 {
			dst := t.TempDir()
			s := time.Now()
			g.run(dst, "-c", "protocol.version="+proto, "clone", "-q", "--bare", e.gitURL(path, o.reader), ".")
			ds = append(ds, time.Since(s))
			_ = os.RemoveAll(dst)
		}
		slices.Sort(ds)
		t.Logf("clone %d MiB over v%s: median %v (%.1f MiB/s), best %v", e.Large>>20, proto,
			ds[1].Round(time.Millisecond), mib(e.Large)/ds[1].Seconds(), ds[0].Round(time.Millisecond))
	}
}

func mib(n int64) float64 { return float64(n) / (1 << 20) }

func pct(d []time.Duration, q float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	return d[min(len(d)-1, int(math.Ceil(q*float64(len(d))))-1)].Round(time.Millisecond)
}

func fmtSec(s float64) string {
	return (time.Duration(s * float64(time.Second))).Round(100 * time.Microsecond).String()
}

type hist struct {
	count   uint64
	sum     float64
	buckets map[float64]uint64 // cumulative, by upper bound
}

func delta(a, b *hist) hist {
	d := hist{count: a.count, sum: a.sum, buckets: map[float64]uint64{}}
	for le, c := range a.buckets {
		d.buckets[le] = c
	}
	if b != nil {
		d.count -= b.count
		d.sum -= b.sum
		for le, c := range b.buckets {
			d.buckets[le] -= c
		}
	}
	return d
}

// quantile interpolates linearly inside the bucket, as Prometheus' histogram_quantile does.
func (h hist) quantile(q float64) float64 {
	if h.count == 0 {
		return 0
	}
	les := make([]float64, 0, len(h.buckets))
	for le := range h.buckets {
		les = append(les, le)
	}
	sort.Float64s(les)
	rank := q * float64(h.count)
	prevLe, prevC := 0.0, uint64(0)
	for _, le := range les {
		c := h.buckets[le]
		if float64(c) >= rank {
			if math.IsInf(le, 1) {
				return prevLe
			}
			if c == prevC {
				return le
			}
			return prevLe + (le-prevLe)*(rank-float64(prevC))/float64(c-prevC)
		}
		prevLe, prevC = le, c
	}
	return prevLe
}

// scrape reads gitdb_push_phase_seconds from the router, by phase.
func scrape(t *testing.T, e *env) map[string]*hist {
	t.Helper()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, e.Metrics, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	parser := expfmt.NewTextParser(model.UTF8Validation)
	fams, err := parser.TextToMetricFamilies(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*hist{}
	f := fams["gitdb_push_phase_seconds"]
	if f == nil {
		return out
	}
	for _, m := range f.GetMetric() {
		var phase string
		for _, l := range m.GetLabel() {
			if l.GetName() == "phase" {
				phase = l.GetValue()
			}
		}
		out[phase] = toHist(m.GetHistogram())
	}
	return out
}

func toHist(h *dto.Histogram) *hist {
	x := &hist{count: h.GetSampleCount(), sum: h.GetSampleSum(), buckets: map[float64]uint64{}}
	for _, b := range h.GetBucket() {
		x.buckets[b.GetUpperBound()] = b.GetCumulativeCount()
	}
	x.buckets[math.Inf(1)] = h.GetSampleCount()
	return x
}
