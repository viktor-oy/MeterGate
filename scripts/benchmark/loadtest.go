//go:build ignore

// loadtest.go is a standalone CLI load generator for MeterGate's Data Plane.
// It sustains a configurable QPS against the proxy endpoint and validates that
// the system holds within its declared SLOs by scraping the Data Plane's /metrics
// endpoint before and after the run.
//
// SLOs (from infra/prometheus/prometheus-alerts.yaml):
//   - Policy Eval P99  < 5ms   (metergate_policy_eval_duration_seconds)
//   - Redis INCR P99   < 10ms  (metergate_redis_operation_duration_seconds{operation="INCR"})
//
// SLO quantiles are computed from the *delta* between the two scrapes, so only
// observations made during this run count (the Data Plane's histograms are cumulative
// since process start and would otherwise include earlier runs and warm-up traffic).
//
// Usage:
//
//	go run scripts/benchmark/loadtest.go [flags]
//
// Flags default to values safe for a MacBook M3 running Colima+Docker.
// API key is optional: when omitted the script tries to read it from seed.json
// (the same approach used by the test-telemetry Makefile target).
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ── SLO thresholds (mirror prometheus-alerts.yaml) ───────────────────────────

const (
	sloPolicyEvalP99Seconds float64 = 0.005 // 5ms
	sloRedisIncrP99Seconds  float64 = 0.010 // 10ms
)

// ── CLI flags ─────────────────────────────────────────────────────────────────

var (
	flagTarget      = flag.String("target", "http://localhost:8080", "Data Plane proxy base URL")
	flagMetricsURL  = flag.String("metrics-url", "http://localhost:6060/metrics", "Data Plane Prometheus /metrics URL")
	flagAPIKey      = flag.String("api-key", "", "API key (x-api-key header). Omit to auto-read from seed.json")
	flagRoute       = flag.String("route", "/graphql", "Path to send requests to")
	flagMethod      = flag.String("method", "POST", "HTTP method")
	flagQPS         = flag.Int("qps", 3000, "Target requests per second (M3-safe default)")
	flagDuration    = flag.Duration("duration", 30*time.Second, "How long to sustain load")
	flagConcurrency = flag.Int("concurrency", 50, "Number of parallel worker goroutines (max in-flight requests)")
	flagChaos       = flag.Bool("chaos", false, "Require the Data Plane to run with DISABLE_ZERO_ALLOC=true (offers to restart `make dev` if not); SLO breach does not fail the exit code")
	flagDevLog      = flag.String("dev-log", filepath.Join(os.TempDir(), "metergate-dev-chaos.log"), "Log file for a dev environment restarted by --chaos")
	flagReport      = flag.String("report", "docs/benchmark_report.md", "Path to write Markdown report (empty to skip)")
)

// ── Local latency recorder ─────────────────────────────────────────────────────

// latencyRecorder accumulates observed request durations. Safe for concurrent use.
type latencyRecorder struct {
	mu      sync.Mutex
	samples []float64 // seconds
}

func (r *latencyRecorder) record(d time.Duration) {
	v := d.Seconds()
	r.mu.Lock()
	r.samples = append(r.samples, v)
	r.mu.Unlock()
}

