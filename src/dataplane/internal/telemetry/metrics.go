package telemetry

import (
	"sync/atomic"
	"time"

	"github.com/anahvictoronyedikachi/metergate/src/dataplane/internal/overload"
	"github.com/prometheus/client_golang/prometheus"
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
)

var (
	PolicyEvalDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "metergate_policy_eval_duration_seconds",
		Help:    "Time spent evaluating the rate limit policy",
		Buckets: policyEvalBuckets,
	}, []string{"route_id", "plan"})

	ProxyUpstreamDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "metergate_proxy_upstream_duration_seconds",
		Help:    "Time spent waiting for the upstream API to respond",
		Buckets: prometheus.DefBuckets,
	}, []string{"route_id", "plan"})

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
