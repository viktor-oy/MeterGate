package telemetry

import (
	"regexp"
	"sync/atomic"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/overload"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Bucket layouts are sized to the latency each metric actually exhibits. prometheus.DefBuckets starts
// at 5ms, which is coarser than the whole policy-eval budget: every observation landed in the first
// bucket and histogram_quantile() interpolated P99 to ~4.95ms regardless of the true value.
var (
	// policyEvalBuckets: 5µs → 1s. L1-hit evaluations complete in microseconds (no Redis on the
	// request path); L1 misses include one Redis GET. The 5ms SLO is a boundary.
	policyEvalBuckets = []float64{
		0.000005, 0.00001, 0.000025, 0.00005, 0.0001, 0.00025, 0.0005,
		0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1,
	}

	// redisBuckets: 50µs → 2.5s. Loopback Redis round-trips are ~100µs–1ms; 10ms is a boundary.
	redisBuckets = []float64{
		0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005,
		0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5,
	}

	// overheadBuckets: 1µs → 100ms. The gateway's own share of a request is microseconds; the
	// upper buckets catch loop stalls and runtime pauses.
	overheadBuckets = []float64{
		0.000001, 0.0000025, 0.000005, 0.00001, 0.000025, 0.00005, 0.0001, 0.00025, 0.0005,
		0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1,
	}
)

func init() {
	// The Go runtime's own latency, next to the gateway's: stop-the-world pauses (GC and other)
	// and how long runnable goroutines wait for a CPU.
	prometheus.Unregister(collectors.NewGoCollector())
	prometheus.MustRegister(collectors.NewGoCollector(collectors.WithGoCollectorRuntimeMetrics(
		collectors.GoRuntimeMetricsRule{Matcher: regexp.MustCompile(`^/sched/(pauses/total/(gc|other)|latencies):seconds$`)},
	)))
}

var (
	PolicyEvalDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "metergate_policy_eval_duration_seconds",
		Help:    "Time spent evaluating the rate limit policy",
		Buckets: policyEvalBuckets,
	}, []string{"route_id", "plan"})

	// GatewayOverhead is the time a request spends in MeterGate itself, upstream time excluded.
	GatewayOverhead = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "metergate_gateway_overhead_seconds",
		Help:    "Latency MeterGate adds to a request: request head to first upstream write, plus response head to first client write",
		Buckets: overheadBuckets,
	})

	Requests = promauto.NewCounter(prometheus.CounterOpts{
		Name: "metergate_requests_total",
		Help: "Request heads parsed by the Data Plane",
	})

	RedisOperationDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "metergate_redis_operation_duration_seconds",
		Help:    "Time spent on Redis operations",
		Buckets: redisBuckets,
	}, []string{"operation"})

	PolicyDecisions = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "metergate_policy_decisions_total",
		Help: "Total number of policy decisions",
	}, []string{"decision", "reason", "route_id", "plan"})

	CacheOperations = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "metergate_cache_operations_total",
		Help: "Total number of cache operations",
	}, []string{"cache_level", "result"})

	// Children made once: WithLabelValues hashes the labels and locks the vec on every call.
	CacheL1Hit  = CacheOperations.WithLabelValues("L1", "hit")
	CacheL1Miss = CacheOperations.WithLabelValues("L1", "miss")
	CacheL2Hit  = CacheOperations.WithLabelValues("L2", "hit")
	CacheL2Miss = CacheOperations.WithLabelValues("L2", "miss")
)

// DataplaneInfo is a constant-1 "info" metric (Prometheus build_info pattern) naming the I/O engine
// in use, so dashboards can label series and tooling can check how the Data Plane started.
var DataplaneInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "metergate_dataplane_info",
	Help: "Data Plane runtime settings; the value is always 1",
}, []string{"io_engine"})

// SetDataplaneInfo replaces the info series (tests start several engines in one process).
func SetDataplaneInfo(ioEngine string) {
	DataplaneInfo.Reset()
	DataplaneInfo.WithLabelValues(ioEngine).Set(1)
}

var lastRateLimitAggregation atomic.Int64

// RateLimitAggregationAge shows how stale the global rate-limit sums are. It grows while Redis is
// unreachable; the Data Plane keeps enforcing with the last known sums plus local counts.
var RateLimitAggregationAge = promauto.NewGaugeFunc(prometheus.GaugeOpts{
	Name: "metergate_ratelimit_aggregation_age_seconds",
	Help: "Seconds since the rate-limit aggregator last refreshed global sums from Redis",
}, func() float64 {
	t := lastRateLimitAggregation.Load()
	if t == 0 {
		return 0
	}
	return time.Since(time.Unix(0, t)).Seconds()
})

// MarkRateLimitAggregated records a successful aggregation round.
func MarkRateLimitAggregated(t time.Time) { lastRateLimitAggregation.Store(t.UnixNano()) }

var overloadLimiter atomic.Pointer[overload.Limiter]

// TrackOverload points the overload metrics at l; nil (shedding off) reports zeros.
func TrackOverload(l *overload.Limiter) { overloadLimiter.Store(l) }

func fromLimiter(f func(*overload.Limiter) float64) func() float64 {
	return func() float64 {
		if l := overloadLimiter.Load(); l != nil {
			return f(l)
		}
		return 0
	}
}

var (
	_ = promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "metergate_overload_inflight",
		Help: "Requests holding an overload limiter slot",
	}, fromLimiter(func(l *overload.Limiter) float64 { return float64(l.Inflight()) }))

	_ = promauto.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "metergate_overload_concurrency_limit",
		Help: "Adaptive concurrency limit; 0 when shedding is off",
	}, fromLimiter(func(l *overload.Limiter) float64 { return float64(l.Limit()) }))

	_ = promauto.NewCounterFunc(prometheus.CounterOpts{
		Name: "metergate_overload_shed_total",
		Help: "Requests answered 503 by the overload limiter",
	}, fromLimiter(func(l *overload.Limiter) float64 { return float64(l.Shed()) }))
)

// XDP shield packet counters, read from the BPF per-CPU map at scrape time.
var xdpStats atomic.Pointer[func() (passed, dropped uint64, err error)]

// TrackXDP points metergate_xdp_packets_total at stats; nil (shield off) exports nothing.
func TrackXDP(stats func() (passed, dropped uint64, err error)) {
	if stats == nil {
		xdpStats.Store(nil)
		return
	}
	xdpStats.Store(&stats)
}

type xdpCollector struct{ desc *prometheus.Desc }

func (c xdpCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c xdpCollector) Collect(ch chan<- prometheus.Metric) {
	f := xdpStats.Load()
	if f == nil {
		return
	}
	passed, dropped, err := (*f)()
	if err != nil {
		ch <- prometheus.NewInvalidMetric(c.desc, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, float64(passed), "pass")
	ch <- prometheus.MustNewConstMetric(c.desc, prometheus.CounterValue, float64(dropped), "drop")
}

func init() {
	prometheus.MustRegister(xdpCollector{prometheus.NewDesc(
		"metergate_xdp_packets_total",
		"TCP packets to the proxy port the XDP shield passed or dropped",
		[]string{"action"}, nil,
	)})
}
