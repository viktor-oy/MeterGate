# Benchmarking

## Load Testing & SLO Validation

`make load-test` drives sustained traffic at the Data Plane (`scripts/benchmark/loadtest.go`) and validates the SLOs from `infra/prometheus/prometheus-alerts.yaml` (policy eval P99 < 5ms, Redis `INCR` P99 < 10ms). The API key is read from `seed.json` automatically; the Control Plane must have published it to Redis (`make dev` or `make infra-up`), otherwise every request is a 401.

```bash
make load-test                                   # 3000 QPS for 30s, 50 workers
make load-test QPS=5000 DURATION=60s CONCURRENCY=100
make load-test CHAOS=true                        # every request sends the chaos header ([chaos engineering](../../src/dataplane/README.md#chaos-engineering-zero-allocation-vs-heap-buffers))
make load-test UPSTREAM_WAIT=200ms CONCURRENCY=100   # overload scenario ([load shedding](../../src/dataplane/README.md#adaptive-load-shedding-aimd))
```
Short names (`QPS`, `DURATION`, `CONCURRENCY`, `CHAOS`, `UPSTREAM_WAIT`) and `LOAD_TEST_*` names are both accepted. The report prints to the terminal and is written to `docs/benchmark_report.md` (`--report=` to change or skip). How to read it:
- **SLOs cover this run only.** The Data Plane's histograms are cumulative since boot, so the tool scrapes `/metrics` before and after the run and uses the difference. Each SLO line shows the interpolated P99, the bucket it lies in, and the sample count `n`. Zero samples is reported as **NO DATA** and fails the exit code, rather than passing as P99 = 0.
- **The Redis `INCR` SLO now reports NO DATA, as expected.** The Data Plane no longer sends `INCR` ([two-tier aggregation](architecture.md#two-tier-quota-aggregation-redis-off-the-request-path)); its Redis traffic is the aggregator's pipeline (`operation="PIPELINE_INCRBY"`). The alert and SLO will be replaced when the load test is finalised (todo), so until then the overall result reads INCOMPLETE.
- **Offered load is honest.** A 1ms pacer computes how many requests are owed from elapsed time. When every worker is busy, owed requests are counted as **Skipped (busy)** and a warning says the generator, not the Data Plane, is the limit. Raise `CONCURRENCY` or lower `QPS`.
- **Every outcome is counted:** 200, 429, 401/403, other status codes (e.g. 502 when the upstream is unreachable, 503 when shed) and **No response** (transport errors, with the first error message).
- **Overload control section:** 503s seen by the client, the `metergate_overload_shed_total` delta, the concurrency limit's range (sampled only with `UPSTREAM_WAIT`), 2xx goodput per second and 2xx P99.
- Response bodies are drained so connections are reused. Without that, every request opens a new TCP connection and macOS runs out of ephemeral ports (~16k) within seconds.