func (r *latencyRecorder) percentile(p float64) float64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.samples) == 0 {
		return 0
	}
	sorted := make([]float64, len(r.samples))
	copy(sorted, r.samples)
	sort.Float64s(sorted)
	idx := int(math.Ceil(p/100.0*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}

// ── Prometheus text-format scraper ────────────────────────────────────────────

type bucket struct{ le, count float64 }

// histogramSample holds cumulative bucket data for one histogram, summed across every
// label set that matched the filter (e.g. all route_id/plan combinations).
type histogramSample struct {
	buckets []bucket // sorted by le, cumulative
	sum     float64
	count   float64
}

// sub returns h - base, i.e. only the observations recorded between the two scrapes.
// If the bucket layout differs (Data Plane restarted / redeployed mid-run) the counters
// were reset, so h itself is the best available approximation of the run.
func (h histogramSample) sub(base histogramSample) histogramSample {
	if len(base.buckets) != len(h.buckets) || base.count > h.count {
		return h
	}
	out := histogramSample{sum: h.sum - base.sum, count: h.count - base.count}
	for i, b := range h.buckets {
		if base.buckets[i].le != b.le {
			return h
		}
		out.buckets = append(out.buckets, bucket{b.le, b.count - base.buckets[i].count})
	}
	return out
}

// quantile mirrors PromQL histogram_quantile(): linear interpolation inside the bucket that
// contains the target rank. It also returns that bucket's bounds, because the interpolated
// value is only an estimate — the true quantile can be anywhere in (lower, upper].
func (h histogramSample) quantile(q float64) (value, lower, upper float64) {
	if h.count == 0 || len(h.buckets) == 0 {
		return math.NaN(), 0, 0
	}
	target := q * h.count
	for i, b := range h.buckets {
		if b.count < target {
			continue
		}
		prevCount, prevLe := 0.0, 0.0
		if i > 0 {
			prevCount, prevLe = h.buckets[i-1].count, h.buckets[i-1].le
		}
		if math.IsInf(b.le, 1) {
			// Like Prometheus: the quantile lies beyond the highest finite bucket.
			return prevLe, prevLe, b.le
		}
		if b.count == prevCount {
			return b.le, prevLe, b.le
		}
		return prevLe + (b.le-prevLe)*(target-prevCount)/(b.count-prevCount), prevLe, b.le
	}
	return math.NaN(), 0, 0
}

// scrapeHistogram fetches /metrics and returns the histogram for metricName, aggregated
// across every series whose labels contain all key/value pairs in labelFilter.
func scrapeHistogram(metricsURL, metricName string, labelFilter map[string]string) (histogramSample, error) {
	resp, err := http.Get(metricsURL) //nolint:gosec // internal diagnostic endpoint
	if err != nil {
		return histogramSample{}, fmt.Errorf("scrape GET failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return histogramSample{}, fmt.Errorf("scrape GET returned %s", resp.Status)
	}

	byLe := map[float64]float64{}
	var h histogramSample

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		name, labels, value, ok := parseSampleLine(line)
		if !ok || !labelsMatch(labels, labelFilter) {
			continue
		}
		switch name {
		case metricName + "_bucket":
			leStr, found := labels["le"]
			if !found {
				continue
			}
			le, err := strconv.ParseFloat(leStr, 64) // ParseFloat accepts "+Inf"
			if err != nil {
				continue
			}
			byLe[le] += value
		case metricName + "_sum":
			h.sum += value
		case metricName + "_count":
			h.count += value
		}
	}
	if err := scanner.Err(); err != nil {
		return histogramSample{}, err
	}

	for le, c := range byLe {
		h.buckets = append(h.buckets, bucket{le, c})
	}
	sort.Slice(h.buckets, func(i, j int) bool { return h.buckets[i].le < h.buckets[j].le })
	return h, nil
}

// parseSampleLine parses `name{k="v",...} value [timestamp]` (labels optional).
// Label values produced by MeterGate never contain escaped quotes or commas.
func parseSampleLine(line string) (name string, labels map[string]string, value float64, ok bool) {
	labels = map[string]string{}
	rest := line
	if i := strings.IndexByte(line, '{'); i >= 0 {
		j := strings.LastIndexByte(line, '}')
		if j < i {
			return "", nil, 0, false
		}
		name = line[:i]
		for _, pair := range strings.Split(line[i+1:j], ",") {
			k, v, found := strings.Cut(pair, "=")
			if !found {
				continue
			}
			labels[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
		}
		rest = line[j+1:]
	} else {
		sp := strings.IndexByte(line, ' ')
		if sp < 0 {
			return "", nil, 0, false
		}
		name, rest = line[:sp], line[sp:]
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return "", nil, 0, false
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return "", nil, 0, false
	}
	return name, labels, v, true
}

func labelsMatch(labels, filter map[string]string) bool {
	for k, v := range filter {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// ── API key resolution ─────────────────────────────────────────────────────────

// resolveAPIKey returns the api key to use. It prefers the --api-key flag,
// then falls back to seed.json (same behaviour as the test-telemetry Makefile target).
func resolveAPIKey(explicit string) string {
	if explicit != "" {
		return explicit
	}
	data, err := os.ReadFile("seed.json")
	if err != nil {
		return ""
	}
	var seed struct {
		APIKey struct {
			Plaintext string `json:"plaintext"`
		} `json:"apiKey"`
	}
	if err := json.Unmarshal(data, &seed); err != nil {
		return ""
	}
	return seed.APIKey.Plaintext
}

// ── Chaos preflight ─────────────────────────────────────────────────────────────

type dataPlaneState int

const (
	dpUnreachable dataPlaneState = iota // metrics endpoint not answering: Data Plane not running
	dpUnknown                           // running, but predates metergate_dataplane_info
	dpNormal                            // running with DISABLE_ZERO_ALLOC=false
	dpChaos                             // running with DISABLE_ZERO_ALLOC=true
)

func (s dataPlaneState) String() string {
	return [...]string{"not running", "running (build without metergate_dataplane_info — flags unknown)",
		"running with DISABLE_ZERO_ALLOC=false", "running with DISABLE_ZERO_ALLOC=true"}[s]
}

// probeDataPlane reads metergate_dataplane_info from the internal metrics port (never exposed publicly).
func probeDataPlane(metricsURL string) dataPlaneState {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(metricsURL)
	if err != nil {
		return dpUnreachable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return dpUnreachable
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		name, labels, value, ok := parseSampleLine(scanner.Text())
		if !ok || name != "metergate_dataplane_info" || value != 1 {
			continue
		}
		if labels["disable_zero_alloc"] == "true" {
			return dpChaos
		}
		return dpNormal
	}
	return dpUnknown
}

// ensureChaosDataPlane makes sure the Data Plane runs with DISABLE_ZERO_ALLOC=true, offering (y/N)
// to restart the native dev environment (`make dev OVERRIDE=1`) with the flag set when it does not.
func ensureChaosDataPlane(metricsURL, logPath string) error {
	state := probeDataPlane(metricsURL)
	fmt.Printf("→ Data Plane  : %s\n", state)
	if state == dpChaos {
		return nil
	}

	restartCmd := "DISABLE_ZERO_ALLOC=true make dev OVERRIDE=1"
	if owner := dockerOwnedPort(8080); owner != "" {
		return fmt.Errorf("port 8080 is served by %q (containerised Data Plane). `make dev OVERRIDE=1` would kill that "+
			"port forwarder, so set DISABLE_ZERO_ALLOC=true on the dataplane service in infra/docker-compose.common.yml "+
			"and recreate it instead", owner)
	}
	if !stdinIsTerminal() {
		return fmt.Errorf("Data Plane is %s and stdin is not a terminal, so I can't ask before restarting it; run `%s` first", state, restartCmd)
	}
	if _, err := os.Stat("Makefile"); err != nil {
		return fmt.Errorf("run the load test from the repository root (Makefile not found)")
	}

	fmt.Println()
	fmt.Printf("  Chaos mode needs the Data Plane started with DISABLE_ZERO_ALLOC=true, but it is %s.\n", state)
	fmt.Printf("  I can run `%s` in the background. That will:\n", restartCmd)
	fmt.Println("    • kill whatever listens on :3000 and :8080 (including a `make dev` you already have running)")
	fmt.Println("    • re-run infra-deps-up: docker compose up, `prisma db push --accept-data-loss`, and the seed")
	fmt.Println("    • start the Control Plane and Data Plane, which keep running after this load test exits")
	fmt.Print("  Restart the dev environment now? [y/N] ")
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
		return fmt.Errorf("restart declined; run `%s` yourself, then re-run with --chaos", restartCmd)
	}

	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("open dev log: %w", err)
	}
	defer logFile.Close()

	cmd := exec.Command("make", "dev", "OVERRIDE=1")
	cmd.Env = append(os.Environ(), "DISABLE_ZERO_ALLOC=true")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	// Own session: Ctrl+C on the load test must not take the dev environment down with it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start `make dev`: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	fmt.Printf("  ↻ Restarting (PID %d, logs: %s)", cmd.Process.Pid, logPath)
	deadline := time.Now().Add(3 * time.Minute) // includes `go run` compilation and prisma push/seed
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			fmt.Println()
			return fmt.Errorf("`make dev` exited early (%v); see %s", err, logPath)
		case <-time.After(time.Second):
		}
		fmt.Print(".")
		if probeDataPlane(metricsURL) == dpChaos {
			fmt.Printf("\n  ✓ Data Plane is up with DISABLE_ZERO_ALLOC=true. Stop the dev environment later with: kill %d\n", cmd.Process.Pid)
			return nil
		}
	}
	fmt.Println()
	return fmt.Errorf("Data Plane did not report DISABLE_ZERO_ALLOC=true within 3m; see %s (dev environment left running, PID %d)", logPath, cmd.Process.Pid)
}

