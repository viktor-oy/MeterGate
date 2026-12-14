# MeterGate

MeterGate is a production-grade, high-performance API metering and quota enforcement gateway. It demonstrates FAANG-level engineering standards by strictly separating management operations from the high-velocity data path.

## System Architecture

```mermaid
graph TB
    subgraph "Docker Compose Cluster"
        subgraph "Sample App"
            WEB["React Client<br/>(sample-app/web)"]
            API["Laravel GraphQL API<br/>(sample-app/api)"]
        end

        subgraph "MeterGate Control Plane (NestJS)"
            SWAGGER["/docs — OpenAPI REST<br/>(DevOps & IaC)"]
            GQL["/graphql — GraphQL Playground<br/>(Dashboard Queries)"]
            CRUD["Tenant / Key / Plan CRUD"]
            PG["PostgreSQL<br/>(Source of Truth)"]
            SYNC["State Sync Publisher"]
        end

        subgraph "MeterGate Data Plane (Go)"
            HANDLER["net/http Handler<br/>Proxy & /v1/check"]
            POLICY["Policy Engine<br/>(Zero-Alloc Hot Path)"]
            L1["L1 Sharded Map"]
            RL["Rate Limiter<br/>(atomic counters + Redis)"]
        end

        REDIS["Redis<br/>(L2 Cache + Rate Limits)"]

        WEB -- "Proxy Mode" --> HANDLER
        HANDLER --> POLICY
        POLICY --> L1
        POLICY --> RL
        RL --> REDIS
        SYNC --> REDIS
        CRUD --> PG
        HANDLER -- "Proxy Forward" --> API
    end
```

The architecture is split into two distinct planes:

1. **Control Plane (NestJS):**
- Exposes both OpenAPI REST (Swagger at `/docs`) and GraphQL (`/graphql`) sharing the exact same underlying services.
- Acts as the single source of truth for Tenant, Plan, and API Key metadata.
- **Leader-Elected Cache Syncing**: Asynchronously publishes authoritative cache states (Tenants/Keys) to the Redis L2 cluster. Uses a Redis Distributed Lock (`SET NX EX`) to ensure only one Control Plane node executes the heavy database sweep, preventing stampedes in horizontally scaled, multi-replica clusters.
2. **Data Plane (Go 1.27):** A highly concurrent, zero-allocation reverse proxy that sits on the hot path. It validates API keys and enforces distributed rate limits at over 50,000 QPS using local L1 caches and a sharded Redis L2 topology.

### Synchronisation Contract (Control Plane → Data Plane)

| Data | Redis Key Pattern | Written By | Read By |
|---|---|---|---|
| API key validation cache | `apikey:{hash}` | Control Plane | Data Plane L2 lookup |
| Plan configuration (shard info) | `metergate:plan:{planCode}` | Control Plane | Data Plane (topology aware) |
| Rate limit counters | `metergate:rate:{tenant}:{route}:{plan}:{window}` | Data Plane (Lua INCR) | Data Plane |

## Engineering Decisions & Trade-offs

### 1. Dual-Protocol Control Plane API

The NestJS Control Plane serves two distinct audiences using the exact same underlying service logic:

- **OpenAPI REST (`/docs`):** Optimised for DevOps, CI/CD automation, and Infrastructure-as-Code (Terraform/Pulumi). We intentionally avoided building a React "Admin Dashboard" because elite infrastructure products manage state via code, not clicks.
- **GraphQL (`/graphql`):** Optimised for the Traffic Simulator UI to prevent data over-fetching when querying nested Tenant and Plan data.

### 2. Plan-Based Key Salting

Each plan in `infra/metergate.yml` declares a `shardCount` property (e.g., `free: 1`, `starter: 3`). This enables the Data Plane to distribute high-velocity Enterprise traffic across multiple Redis salt buckets (`shard_0`..`shard_N`), preventing single-key hotspot contention on the Redis cluster.

### 3. Observability Philosophy

All structured logs are written exclusively to stdout in JSON format. There is no OpenTelemetry SDK, file-based logging, or external tracing infrastructure. This decision keeps the Control Plane dependency-free and aligns with twelve-factor app principles where log routing is the responsibility of the execution environment (Docker, Kubernetes).

### 4. Strict Configuration Validation

The system uses Zod schemas to validate `infra/metergate.yml` at boot time. If any required configuration (plan definitions, route tables, cache TTLs) is missing or malformed, the service immediately panics with a descriptive error rather than silently falling back to defaults.

### 5. Deterministic Development Environment (`mise`)

To guarantee environment reproducibility, we use `mise` to lock Node.js and Go compiler versions in `.mise.toml`. The `Makefile` dynamically injects `mise x --` into all build/test commands. This is a principal-level safeguard: it ensures developers inherently use the correct runtimes if `mise` is installed, while gracefully degrading to global tooling if it is not, avoiding hard vendor lock-in.

