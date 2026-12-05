// Command bench drives one router through the spike scenarios and prints a
// JSON result per scenario. It knows nothing about which language the router
// is written in; it is given the router's PID to sample RSS and CPU time.
//
// Each scenario runs:
//
//	a control loop: -ctrl-rate POST /apply per second, open loop (latency is
//	  measured from the scheduled send time, so queueing is not hidden)
//	a push load:    -pushes concurrent POST /push of -size bytes, -rounds times
//
// With -pushes 0 it measures idle control latency for -idle.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// patternReader yields n bytes cycling over a random 64 MiB buffer.
type patternReader struct {
	buf  []byte
	off  int
	left int64
}

func (p *patternReader) Read(b []byte) (int, error) {
	if p.left == 0 {
		return 0, io.EOF
	}
	if int64(len(b)) > p.left {
		b = b[:p.left]
	}
	n := copy(b, p.buf[p.off:])
	p.off = (p.off + n) % len(p.buf)
	p.left -= int64(n)
	return n, nil
}

type procSample struct {
	rssKiB int64
	cpu    time.Duration
}

// sampleProc reads RSS (KiB) and cumulative CPU time. On Linux it uses /proc
// (tick resolution, no fork); elsewhere it falls back to ps(1).
func sampleProc(pid int) (procSample, error) {
	if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
		// Fields after the ")" that ends comm: state is [0], utime [11], stime [12], rss pages [21].
		f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		ut, _ := strconv.ParseInt(f[11], 10, 64)
		st, _ := strconv.ParseInt(f[12], 10, 64)
		rssPages, _ := strconv.ParseInt(f[21], 10, 64)
		const clkTck = 100 // USER_HZ
		return procSample{rssPages * int64(os.Getpagesize()/1024), time.Duration(ut+st) * time.Second / clkTck}, nil
	}
	out, err := exec.Command("ps", "-o", "rss=,time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return procSample{}, err
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return procSample{}, fmt.Errorf("ps: %q", out)
	}
	rss, _ := strconv.ParseInt(f[0], 10, 64)
	return procSample{rss, parseCPU(f[1])}, nil
}

// parseCPU parses ps time: [[dd-]hh:]mm:ss[.ff]
func parseCPU(s string) time.Duration {
	var days int
	if i := strings.IndexByte(s, '-'); i >= 0 {
		days, _ = strconv.Atoi(s[:i])
		s = s[i+1:]
	}
	parts := strings.Split(s, ":")
	var secs float64
	for _, p := range parts {
		v, _ := strconv.ParseFloat(p, 64)
		secs = secs*60 + v
	}
	return time.Duration((float64(days)*86400 + secs) * float64(time.Second))
}

type latencyStats struct {
	N      int     `json:"n"`
	Errors int     `json:"errors"`
	P50ms  float64 `json:"p50_ms"`
	P99ms  float64 `json:"p99_ms"`
	P999ms float64 `json:"p999_ms"`
	MaxMs  float64 `json:"max_ms"`
}

func stats(d []time.Duration, errs int) latencyStats {
	if len(d) == 0 {
		return latencyStats{Errors: errs}
	}
	slices.Sort(d)
	q := func(p float64) float64 {
		i := int(p * float64(len(d)-1))
		return float64(d[i].Microseconds()) / 1000
	}
	return latencyStats{N: len(d), Errors: errs, P50ms: q(.50), P99ms: q(.99), P999ms: q(.999), MaxMs: q(1)}
}

type result struct {
	Router      string       `json:"router"`
	Scenario    string       `json:"scenario"`
	Mode        string       `json:"mode"`
	Pushes      int          `json:"pushes"`
	Rounds      int          `json:"rounds"`
	SizeMiB     int64        `json:"size_mib"`
	WallS       float64      `json:"wall_s"`
	MiBps       float64      `json:"mib_per_s"`
	PushErrors  int          `json:"push_errors"`
	Dropped     int          `json:"dropped_sinks"`
	Control     latencyStats `json:"control"`
	PeakRSSMiB  float64      `json:"peak_rss_mib"`
	CPUSeconds  float64      `json:"router_cpu_s"`
	CPUsPerGiB  float64      `json:"router_cpu_s_per_gib,omitempty"`
	FirstErrMsg string       `json:"first_error,omitempty"`
}