// stdinIsTerminal reports whether stdin is an interactive TTY. ModeCharDevice alone is not enough
// (/dev/null is a character device too), and this file deliberately has no module dependencies.
func stdinIsTerminal() bool {
	cmd := exec.Command("sh", "-c", "test -t 0")
	cmd.Stdin = os.Stdin
	return cmd.Run() == nil
}

// dockerOwnedPort returns the listening process name when a container runtime's port forwarder owns
// the port (Colima/Lima, Docker Desktop, ...), or "" when it is a native process or nothing listens.
func dockerOwnedPort(port int) string {
	out, err := exec.Command("lsof", "-nP", fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN", "-Fc").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		name, ok := strings.CutPrefix(line, "c")
		if !ok {
			continue
		}
		lower := strings.ToLower(name)
		for _, marker := range []string{"docker", "limactl", "lima", "colima", "vpnkit", "gvproxy", "ssh", "rancher", "podman"} {
			if strings.Contains(lower, marker) {
				return name
			}
		}
	}
	return ""
}

// ── Worker pool ───────────────────────────────────────────────────────────────

type runStats struct {
	scheduled  int64 // requests the pacer owed at the target QPS
	sent       int64 // requests actually issued
	skipped    int64 // owed but not issued because every worker was busy (generator saturated)
	transport  int64 // requests that got no HTTP response (dial error, timeout, reset, ...)
	statuses   map[int]int64
	firstError string
}