### 6. Two-Tier Quota Aggregation & Zero-Allocation TTL Pipeline

To avoid blocking the Go Data Plane hot-path on Redis roundtrips for global rate limit sums, we implemented a Two-Tier system:
1. **Tier 1 (Fast-Path Hot Loop)**: The Data Plane evaluates limits purely against a cache-line padded, 32-sharded local L1 memory store (`sumShards`), ensuring quota decisions complete in sub-millisecond time with zero network I/O. It then fires an atomic `INCR` to a randomly chosen salt bucket in Redis using pooled byte buffers (`sync.Pool`), guaranteeing zero heap allocations on the hot path.
2. **Tier 2 (Background Sync & Asynchronous TTL Pipeline)**: An asynchronous background worker polls every `100ms`:
   - Aggregates the global sum across all salt buckets (`shard_0`..`shard_N`) and publishes the authoritative count to the local L1 cache.
   - **Out-of-Band TTL Pipeline**: Setting key expiration on the hot path via `EXPIRE` or Lua scripts violates zero-allocation constraints due to `go-redis` pipeline/interface heap boxing. Instead, the background aggregator detects newly active salt shards and pipelines `EXPIRE` commands out-of-band. An in-memory bitmask (`ExpiredShards uint64`) ensures each active shard receives an idempotent `EXPIRE` at most once per time window.
   - **Memory Leak Protection**: Inactive routes with 60 consecutive seconds of zero traffic (600 idle ticks) are automatically evicted from `targetShards`, `sumShards`, and the aggregator's thread-local `shadowMap`, eliminating memory leaks for ephemeral tenants. Eviction re-checks the target under the write lock, so a route re-registered by a request after the aggregator's snapshot is never evicted (which would leave that request's key without a TTL).
   - **Rollover Sweep Retention**: Pending previous-window `EXPIRE` sweeps (`PrevExpireWindows`) are cleared only for targets whose sweep was actually in the pipeline that succeeded. A target skipped for a tick because its Redis read failed keeps its pending sweep, instead of having it wiped by another target's successful pipeline.



## Data Plane Design Principles

### 7. Quorum Write Fencing

The production topology utilizes a Native 3-Shard Redis Cluster (1M + 2R = 9 nodes). To eliminate the possibility of split-brain during a network partition (where the Data Plane might artificially reset rate limit quotas if a Master disconnects from its Replicas), we strictly enforce Quorum Write Fencing using `min-replicas-to-write: 1` and `min-replicas-max-lag: 5` on the Redis infrastructure layer.

### 8. Crash-Only / Fail-Fast Data Plane Boot
The Go Data Plane follows a strict Fail-Fast philosophy. On startup, it actively attempts to resolve the Redis cluster topology. If the cluster is unreachable or misconfigured, the process panics and exits immediately. This allows Docker Compose or Kubernetes Liveness Probes to cleanly isolate or restart the nodes without silently dropping traffic or returning ambiguous 5xx errors.

### 9. Organic Chaos Engineering (GC Tuning)
To mathematically prove the value of our Zero-Allocation hot path, the Data Plane includes a chaos engineering flag: `DISABLE_ZERO_ALLOC=true`. Rather than synthetically inflating memory with fake byte arrays, this flag organically strips away `sync.Pool` buffer pooling from the underlying `httputil.ReverseProxy`. This forces the Go standard library to naturally allocate and garbage-collect `io.Copy` buffers on the heap for every single proxy request, authentically simulating the performance degradation experienced by legacy proxy architectures. In Grafana, the **GC & Allocation Pressure vs. Policy Latency (P99)** compound panel plots `P99 Policy Eval Latency` (left axis, seconds) against `GC Pause Time (% of wall clock)` and `Heap Allocation Rate` (right axes, percent and bytes/s) to visualize this correlation directly alongside the single-metric panels.

**Chaos is a startup flag, not a request header.** There is deliberately no client-controllable fault-injection header: a header that degrades the proxy would be a denial-of-service lever in production. Instead the flag is set when the Data Plane boots, and is exposed read-only on the internal metrics port as `metergate_dataplane_info{disable_zero_alloc="true|false"} 1` (the Prometheus `build_info` pattern), so tooling can verify how the running process was started.

`make load-test CHAOS=true` uses that metric as a preflight:
- If the Data Plane already reports `disable_zero_alloc="true"`, the run starts.
- Otherwise it explains what a restart does and asks `[y/N]`. On `y` it runs `DISABLE_ZERO_ALLOC=true make dev OVERRIDE=1` in the background (its own session, so Ctrl+C on the load test does not stop it), logs to `$TMPDIR/metergate-dev-chaos.log` (`--dev-log` to change), and waits up to 3 minutes for the metric to flip. The restart kills whatever listens on :3000 and :8080, re-runs `infra-deps-up` (including `prisma db push --accept-data-loss` and the seed), and leaves the dev environment running after the load test exits.
- It refuses instead of asking when stdin is not a terminal (CI), and when :8080 belongs to a container runtime's port forwarder (Colima, Docker Desktop, ...), because `OVERRIDE=1` would kill the forwarder. For the containerised Data Plane, set `DISABLE_ZERO_ALLOC=true` on the `dataplane` service in `infra/docker-compose.common.yml` instead.
- In chaos mode an SLO breach does not fail the exit code (the breach is the point).

Natively, `make dev DISABLE_ZERO_ALLOC=true` also works: `scripts/dev.sh` forwards the flag (default `false`) to the Data Plane explicitly. The flag only affects requests that are **allowed and proxied**, so the GC panels move only when traffic passes the rate limit and the upstream is reachable.

### 10. Binary Blackbox Integration Testing
Integration tests in the Go Data Plane do not rely on mock HTTP handlers. We strictly utilize a Binary Blackbox approach: the `go test` suite actively compiles the Data Plane to an executable binary, boots a mock HTTP upstream, seeds a live Redis container, and runs the binary via `os/exec`. This guarantees 100% production parity for boundary tests, allowing us to verify the Proxy Mode (`/*`) under identical constraints.

### 11. Pre-Warmed Redis Connection Pool
Every allowed request performs one synchronous Redis `INCR`, so a request that has to open a new TCP connection pays the handshake on its critical path. Measured locally (Redis via Colima's port forward), a burst of 50 concurrent `INCR`s took p50 32ms / p99 43ms on a cold go-redis pool versus p99 ≈ 2ms on a warm one. Like a database pool's minimum size, the Data Plane therefore keeps a warm floor of connections:

| Env var | Default | Meaning |
|---|---|---|
| `REDIS_POOL_SIZE` | `10 × GOMAXPROCS` (go-redis default) | Max connections per Redis node |
| `REDIS_MIN_IDLE_CONNS` | `REDIS_POOL_SIZE / 2` | Warm floor, pre-dialled at boot and topped up on every checkout (`0` disables) |

- **Boot:** `InitRedisClient` waits up to 2s for the floor to be dialled before the Data Plane serves, and logs `Redis connection pool warmed`. In cluster mode, per-node pools appear as slots are discovered, so the floor may only be partly reached at boot; that is logged, not fatal.
- **`ConnMaxIdleTime = -1` whenever the floor is enabled.** go-redis otherwise drops connections idle for 30 minutes, and does so lazily at checkout, so the first burst after a quiet period would discard the warm floor and dial inline anyway. Dead sockets are still caught by go-redis's checkout health check and by TCP keepalive.
- **Cost:** one socket per connection on each side and one Redis client slot each (Redis `maxclients` defaults to 10,000), multiplied by Data Plane replicas and Redis cluster nodes. A Redis server `timeout`, or a load balancer that closes idle connections, causes background reconnects, not request-path dials.

### 12. Latency Histogram Resolution
`prometheus.DefBuckets` start at 5ms, which is as wide as the whole policy-eval SLO: every evaluation landed in the first bucket, and `histogram_quantile()` reported P99 ≈ 4.95ms whatever the true value was. The SLO histograms use buckets sized to what they measure, and each SLO threshold sits exactly on a bucket boundary, so the pass/fail verdict is exact even though the reported P99 is interpolated:
- `metergate_policy_eval_duration_seconds`: 5µs → 1s.
- `metergate_redis_operation_duration_seconds`: 50µs → 2.5s.
- `metergate_proxy_upstream_duration_seconds` keeps `DefBuckets` (upstream latency is milliseconds to seconds).

### 13. Escape-Analysis Gate on Go 1.25+
`make check-escapes` fails the build when `-gcflags=-m` reports a heap escape in a hot-path package. Since Go 1.25 the compiler also prints `append escapes to heap` for every `append` whose growth path would allocate, including appends into a pooled buffer that never grows in practice. `.escapeignore` skips that one message. Allocation-free behaviour is instead asserted at runtime with `testing.AllocsPerRun` (for example `TestFormatRateLimitKey_ZeroAlloc`); those tests skip under `-race`, where `sync.Pool` drops items on purpose.

## Local Development

MeterGate uses `.mise.toml` to strictly lock development tooling versions. Ensure you have `mise` installed, then run `mise install` to provision Go 1.27.1 and Node.js.

### Starting the Stack

```bash
# Boot the entire infrastructure stack in Docker (Databases, Control Plane, Data Plane)
make infra-up

# Force a rebuild of the Docker images before booting (if dependencies changed)
make infra-up BUILD=1
```

### Scaling & Clustering

MeterGate supports full native and Docker-based clustering to test distributed behaviors (e.g. Rate Limit Aggregation). You can scale the Control Plane and Data Plane using environment variables.

```bash
# Boot 3 Control Planes and 3 Data Planes via Docker Compose
CP_REPLICAS=3 DP_REPLICAS=3 make infra-up

# Run the Blackbox Smoke Test suite against a native 3x3 cluster
CP_REPLICAS=3 DP_REPLICAS=3 make smoke-test
```
*Note: In Docker, ports are mapped dynamically (e.g. 8080-8085). In Native (`smoke-test`), the script dynamically increments and tests all individual host ports.*

Setting `CP_REPLICAS > 1` or `DP_REPLICAS > 1` will automatically evaluate `CLUSTER_MODE=1` in the Makefile. This provisions a full Redis Cluster and injects `REDIS_CLUSTER_MODE=true` to switch the Control Plane's `ioredis` client into cluster-aware routing.

### Native Development Workflow
```bash
# Boots only Redis & Postgres in Docker, and runs the Go and NestJS services natively
make dev

# If you have zombie processes holding ports 3000 or 8080, you can forcefully kill them:
make dev OVERRIDE=1
```

### Running Tests

```bash
# Execute unit, integration, and blackbox smoke tests across both planes
make test
```

### API Documentation

- **Swagger UI:** [http://localhost:3000/docs](http://localhost:3000/docs)
  *(Note: You can use the Swagger UI to interactively test the system by dynamically provisioning new Tenants and API Keys).*
- **OpenAPI JSON:** [http://localhost:3000/docs-json](http://localhost:3000/docs-json)
- **GraphQL Playground:** [http://localhost:3000/graphql](http://localhost:3000/graphql)
### Observability

- **Prometheus Metrics:** [http://localhost:6060/metrics](http://localhost:6060/metrics) (Exposed by the Go Data Plane)
- **Go pprof Profiling:** [http://localhost:6060/debug/pprof](http://localhost:6060/debug/pprof) (Exposed by the Go Data Plane)
- **Grafana Dashboard:** [http://localhost:3001](http://localhost:3001) (Default Credentials: admin / admin). Panels: **GC & Allocation Pressure vs. Policy Latency (P99)**, **Policy Eval vs. Upstream Latency (P99)**, **Go Runtime: Heap Allocation**, **Redis L2 Latency (P99)**, **Data Plane Throughput (QPS)** and **Cache Operations Rate**. Every panel declares its unit (seconds, bytes, bytes/s, % of wall clock, requests/s, ops/s). The two latency panels use a log10 scale so microsecond policy evaluations and second-scale upstream calls are readable together, and dashed lines mark the SLOs (policy eval 5ms, Redis `INCR` 10ms).

To populate the Grafana dashboard with traffic, run the simple load generator:
```bash
make test-telemetry
```

### Load Testing & SLO Validation

`make load-test` drives sustained traffic at the Data Plane (`scripts/benchmark/loadtest.go`) and validates the SLOs from `infra/prometheus/prometheus-alerts.yaml` (policy eval P99 < 5ms, Redis `INCR` P99 < 10ms). The API key is read from `seed.json` automatically.

```bash
make load-test                                   # 3000 QPS for 30s, 50 workers
make load-test QPS=5000 DURATION=60s CONCURRENCY=100
make load-test CHAOS=true                        # see "Organic Chaos Engineering" above
```
Short names (`QPS`, `DURATION`, `CONCURRENCY`, `CHAOS`) and `LOAD_TEST_*` names are both accepted. The report prints to the terminal and is written to `docs/benchmark_report.md` (`--report=` to change or skip). How to read it:
- **SLOs cover this run only.** The Data Plane's histograms are cumulative since boot, so the tool scrapes `/metrics` before and after the run and uses the difference. Each SLO line shows the interpolated P99, the bucket it lies in, and the sample count `n`. Zero samples is reported as **NO DATA** and fails the exit code, rather than passing as P99 = 0.
- **Offered load is honest.** A 1ms pacer computes how many requests are owed from elapsed time. When every worker is busy, owed requests are counted as **Skipped (busy)** and a warning says the generator, not the Data Plane, is the limit. Raise `CONCURRENCY` or lower `QPS`.
- **Every outcome is counted:** 200, 429, 401/403, other status codes (e.g. 502 when the upstream is unreachable) and **No response** (transport errors, with the first error message).
- Response bodies are drained so connections are reused. Without that, every request opens a new TCP connection and macOS runs out of ephemeral ports (~16k) within seconds.
- With the demo `free` plan (6 requests/minute) almost every request is a 429, so very few requests reach Redis `INCR`: its P99 then rests on a few dozen samples taken in bursts at each window start.
  