func main() {
	url := flag.String("router", "http://127.0.0.1:8080", "router base URL")
	name := flag.String("name", "?", "router label for output")
	scenario := flag.String("scenario", "?", "scenario label for output")
	pid := flag.Int("pid", 0, "router PID (for RSS/CPU sampling)")
	mode := flag.String("mode", "fsync", "sink mode: fsync|write|discard")
	sizeMiB := flag.Int64("size-mib", 2048, "bytes per push, MiB")
	pushes := flag.Int("pushes", 1, "concurrent pushes (0 = idle control only)")
	rounds := flag.Int("rounds", 1, "rounds of concurrent pushes")
	ctrlRate := flag.Int("ctrl-rate", 200, "control RPCs per second")
	idle := flag.Duration("idle", 10*time.Second, "duration of idle scenario")
	flag.Parse()

	pattern := make([]byte, 64<<20)
	for i := range pattern {
		pattern[i] = byte(rand.Uint32())
	}

	tr := &http.Transport{MaxIdleConnsPerHost: 1024, MaxConnsPerHost: 0, DisableCompression: true,
		WriteBufferSize: 1 << 20, ReadBufferSize: 64 << 10}
	client := &http.Client{Transport: tr, Timeout: 10 * time.Minute}
	ctrlClient := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 1024}, Timeout: 10 * time.Second}

	// Warm up connections on both paths.
	for range 20 {
		if resp, err := ctrlClient.Post(*url+"/apply", "", nil); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}

	res := result{Router: *name, Scenario: *scenario, Mode: *mode, Pushes: *pushes, Rounds: *rounds, SizeMiB: *sizeMiB}

	// RSS/CPU sampler.
	var peakRSS atomic.Int64
	stopSample := make(chan struct{})
	var sampleWG sync.WaitGroup
	var cpu0 procSample
	if *pid != 0 {
		var err error
		if cpu0, err = sampleProc(*pid); err != nil {
			log.Fatalf("sample pid %d: %v", *pid, err)
		}
		sampleWG.Add(1)
		go func() {
			defer sampleWG.Done()
			t := time.NewTicker(50 * time.Millisecond)
			defer t.Stop()
			for {
				if s, err := sampleProc(*pid); err == nil && s.rssKiB > peakRSS.Load() {
					peakRSS.Store(s.rssKiB)
				}
				select {
				case <-stopSample:
					return
				case <-t.C:
				}
			}
		}()
	}

	// Open-loop control traffic.
	var (
		latMu   sync.Mutex
		lats    []time.Duration
		ctrlErr atomic.Int64
	)
	stopCtrl := make(chan struct{})
	var ctrlWG sync.WaitGroup
	ctrlWG.Add(1)
	go func() {
		defer ctrlWG.Done()
		interval := time.Second / time.Duration(*ctrlRate)
		next := time.Now()
		var inflight sync.WaitGroup
		defer inflight.Wait()
		for {
			select {
			case <-stopCtrl:
				return
			default:
			}
			next = next.Add(interval)
			if d := time.Until(next); d > 0 {
				time.Sleep(d)
			}
			sched := next
			inflight.Add(1)
			go func() {
				defer inflight.Done()
				resp, err := ctrlClient.Post(*url+"/apply", "", nil)
				if err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode/100 != 2 {
						err = fmt.Errorf("status %d", resp.StatusCode)
					}
				}
				if err != nil {
					ctrlErr.Add(1)
					return
				}
				d := time.Since(sched)
				latMu.Lock()
				lats = append(lats, d)
				latMu.Unlock()
			}()
		}
	}()

	start := time.Now()
	var pushErr, dropped atomic.Int64
	var firstErr atomic.Value
	if *pushes == 0 {
		time.Sleep(*idle)
	} else {
		for range *rounds {
			var wg sync.WaitGroup
			for range *pushes {
				wg.Add(1)
				go func() {
					defer wg.Done()
					size := *sizeMiB << 20
					body := &patternReader{buf: pattern, off: rand.IntN(len(pattern)), left: size}
					req, _ := http.NewRequest("POST", *url+"/push?mode="+*mode, body)
					req.ContentLength = size
					resp, err := client.Do(req)
					if err != nil {
						pushErr.Add(1)
						firstErr.CompareAndSwap(nil, err.Error())
						return
					}
					b, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					var pr struct {
						Dropped []string `json:"dropped"`
					}
					_ = json.Unmarshal(b, &pr)
					dropped.Add(int64(len(pr.Dropped)))
					if resp.StatusCode != 200 {
						pushErr.Add(1)
						firstErr.CompareAndSwap(nil, fmt.Sprintf("%d %s", resp.StatusCode, bytes.TrimSpace(b)))
					}
				}()
			}
			wg.Wait()
		}
	}
	wall := time.Since(start)
	close(stopCtrl)
	ctrlWG.Wait()
	close(stopSample)
	sampleWG.Wait()

	res.WallS = wall.Seconds()
	if *pushes > 0 {
		totalMiB := float64(*sizeMiB) * float64(*pushes) * float64(*rounds)
		res.MiBps = totalMiB / wall.Seconds()
	}
	res.PushErrors = int(pushErr.Load())
	res.Dropped = int(dropped.Load())
	if v := firstErr.Load(); v != nil {
		res.FirstErrMsg = v.(string)
	}
	res.Control = stats(lats, int(ctrlErr.Load()))
	if *pid != 0 {
		res.PeakRSSMiB = float64(peakRSS.Load()) / 1024
		if s, err := sampleProc(*pid); err == nil {
			res.CPUSeconds = (s.cpu - cpu0.cpu).Seconds()
			if *pushes > 0 {
				gib := float64(*sizeMiB) * float64(*pushes) * float64(*rounds) / 1024
				res.CPUsPerGiB = res.CPUSeconds / gib
			}
		}
	}
	_ = json.NewEncoder(os.Stdout).Encode(res)
}
