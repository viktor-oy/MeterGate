//go:build ignore

// loadtest sends traffic to the Data Plane at a fixed QPS and checks the SLOs
// from infra/prometheus/prometheus-alerts.yaml:
//   - Policy Eval P99 < 5ms
//   - Redis INCR P99  < 10ms
//
// The DP histograms count from process start, so /metrics is scraped before
// and after the run and only the difference is used.
//
// Overload scenario: --upstream-wait=200ms appends ?wait=200ms, so the whoami upstream answers
// slowly. The report then shows what the Data Plane shed and how its concurrency limit moved
// (with OVERLOAD_MAX_INFLIGHT set on the Data Plane).
//
//	go run scripts/benchmark/loadtest.go [flags]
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
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Keep in sync with engine.ChaosHeader in the Data Plane.
const chaosHeader = "X-MeterGate-Chaos-Disable-Zero-Alloc"

// Keep in sync with prometheus-alerts.yaml.
const (
	sloPolicyEvalP99Seconds float64 = 0.005 // 5ms
	sloRedisIncrP99Seconds  float64 = 0.010 // 10ms
)

var (
	flagTarget       = flag.String("target", "http://localhost:8080", "Data Plane proxy base URL")
	flagMetricsURL   = flag.String("metrics-url", "http://localhost:6060/metrics", "Data Plane Prometheus /metrics URL")
	flagAPIKey       = flag.String("api-key", "", "API key (x-api-key header). Omit to auto-read from seed.json")
	flagRoute        = flag.String("route", "/graphql", "Path to send requests to")
	flagMethod       = flag.String("method", "POST", "HTTP method")
	flagQPS          = flag.Int("qps", 3000, "Target requests per second (M3-safe default)")
	flagDuration     = flag.Duration("duration", 30*time.Second, "How long to sustain load")
	flagConcurrency  = flag.Int("concurrency", 50, "Number of parallel worker goroutines (max in-flight requests)")
	flagChaos        = flag.Bool("chaos", false, "Send "+chaosHeader+": true on every request, so proxied requests use fresh heap buffers; SLO breach does not fail the exit code")
	flagReport       = flag.String("report", "docs/benchmark_report.md", "Path to write Markdown report (empty to skip)")
	flagUpstreamWait = flag.Duration("upstream-wait", 0, "Append ?wait=<d> so the whoami upstream answers slowly (overload scenario)")
)

// latencyRecorder collects client-side latencies from all workers.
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

type bucket struct{ le, count float64 }

// histogramSample is one histogram, summed over every series that matched the filter.
type histogramSample struct {
	buckets []bucket // cumulative, sorted by le
	sum     float64
	count   float64
}

// sub returns what was observed since base. If the DP restarted in between,
// its counters were reset, so h is returned as is.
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

// quantile works like PromQL's histogram_quantile. It also returns the bounds of
// the bucket it landed in, since the interpolated value is only an estimate.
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
			// Same as Prometheus: fall back to the highest finite bound.
			return prevLe, prevLe, b.le
		}
		if b.count == prevCount {
			return b.le, prevLe, b.le
		}
		return prevLe + (b.le-prevLe)*(target-prevCount)/(b.count-prevCount), prevLe, b.le
	}
	return math.NaN(), 0, 0
}

// scrapeHistogram reads metricName from /metrics, adding up all series that match labelFilter.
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
			le, err := strconv.ParseFloat(leStr, 64) // handles "+Inf"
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

// parseSampleLine parses `name{k="v",...} value`. It doesn't handle escaped
// quotes or commas in label values; ours never have them.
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

// resolveAPIKey uses --api-key if set, otherwise the bench key in seed.json (high limit, so requests reach the upstream).
func resolveAPIKey(explicit string) string {
	if explicit != "" {
		return explicit
	}
	data, err := os.ReadFile("seed.json")
	if err != nil {
		return ""
	}
	var seed struct {
		Bench struct {
			APIKey struct {
				Plaintext string `json:"plaintext"`
			} `json:"apiKey"`
		} `json:"bench"`
	}
	if err := json.Unmarshal(data, &seed); err != nil {
		return ""
	}
	return seed.Bench.APIKey.Plaintext
}

