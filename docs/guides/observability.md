# Observability

## Observability Philosophy

Logs go to stdout and nowhere else: no log files, no tracing, no log shipper. Routing them is the execution environment's job (Docker, Kubernetes), as in a twelve-factor app. The Data Plane writes structured JSON with `slog`; the Control Plane uses Nest's default logger, which writes plain text. `LOG_LEVEL` (`debug`, `info`, `warn` or `error`; default `info`) sets the threshold for both, and compose passes it through from your shell (`LOG_LEVEL=debug make infra-up`). An unknown value stops either plane at startup.

Only the Data Plane exports metrics. The Control Plane has none yet.

## Endpoints

- **Prometheus Metrics:** [http://localhost:6060/metrics](http://localhost:6060/metrics) (Exposed by the Go Data Plane)
- **Go pprof Profiling:** [http://localhost:6060/debug/pprof](http://localhost:6060/debug/pprof) (Exposed by the Go Data Plane)
- **Probes:** [http://localhost:6060/health](http://localhost:6060/health) (liveness) and [http://localhost:6060/ready](http://localhost:6060/ready) (readiness, pings Redis); see [fail-fast boot](architecture.md#crash-only--fail-fast-data-plane-boot)
- **Grafana Dashboard:** [http://localhost:3001](http://localhost:3001) (Default Credentials: admin / admin). Four panels, each backing one claim; see [the dashboard](#dashboard-four-panels-each-backing-one-claim).

To put a little traffic on the dashboard, run `make test-telemetry`. To move every panel, run the [load test](../../README.md#load-testing) scenarios; the [README](../../README.md#benchmarks) shows the dashboard during three of them.

## Latency Histogram Resolution

`prometheus.DefBuckets` start at 5ms, which is as wide as the whole policy-eval SLO: every evaluation landed in the first bucket, and `histogram_quantile()` reported P99 ≈ 4.95ms whatever the true value was. Histograms use buckets sized to what they measure, and each SLO threshold sits exactly on a bucket boundary, so the pass/fail verdict is exact even though the reported P99 is interpolated:
- `metergate_policy_eval_duration_seconds`: 5µs → 1s.
- `metergate_redis_operation_duration_seconds`: 50µs → 2.5s.
- `metergate_gateway_overhead_seconds`: 1µs → 100ms.

The Go runtime's latency histograms (`go_sched_*`) are exported by client_golang with only 8 buckets, a factor of about 11 apart (64ns … 117ms), so their p99s are coarse. All of them share the same bounds, which is what lets the dashboard add them together.

## Dashboard: Four Panels, Each Backing One Claim

Grafana (`infra/grafana/dashboards/metergate.json`, `http://localhost:3001`, admin/admin) has an `$instance` selector, and each legend carries the instance's `io_engine`.

| Panel | Series | Claim |
|---|---|---|
| Gateway latency vs Go runtime (p99, log scale) | Gateway overhead; stop-the-world pauses (GC + other); scheduler latency; pauses + scheduler | MeterGate adds microseconds, and its tail sits below the Go runtime's own; the chaos header pushes the lines together |
| Allocations per request | `rate(go_memstats_mallocs_total) / rate(metergate_requests_total)`, with req/s | Zero-allocation hot path |
| Overload control | In flight and concurrency limit; shed/s as bars | [Adaptive shedding](../../src/dataplane/README.md#adaptive-load-shedding-aimd) |
| XDP shield | XDP drops/s vs 401/s | Repeat offenders are dropped in the kernel ([XDP shield](../../src/dataplane/README.md#xdp-shield-repeat-401-offenders-dropped-in-the-kernel)) |

**Gateway overhead** is (first upstream write − request head) + (first client write − response head): the time a request spends in MeterGate, with upstream time and body transfer left out. A request the gateway answers itself (401, 429, 503) counts head → first write; upstream failures aren't counted. The start points are the loop's timestamp for the read that brought the data, and the end points are fresh clock reads: the reactor reads and writes in one pass, so loop timestamps alone would measure zero.

Panel 2 includes background work in its numerator: the aggregator (~500 allocations/s) and every `/metrics` scrape (~2,300 each). Read it under load. That is also why the load test samples the concurrency limit (a scrape every 250ms) only in the overload scenario.

GC assist doesn't appear in panel 1: assist makes an allocating goroutine do marking work, which Go reports as CPU time (`/cpu/classes/gc/mark/assist:cpu-seconds`), not as latency. With ≈ 0 allocations per request the loop threads don't trigger it; an assist-CPU series is on the todo list.