func (s runStats) status(code int) int64 { return s.statuses[code] }

// otherStatuses returns response codes other than the ones broken out explicitly in the report.
func (s runStats) otherStatuses() string {
	var parts []string
	codes := make([]int, 0, len(s.statuses))
	for c := range s.statuses {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	for _, c := range codes {
		switch c {
		case http.StatusOK, http.StatusTooManyRequests, http.StatusUnauthorized, http.StatusForbidden:
			continue
		}
		parts = append(parts, fmt.Sprintf("%d×%d", c, s.statuses[c]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

func runWorkers(
	target, method, apiKey string,
	duration time.Duration,
	qps, concurrency int,
	rec *latencyRecorder,
) runStats {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			// Keep-alive pool large enough for every worker, otherwise connections are closed and
			// re-dialled per request, exhausting macOS's ~16k ephemeral ports within seconds.
			MaxIdleConns:        concurrency * 2,
			MaxIdleConnsPerHost: concurrency * 2,
			MaxConnsPerHost:     concurrency * 2,
			IdleConnTimeout:     90 * time.Second,
		},
	}

	var (
		sent, skipped, transportErrs atomic.Int64
		statusMu                     sync.Mutex
		statuses                     = map[int]int64{}
		firstErr                     atomic.Value // string
	)

	// Unbuffered: a token is only handed over when a worker is idle and ready, so a full
	// worker pool shows up as skipped tokens instead of a hidden, growing backlog.
	work := make(chan struct{})

	// Pacer: every millisecond, issue however many requests are owed to stay on the target
	// QPS schedule. Computing "owed" from elapsed time (rather than one token per ticker tick)
	// is immune to timer coalescing and dropped ticks, which cap a 200µs ticker well below 5k/s.
	var scheduled int64
	go func() {
		defer close(work)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		start := time.Now()
		for {
			elapsed := time.Since(start)
			if elapsed >= duration {
				elapsed = duration
			}
			owed := int64(elapsed.Seconds() * float64(qps))
			for ; scheduled < owed; scheduled++ {
				select {
				case work <- struct{}{}:
				default:
					skipped.Add(1)
				}
			}
			if elapsed >= duration {
				return
			}
			<-ticker.C
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range work {
				sent.Add(1)

				req, err := http.NewRequest(method, target, nil)
				if err != nil {
					transportErrs.Add(1)
					firstErr.CompareAndSwap(nil, err.Error())
					continue
				}
				if apiKey != "" {
					req.Header.Set("x-api-key", apiKey)
				}
				// Needed for POST routes like /graphql
				if method == http.MethodPost {
					req.Header.Set("Content-Type", "application/json")
				}

				start := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					transportErrs.Add(1)
					firstErr.CompareAndSwap(nil, err.Error())
					continue
				}
				// Drain before closing: a body closed before EOF prevents keep-alive reuse,
				// forcing a fresh TCP connection (and ephemeral port) for every request.
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				rec.record(time.Since(start))

				statusMu.Lock()
				statuses[resp.StatusCode]++
				statusMu.Unlock()
			}
		}()
	}

	wg.Wait() // the pacer closed work, so it has finished writing scheduled

	stats := runStats{
		scheduled: scheduled,
		sent:      sent.Load(),
		skipped:   skipped.Load(),
		transport: transportErrs.Load(),
		statuses:  statuses,
	}
	if v, ok := firstErr.Load().(string); ok {
		stats.firstError = v
	}
	return stats
}

// ── SLO evaluation ────────────────────────────────────────────────────────────

type sloResult struct {
	name         string
	threshold    float64
	observed     float64 // interpolated quantile; NaN when there were no observations
	lower, upper float64 // bucket bounds containing the quantile
	samples      float64
	err          error
}

func (s sloResult) noData() bool { return s.err != nil || math.IsNaN(s.observed) }

// Both SLO thresholds sit on bucket boundaries, so the interpolated estimate lands on the
// correct side of the threshold whenever the bucket itself does: the verdict is exact even
// though the observed value is an estimate.
func (s sloResult) pass() bool { return !s.noData() && s.observed <= s.threshold }

func (s sloResult) icon() string {
	switch {
	case s.noData():
		return "⚠️ "
	case s.pass():
		return "✅"
	default:
		return "❌"
	}
}

func (s sloResult) detail() string {
	if s.err != nil {
		return fmt.Sprintf("scrape failed: %v", s.err)
	}
	if math.IsNaN(s.observed) {
		return fmt.Sprintf("no observations during run  threshold=%s", fmtDur(s.threshold))
	}
	return fmt.Sprintf("observed≈%s (P99 in bucket %s–%s, n=%.0f)  threshold=%s",
		fmtDur(s.observed), fmtDur(s.lower), fmtDur(s.upper), s.samples, fmtDur(s.threshold))
}

func evaluateSLO(name, metric string, filter map[string]string, before histogramSample, beforeErr error, threshold float64) sloResult {
	res := sloResult{name: name, threshold: threshold, observed: math.NaN()}
	if beforeErr != nil {
		res.err = beforeErr
		return res
	}
	after, err := scrapeHistogram(*flagMetricsURL, metric, filter)
	if err != nil {
		res.err = err
		return res
	}
	run := after.sub(before)
	res.samples = run.count
	res.observed, res.lower, res.upper = run.quantile(0.99)
	return res
}

func fmtDur(seconds float64) string {
	switch {
	case math.IsInf(seconds, 1):
		return "+Inf"
	case seconds < 0.001:
		return fmt.Sprintf("%.0fµs", seconds*1e6)
	default:
		return fmt.Sprintf("%.3gms", seconds*1e3)
	}
}

// ── Reporting ─────────────────────────────────────────────────────────────────

type report struct {
	targetQPS   int
	actualQPS   float64
	duration    time.Duration
	concurrency int
	stats       runStats
	localP99    float64
	slos        []sloResult
	chaos       bool
}

func (r report) overall() string {
	status := "✅ PASS"
	for _, s := range r.slos {
		if s.noData() && status == "✅ PASS" {
			status = "⚠️  INCOMPLETE — some SLOs had no data"
		}
	}
	for _, s := range r.slos {
		if !s.noData() && !s.pass() {
			status = "❌ FAIL — SLO BREACH"
		}
	}
	if r.chaos {
		status += " (chaos mode — exit code ignores SLO result)"
	}
	return status
}

func (r report) warnings() []string {
	var w []string
	if r.stats.skipped > 0 {
		w = append(w, fmt.Sprintf("Generator saturated: %d of %d scheduled requests were skipped because all %d workers were busy. "+
			"Raise --concurrency or lower --qps; Actual QPS is the real offered load.", r.stats.skipped, r.stats.scheduled, r.concurrency))
	}
	if r.stats.transport > 0 {
		w = append(w, fmt.Sprintf("%d requests got no HTTP response (first error: %s).", r.stats.transport, r.stats.firstError))
	}
	if r.stats.status(http.StatusBadGateway) > 0 || r.stats.status(http.StatusGatewayTimeout) > 0 {
		w = append(w, "Allowed requests failed at the upstream (502/504): is the sample API reachable from the Data Plane?")
	}
	return w
}

func (r report) print() {
	s := r.stats
	fmt.Println()
	fmt.Println("══════════════════════════════════════════════════════")
	fmt.Printf("  MeterGate Load Test Report — %s\n", time.Now().Format(time.RFC3339))
	fmt.Println("══════════════════════════════════════════════════════")
	fmt.Printf("  Duration       : %s\n", r.duration.Round(time.Millisecond))
	fmt.Printf("  Target QPS     : %d\n", r.targetQPS)
	fmt.Printf("  Actual QPS     : %.0f\n", r.actualQPS)
	fmt.Printf("  Scheduled      : %d\n", s.scheduled)
	fmt.Printf("  Skipped (busy) : %d\n", s.skipped)
	fmt.Printf("  Requests sent  : %d\n", s.sent)
	fmt.Printf("  200 OK         : %d\n", s.status(http.StatusOK))
	fmt.Printf("  429 Rate-Ltd   : %d\n", s.status(http.StatusTooManyRequests))
	fmt.Printf("  401/403        : %d\n", s.status(http.StatusUnauthorized)+s.status(http.StatusForbidden))
	fmt.Printf("  Other status   : %s\n", s.otherStatuses())
	fmt.Printf("  No response    : %d\n", s.transport)
	fmt.Printf("  Local P99      : %s (client-observed, responses only)\n", fmtDur(r.localP99))
	fmt.Println()
	fmt.Println("  SLO Results (Data Plane /metrics, this run only):")
	for _, slo := range r.slos {
		fmt.Printf("    %s %-16s %s\n", slo.icon(), slo.name, slo.detail())
	}
	for _, w := range r.warnings() {
		fmt.Printf("\n  ⚠  %s\n", w)
	}
	fmt.Println()
	fmt.Printf("  Overall: %s\n", r.overall())
	fmt.Println("══════════════════════════════════════════════════════")
	fmt.Println()
}

func (r report) writeMarkdown(path string) error {
	s := r.stats
	var sb strings.Builder
	sb.WriteString("# MeterGate Load Test Report\n\n")
	fmt.Fprintf(&sb, "**Generated:** %s\n\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(&sb, "**Overall:** %s\n\n", r.overall())

	sb.WriteString("## Run Parameters\n\n")
	sb.WriteString("| Parameter | Value |\n|---|---|\n")
	fmt.Fprintf(&sb, "| Duration | %s |\n", r.duration.Round(time.Millisecond))
	fmt.Fprintf(&sb, "| Target QPS | %d |\n", r.targetQPS)
	fmt.Fprintf(&sb, "| Actual QPS | %.0f |\n", r.actualQPS)
	fmt.Fprintf(&sb, "| Concurrency | %d |\n", r.concurrency)
	fmt.Fprintf(&sb, "| Chaos Mode | %v |\n", r.chaos)

	sb.WriteString("\n## Traffic Summary\n\n")
	sb.WriteString("| Metric | Count |\n|---|---|\n")
	fmt.Fprintf(&sb, "| Scheduled | %d |\n", s.scheduled)
	fmt.Fprintf(&sb, "| Skipped (all workers busy) | %d |\n", s.skipped)
	fmt.Fprintf(&sb, "| Requests sent | %d |\n", s.sent)
	fmt.Fprintf(&sb, "| 200 OK | %d |\n", s.status(http.StatusOK))
	fmt.Fprintf(&sb, "| 429 Rate-Limited | %d |\n", s.status(http.StatusTooManyRequests))
	fmt.Fprintf(&sb, "| 401/403 Unauthorized | %d |\n", s.status(http.StatusUnauthorized)+s.status(http.StatusForbidden))
	fmt.Fprintf(&sb, "| Other status codes | %s |\n", s.otherStatuses())
	fmt.Fprintf(&sb, "| No response (transport errors) | %d |\n", s.transport)
	fmt.Fprintf(&sb, "| Local Client P99 | %s |\n", fmtDur(r.localP99))

	sb.WriteString("\n## SLO Validation (Data Plane /metrics, this run only)\n\n")
	sb.WriteString("P99 is interpolated within a histogram bucket (as PromQL `histogram_quantile` does); the bucket column is the range the true value lies in.\n\n")
	sb.WriteString("| SLO | Threshold | Observed P99 | Bucket | Samples | Status |\n|---|---|---|---|---|---|\n")
	for _, slo := range r.slos {
		status := "✅ PASS"
		observed, bucketRange := "—", "—"
		switch {
		case slo.err != nil:
			status = "⚠️ SCRAPE FAILED"
		case slo.noData():
			status = "⚠️ NO DATA"
		case !slo.pass():
			status = "❌ BREACH"
		}
		if !slo.noData() {
			observed = "≈" + fmtDur(slo.observed)
			bucketRange = fmtDur(slo.lower) + "–" + fmtDur(slo.upper)
		}
		fmt.Fprintf(&sb, "| %s | %s | %s | %s | %.0f | %s |\n",
			slo.name, fmtDur(slo.threshold), observed, bucketRange, slo.samples, status)
	}

	if ws := r.warnings(); len(ws) > 0 {
		sb.WriteString("\n## Warnings\n\n")
		for _, w := range ws {
			fmt.Fprintf(&sb, "- %s\n", w)
		}
	}

	sb.WriteString("\n---\n")
	sb.WriteString("*Report generated by `scripts/benchmark/loadtest.go`*\n")

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(sb.String()), 0o644)
}

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	flag.Parse()
	if *flagQPS <= 0 || *flagConcurrency <= 0 || *flagDuration <= 0 {
		fmt.Fprintln(os.Stderr, "--qps, --concurrency and --duration must all be > 0")
		os.Exit(2)
	}

	apiKey := resolveAPIKey(*flagAPIKey)
	if apiKey == "" {
		fmt.Fprintln(os.Stderr, "⚠  No API key provided and seed.json not found — requests will be sent without x-api-key (expect 401s)")
	} else {
		fmt.Println("✓ API key resolved")
	}

	target := *flagTarget + *flagRoute
	fmt.Printf("→ Target      : %s %s\n", *flagMethod, target)
	fmt.Printf("→ Metrics URL : %s\n", *flagMetricsURL)
	fmt.Printf("→ QPS         : %d for %s with %d workers\n", *flagQPS, *flagDuration, *flagConcurrency)
	if *flagChaos {
		fmt.Println("⚡ Chaos mode ON — Data Plane must run with DISABLE_ZERO_ALLOC=true; SLO breaches will not fail the exit code")
		if err := ensureChaosDataPlane(*flagMetricsURL, *flagDevLog); err != nil {
			fmt.Fprintf(os.Stderr, "✗ Chaos preflight: %v\n", err)
			os.Exit(2)
		}
	}
	fmt.Println()

	// Baseline scrape: the Data Plane's histograms are cumulative since process start.
	type sloSpec struct {
		name, metric string
		filter       map[string]string
		threshold    float64
	}
	specs := []sloSpec{
		{"Policy Eval P99", "metergate_policy_eval_duration_seconds", nil, sloPolicyEvalP99Seconds},
		{"Redis INCR P99", "metergate_redis_operation_duration_seconds", map[string]string{"operation": "INCR"}, sloRedisIncrP99Seconds},
	}
	baselines := make([]histogramSample, len(specs))
	baselineErrs := make([]error, len(specs))
	for i, sp := range specs {
		baselines[i], baselineErrs[i] = scrapeHistogram(*flagMetricsURL, sp.metric, sp.filter)
		if baselineErrs[i] != nil {
			fmt.Fprintf(os.Stderr, "⚠  Baseline scrape of %s failed: %v\n", sp.metric, baselineErrs[i])
		}
	}

	rec := &latencyRecorder{}
	start := time.Now()
	stats := runWorkers(target, *flagMethod, apiKey, *flagDuration, *flagQPS, *flagConcurrency, rec)
	elapsed := time.Since(start)

	slos := make([]sloResult, len(specs))
	for i, sp := range specs {
		slos[i] = evaluateSLO(sp.name, sp.metric, sp.filter, baselines[i], baselineErrs[i], sp.threshold)
	}

	r := report{
		targetQPS:   *flagQPS,
		actualQPS:   float64(stats.sent) / elapsed.Seconds(),
		duration:    elapsed,
		concurrency: *flagConcurrency,
		stats:       stats,
		localP99:    rec.percentile(99),
		slos:        slos,
		chaos:       *flagChaos,
	}
	r.print()

	if *flagReport != "" {
		if err := r.writeMarkdown(*flagReport); err != nil {
			fmt.Fprintf(os.Stderr, "⚠  Could not write report to %s: %v\n", *flagReport, err)
		} else {
			fmt.Printf("📄 Report written to %s\n", *flagReport)
		}
	}

	// Exit 1 on SLO breach or missing SLO data (CI-compatible). Skip in chaos mode.
	if !*flagChaos {
		for _, s := range slos {
			if !s.pass() {
				os.Exit(1)
			}
		}
	}
}
