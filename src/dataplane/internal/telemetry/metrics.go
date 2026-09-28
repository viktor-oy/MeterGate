package telemetry

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Bucket layouts are sized to the latency each metric actually exhibits. prometheus.DefBuckets starts
// at 5ms, which is coarser than the whole policy-eval budget: every observation landed in the first
// bucket and histogram_quantile() interpolated P99 to ~4.95ms regardless of the true value.
var (
	// policyEvalBuckets: 5µs → 1s. L1-hit evaluations complete in microseconds; allowed requests
	// include one synchronous Redis INCR (sub-millisecond on a healthy link). The 5ms SLO is a boundary.
	policyEvalBuckets = []float64{
		0.000005, 0.00001, 0.000025, 0.00005, 0.0001, 0.00025, 0.0005,
		0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1,
	}

	// redisBuckets: 50µs → 2.5s. Loopback Redis round-trips are ~100µs–1ms; the 10ms INCR SLO is a boundary.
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

// DataplaneInfo is a constant-1 "info" metric (Prometheus build_info pattern) exposing runtime flags
// on the internal metrics port, so tooling such as the load test can verify how the Data Plane was
// started without reaching into its process environment.
var DataplaneInfo = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: "metergate_dataplane_info",
	Help: "Data Plane runtime flags; the value is always 1",
}, []string{"disable_zero_alloc"})