// scrapeValue reads one unlabelled gauge or counter from /metrics.
func scrapeValue(metricsURL, name string) (float64, error) {
	resp, err := http.Get(metricsURL) //nolint:gosec // internal diagnostic endpoint
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		if n, labels, v, ok := parseSampleLine(scanner.Text()); ok && n == name && len(labels) == 0 {
			return v, nil
		}
	}
	return 0, fmt.Errorf("%s not exported", name)
}

type limitRange struct {
	min, max float64
	samples  int
	err      error
	skipped  bool
}

// sampleLimit scrapes the overload concurrency limit every 250ms until stop is closed.
func sampleLimit(stop <-chan struct{}) <-chan limitRange {
	out := make(chan limitRange, 1)
	go func() {
		r := limitRange{min: math.Inf(1), max: math.Inf(-1)}
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			if v, err := scrapeValue(*flagMetricsURL, "metergate_overload_concurrency_limit"); err != nil {
				r.err = err
			} else {
				r.min, r.max, r.samples = math.Min(r.min, v), math.Max(r.max, v), r.samples+1
			}
			select {
			case <-stop:
				out <- r
				return
			case <-t.C:
			}
		}
	}()
	return out
}

func (r limitRange) String() string {
	switch {
	case r.skipped:
		return "sampled with --upstream-wait only"
	case r.samples == 0:
		return fmt.Sprintf("not scraped (%v)", r.err)
	case r.max == 0:
		return "shedding off (OVERLOAD_MAX_INFLIGHT unset)"
	}
	return fmt.Sprintf("%.0f–%.0f (%d samples)", r.min, r.max, r.samples)
}

type runStats struct {
	scheduled  int64 // what the target QPS called for
	sent       int64
	skipped    int64 // dropped because every worker was busy
	transport  int64 // no HTTP response at all
	statuses   map[int]int64
	firstError string
}

func (s runStats) status(code int) int64 { return s.statuses[code] }

func (s runStats) ok2xx() int64 {
	var n int64
	for c, v := range s.statuses {
		if c/100 == 2 {
			n += v
		}
	}
	return n
}

// otherStatuses lists the codes the report doesn't already show on their own line.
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
	chaos bool,
	duration time.Duration,
	qps, concurrency int,
	rec, rec2xx *latencyRecorder,
) runStats {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			// Enough idle conns for every worker. Otherwise we re-dial on every
			// request and macOS runs out of ephemeral ports.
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

	// Unbuffered so a busy pool shows up as skipped requests, not a hidden backlog.
	work := make(chan struct{})

	// Every ms, send whatever is owed based on elapsed time. One request per tick
	// doesn't work: fast tickers drop ticks and can't get near 5k/s.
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
				if chaos {
					req.Header.Set(chaosHeader, "true")
				}

				start := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					transportErrs.Add(1)
					firstErr.CompareAndSwap(nil, err.Error())
					continue
				}
				// Drain first, or the connection can't be reused.
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				took := time.Since(start)
				rec.record(took)
				if resp.StatusCode/100 == 2 {
					rec2xx.record(took)
				}

				statusMu.Lock()
				statuses[resp.StatusCode]++
				statusMu.Unlock()
			}
		}()
	}

	wg.Wait() // work is closed, so the pacer is done with scheduled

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

type sloResult struct {
	name         string
	threshold    float64
	observed     float64 // NaN if nothing was observed
	lower, upper float64 // bucket the P99 fell in
	samples      float64
	err          error
}

func (s sloResult) noData() bool { return s.err != nil || math.IsNaN(s.observed) }

// The thresholds sit on bucket bounds, so pass/fail is exact even though
// observed is interpolated.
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

type report struct {
	targetQPS   int
	actualQPS   float64
	duration    time.Duration
	concurrency int
	stats       runStats
	localP99    float64
	slos        []sloResult
	chaos       bool
	overload    overloadResult
}

type overloadResult struct {
	upstreamWait time.Duration
	shedDelta    float64
	shedErr      error
	limits       limitRange
	goodput      float64 // 2xx per second
	p99ok        float64 // 2xx only
}

func (o overloadResult) shed() string {
	if o.shedErr != nil {
		return fmt.Sprintf("not scraped (%v)", o.shedErr)
	}
	return fmt.Sprintf("+%.0f", o.shedDelta)
}

func (o overloadResult) wait() string {
	if o.upstreamWait == 0 {
		return "none"
	}
	return o.upstreamWait.String() + " (whoami ?wait=)"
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
	o := r.overload
	fmt.Println("  Overload control:")
	fmt.Printf("    Upstream wait : %s\n", o.wait())
	fmt.Printf("    503 shed      : %d (shed_total %s)\n", s.status(http.StatusServiceUnavailable), o.shed())
	fmt.Printf("    Limit range   : %s\n", o.limits)
	fmt.Printf("    2xx goodput   : %.0f/s\n", o.goodput)
	fmt.Printf("    2xx P99       : %s\n", fmtDur(o.p99ok))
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

	o := r.overload
	sb.WriteString("\n## Overload Control\n\n")
	sb.WriteString("| Metric | Value |\n|---|---|\n")
	fmt.Fprintf(&sb, "| Upstream wait | %s |\n", o.wait())
	fmt.Fprintf(&sb, "| 503 shed (client) | %d |\n", s.status(http.StatusServiceUnavailable))
	fmt.Fprintf(&sb, "| metergate_overload_shed_total | %s |\n", o.shed())
	fmt.Fprintf(&sb, "| Concurrency limit range | %s |\n", o.limits)
	fmt.Fprintf(&sb, "| 2xx goodput | %.0f/s |\n", o.goodput)
	fmt.Fprintf(&sb, "| 2xx P99 | %s |\n", fmtDur(o.p99ok))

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
	if *flagUpstreamWait > 0 {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + "wait=" + flagUpstreamWait.String()
	}
	fmt.Printf("→ Target      : %s %s\n", *flagMethod, target)
	fmt.Printf("→ Metrics URL : %s\n", *flagMetricsURL)
	fmt.Printf("→ QPS         : %d for %s with %d workers\n", *flagQPS, *flagDuration, *flagConcurrency)
	if *flagChaos {
		fmt.Printf("⚡ Chaos mode ON — every request sends %s: true; SLO breaches will not fail the exit code\n", chaosHeader)
	}
	fmt.Println()

	// Baseline scrape, so earlier traffic doesn't count.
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

	shedBefore, shedErr := scrapeValue(*flagMetricsURL, "metergate_overload_shed_total")
	// Each scrape allocates ~2k objects in the Data Plane, so normal runs don't sample: they'd
	// skew the allocations-per-request panel.
	stopSampling := make(chan struct{})
	var limits <-chan limitRange
	if *flagUpstreamWait > 0 {
		limits = sampleLimit(stopSampling)
	}

	rec, rec2xx := &latencyRecorder{}, &latencyRecorder{}
	start := time.Now()
	stats := runWorkers(target, *flagMethod, apiKey, *flagChaos, *flagDuration, *flagQPS, *flagConcurrency, rec, rec2xx)
	elapsed := time.Since(start)

	close(stopSampling)
	ov := overloadResult{upstreamWait: *flagUpstreamWait, limits: limitRange{skipped: true}, shedErr: shedErr,
		goodput: float64(stats.ok2xx()) / elapsed.Seconds(), p99ok: rec2xx.percentile(99)}
	if limits != nil {
		ov.limits = <-limits
	}
	if shedErr == nil {
		shedAfter, err := scrapeValue(*flagMetricsURL, "metergate_overload_shed_total")
		ov.shedDelta, ov.shedErr = shedAfter-shedBefore, err
	}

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
		overload:    ov,
	}
	r.print()

	if *flagReport != "" {
		if err := r.writeMarkdown(*flagReport); err != nil {
			fmt.Fprintf(os.Stderr, "⚠  Could not write report to %s: %v\n", *flagReport, err)
		} else {
			fmt.Printf("📄 Report written to %s\n", *flagReport)
		}
	}

	// Exit 1 on a breach or missing data, except in chaos mode.
	if !*flagChaos {
		for _, s := range slos {
			if !s.pass() {
				os.Exit(1)
			}
		}
	}
}
