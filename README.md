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

*The diagram predates the event-loop Data Plane and is being redrawn; §14–§17 describe the current design.*

The architecture is split into two distinct planes:

1. **Control Plane (NestJS):**
- Exposes both OpenAPI REST (Swagger at `/docs`) and GraphQL (`/graphql`) sharing the exact same underlying services.
- Acts as the single source of truth for Tenant, Plan, and API Key metadata.
- **Leader-Elected Cache Syncing**: Asynchronously publishes authoritative cache states (Tenants/Keys) to the Redis L2 cluster. Uses a Redis Distributed Lock (`SET NX EX`) to ensure only one Control Plane node executes the heavy database sweep, preventing stampedes in horizontally scaled, multi-replica clusters.
2. **Data Plane (Go 1.27):** A reverse proxy built on its own event loops (io_uring or epoll on Linux, kqueue on macOS) with no `net/http` on the traffic path. It validates API keys and enforces distributed rate limits from in-memory state, so Redis is never on the request path, and a request costs about zero heap allocations. An XDP program drops clients that keep failing authentication, and an adaptive concurrency limit sheds load before a slow upstream backs requests up.

### Synchronisation Contract (Control Plane → Data Plane)

| Data | Redis Key Pattern | Written By | Read By |
|---|---|---|---|
| API key validation cache | `metergate:cache:apikey:{sha256(secret:key)}` | Control Plane | Data Plane, on an L1 miss (off the event loop) |
| Plan configuration (shard info) | `metergate:plan:{planCode}` | Control Plane | Not read: the Data Plane takes plans from `infra/metergate.yml` |
| Rate limit counters | `metergate:rate:{tenant}:{route}:{window}:{salt}` | Data Plane aggregator (`INCRBY` + `EXPIRE` in one `MULTI`, every 100ms) | Data Plane aggregator (`GET` of every salt shard) |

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

### 6. Two-Tier Quota Aggregation (Redis Off the Request Path)

A request never waits on Redis. The two tiers split the work:

1. **Request path (memory only).** Each (tenant, route) has a state of atomics: the last global sums for the previous and current window, and local `pending` counts split by window parity. The decision is a sliding-window estimate,
   `estimate = prev × (time left in window / window) + current + pending`,
   admitted with a compare-and-swap on `pending`. No locks, no I/O. Admission is exact per instance; across instances the error is bounded by one aggregator tick of traffic. A sliding window removes the 2× burst a fixed window allows at its boundary, and gives real `X-RateLimit-Remaining`, `X-RateLimit-Reset` and `Retry-After` values.
2. **Aggregator (every 100ms, one round trip).** It swaps out the pending counts and sends one `MULTI`/`EXEC` pipeline: `INCRBY` + `EXPIRE` on a random salt key of each window (so no key is left without a TTL), then a `GET` of every salt shard to read the global sums back. At a window rollover the current sum becomes `prev`.
   - **Flush failure:** the counts go back into `pending` and are sent next tick. An ambiguous failure may count twice, which errs on the side of limiting.
   - **Read failure (degraded mode):** the last known sums are kept, and enforcement continues on them plus local counts. `metergate_ratelimit_aggregation_age_seconds` shows how stale they are.
   - **Idle targets** (60s without traffic and nothing pending) are evicted; any counts still unflushed at eviction are flushed on later ticks first.

The round trip is timed as `metergate_redis_operation_duration_seconds{operation="PIPELINE_INCRBY"}` (or `PIPELINE_GET` when nothing was flushed).

## Data Plane Design Principles

### 7. Quorum Write Fencing

The production topology utilizes a Native 3-Shard Redis Cluster (1M + 2R = 9 nodes). To eliminate the possibility of split-brain during a network partition (where the Data Plane might artificially reset rate limit quotas if a Master disconnects from its Replicas), we strictly enforce Quorum Write Fencing using `min-replicas-to-write: 1` and `min-replicas-max-lag: 5` on the Redis infrastructure layer.

### 8. Crash-Only / Fail-Fast Data Plane Boot
The Go Data Plane follows a strict Fail-Fast philosophy at startup: an unreachable Redis, an invalid setting (`IO_ENGINE`, `IO_PIN_CPUS`, `OVERLOAD_*`, `SHIELD_*`, ports, upstream URL) or an XDP shield that cannot attach makes the process exit with a descriptive error. Orchestrators then restart or isolate it, rather than it serving traffic half-configured.

At runtime the probes are split. `GET /health` (liveness) does not touch Redis: the Data Plane keeps enforcing through a Redis outage (§6), so restarting it would only hurt. `GET /ready` (readiness) pings Redis, since new keys and fresh global sums need it.

### 9. Chaos Engineering: Zero-Allocation vs Heap Buffers
To show what the zero-allocation hot path buys, any request can opt out of it with the header `X-MeterGate-Chaos-Disable-Zero-Alloc: true`. That request gets two freshly allocated heap buffers (response and upstream) instead of the connection's pooled ones, the cost a typical proxy pays on every request. Measured:

| | Allocations / request | Gateway overhead p99 |
|---|---|---|
| Normal | 0.003–0.008 (in-process test, Linux io_uring/epoll) · 0.22 at 4000 req/s in Prometheus, mostly background work | 145µs |
| Chaos header | ≈ 2.0 · 2.25 | 219µs |

(Compose, io_uring, 2 CPUs, 4000 req/s from the macOS host.) The extra garbage also shows up as GC-driven latency: during a chaos run the overload limiter (§17) saw the latency inflation and lowered its limit from 256 to 43.

`make load-test CHAOS=true` sends the header on every request; no restart is needed, and an SLO breach does not fail the exit code (the breach is the point). `metergate_dataplane_info{io_engine="..."} 1` reports the running engine.

**Caveat:** a client-controlled header that makes the gateway allocate more is a lever an attacker could pull. The cost is bounded (two buffers per request, no amplification), but a production deployment would strip or disable it; that is on the todo list.

### 10. In-Process Integration Testing
Integration tests start MeterGate in-process through the same parameterless `app.New()` + `Run(ctx)` that `main` calls, configured only through environment variables (temporary config file, `IO_ENGINE`, port `0`). So the bootstrap under test is the production one, and the tests can seed Redis directly, read the app's addresses and engine, and count towards coverage. There is no mock upstream: every case runs against Redis and the `traefik/whoami` container (`?wait=` for a slow upstream, `/data` for chunked and oversized bodies, an unused port for a closed one).

One file (`src/dataplane/integration_test.go`, no OS build tags) runs every case once per engine the OS has: kqueue on macOS; io_uring and epoll on Linux. Only the two container addresses change per environment (`TEST_UPSTREAM_URL`, default `http://localhost:8000`; `REDIS_HOST`, default `localhost:6379`). Linux-only cases (XDP on `lo`, io_uring buffer starvation, CPU pinning, the io_uring → epoll fallback) skip elsewhere. `make test-dp-linux` runs the suite in the pinned Go image on the compose network, so it works from macOS too:
- `TEST_IO_URING=available` (privileged container): io_uring must work. `TEST_IO_URING=blocked` (Docker's default seccomp profile): `IO_ENGINE=auto` must fall back to epoll. Unset: unsupported io_uring subtests skip.
- `TEST_XDP=required`: the XDP tests fail instead of skipping without `CAP_BPF`/`CAP_NET_ADMIN`.

`make cover` fails when `engine`, `overload`, `policy` or `shield` is under 85% statement coverage on the current OS (unit + integration tests, generated bpf2go bindings excluded).

### 11. Pre-Warmed Redis Connection Pool
Redis is off the request path (§6), but two things still need connections quickly: the aggregator's round trip every 100ms, and the L1-miss lookups for keys not yet in memory, which a burst of new keys turns into concurrent `GET`s. On a cold go-redis pool those pay the TCP handshake: measured locally (Redis via Colima's port forward), 50 concurrent commands took p50 32ms / p99 43ms cold versus p99 ≈ 2ms warm. Like a database pool's minimum size, the Data Plane therefore keeps a warm floor of connections:

| Env var | Default | Meaning |
|---|---|---|
| `REDIS_POOL_SIZE` | `10 × GOMAXPROCS` (go-redis default) | Max connections per Redis node |
| `REDIS_MIN_IDLE_CONNS` | `REDIS_POOL_SIZE / 2` | Warm floor, pre-dialled at boot and topped up on every checkout (`0` disables) |

- **Boot:** `InitRedisClient` waits up to 2s for the floor to be dialled before the Data Plane serves, and logs `Redis connection pool warmed`. In cluster mode, per-node pools appear as slots are discovered, so the floor may only be partly reached at boot; that is logged, not fatal.
- **`ConnMaxIdleTime = -1` whenever the floor is enabled.** go-redis otherwise drops connections idle for 30 minutes, and does so lazily at checkout, so the first burst after a quiet period would discard the warm floor and dial inline anyway. Dead sockets are still caught by go-redis's checkout health check and by TCP keepalive.
- **Cost:** one socket per connection on each side and one Redis client slot each (Redis `maxclients` defaults to 10,000), multiplied by Data Plane replicas and Redis cluster nodes. A Redis server `timeout`, or a load balancer that closes idle connections, causes background reconnects, not request-path dials.

### 12. Latency Histogram Resolution
`prometheus.DefBuckets` start at 5ms, which is as wide as the whole policy-eval SLO: every evaluation landed in the first bucket, and `histogram_quantile()` reported P99 ≈ 4.95ms whatever the true value was. Histograms use buckets sized to what they measure, and each SLO threshold sits exactly on a bucket boundary, so the pass/fail verdict is exact even though the reported P99 is interpolated:
- `metergate_policy_eval_duration_seconds`: 5µs → 1s.
- `metergate_redis_operation_duration_seconds`: 50µs → 2.5s.
- `metergate_gateway_overhead_seconds`: 1µs → 100ms.

The Go runtime's latency histograms (`go_sched_*`) are exported by client_golang with only 8 buckets, a factor of about 11 apart (64ns … 117ms), so their p99s are coarse. All of them share the same bounds, which is what lets the dashboard add them together.

### 13. Escape-Analysis Gate on Go 1.25+
`make check-escapes` fails the build when `-gcflags=-m` reports a heap escape in a hot-path package (`policy`, `cache`, `engine`, `overload`). It builds for `GOOS=linux` and `GOOS=darwin`, so each OS's engine files are checked from any host. `.escapeignore` skips cold code (construction, engine selection, lifecycle files) and one message: since Go 1.25 the compiler also prints `append escapes to heap` for every `append` whose growth path would allocate, including appends into a pooled buffer that never grows in practice. Allocation-free behaviour is asserted at runtime too: `testing.AllocsPerRun` benchmarks, and the integration test that, on each engine, warms up with 2,000 requests, measures 10,000 more, subtracts what the idle process allocates over the same time, and fails at 0.2 allocations per request or more. The same run with the chaos header must reach at least 1.5, its two fresh buffers (the test skips under `-race`, where `sync.Pool` drops items on purpose).

### 14. I/O Engines: Own Event Loops, Thread-per-Core
The traffic path runs on MeterGate's own loops, selected by `IO_ENGINE` (`auto`, `io_uring`, `epoll`, `kqueue`). `auto` on Linux tries io_uring, then epoll; macOS has kqueue only. Every engine drives the same per-connection state machine (`internal/engine/conn.go`), which does no I/O itself.

**Thread-per-core.** One loop per `GOMAXPROCS`, each on a locked OS thread. Go ≥ 1.25 sets `GOMAXPROCS` from the container's CPU limit, so `cpus: "2"` in compose gives two loops with no extra library. `IO_PIN_CPUS=true` pins each loop thread to one CPU of the allowed set (`sched_setaffinity`). On Linux each loop has its own `SO_REUSEPORT` listener and the kernel spreads connections; macOS's `SO_REUSEPORT` doesn't balance, so its loops share one listener. Each loop owns its connections, buffers and upstream keep-alive pool, so the hot path takes no locks. A policy lookup that misses L1 runs on a goroutine and posts its result back to the loop's inbox (eventfd or `EVFILT_USER` wake-up, coalesced).

**epoll / kqueue (reactor).** Level-triggered (the choice Redis makes), non-blocking accept, read, write and connect. Backpressure: a connection stops reading while its writes are pending, in both directions. Each loop wakes at least every 100ms to enforce deadlines: upstream (`upstreamTimeoutMs` → 504), keep-alive idle 60s, request head 10s, client write 30s. A stale pooled upstream connection is retried once on a fresh one when the request can be resent.

**io_uring (kernel ≥ 6.1).** One ring per loop thread, created on that thread with `SINGLE_ISSUER | DEFER_TASKRUN | SUBMIT_ALL`, and one `io_uring_enter` per iteration (submit + wait, with a 100ms `EXT_ARG` timeout). Our own ~170-line binding issues the raw syscalls; the obvious Go library links `syscall.munmap` through `//go:linkname`, which Go ≥ 1.23's linker rejects.
- Multishot accept; multishot recv for clients from a provided buffer ring, so the kernel picks a buffer only when data arrives. Upstream reads are single-shot from a second buffer group, capped to the room left in the session, so parked client bytes can't starve upstream reads.
- Backpressure: once two client buffers are parked unread, the recv is cancelled until the session catches up. `ENOBUFS` puts the connection on a starved list, re-armed when buffers are returned or on the next tick.
- Sends go straight from session memory; a connection is reused only after its sends complete. `user_data` carries op, slot and a per-loop tag, so completions for a recycled slot are dropped.
- Closing goes through the ring: `ASYNC_CANCEL` (all ops on the fd) then `IORING_OP_CLOSE`. `IORING_OP_SHUTDOWN` was avoided because the kernel always hands it to an io-wq worker thread (`iou-wrk-*`), which also inherits a pinned loop's CPU; the suite ends with zero io-wq threads.
- **Fallback.** Before use, a throwaway ring is created with the real flags, and the needed opcodes, `EXT_ARG` and buffer rings are probed. Any failure (old kernel, `ENOSYS`, seccomp's `EPERM`) is logged and `auto` falls back to epoll.
- **Dev-only hack:** Docker's default seccomp profile blocks `io_uring_setup`, so the compose Data Plane runs with `seccomp=unconfined`. Without it the logs show `io_uring_setup: operation not permitted` and the engine is epoll. A profile that allows only the io_uring syscalls is the production fix (todo).

**Drain.** On shutdown each loop closes its listener and its idle upstream connections, lets in-flight requests finish with `Connection: close`, and exits when no connections remain or the 10s grace period ends.

Left out on purpose (see `docs/todo.md`): edge-triggered epoll, `EPOLLEXCLUSIVE`, busy polling, a timing wheel, `TCP_DEFER_ACCEPT`/TCP Fast Open, `splice`/`writev`, `SO_ATTACH_REUSEPORT_EBPF`, registered files, SQPOLL, linked timeouts, `SEND_ZC`.

### 15. HTTP Scope
This is a gateway for a load test, not a general HTTP server. Headers are parsed with fasthttp's header parser only (no allocations in steady state); MeterGate's own code frames bodies and writes its responses.
- **Supported:** HTTP/1.1 keep-alive, GET and POST, request bodies with `Content-Length` up to 1MB; upstream responses with `Content-Length` or chunked (passed through untouched, only scanned for its end), up to 8MB. The path is everything before `?`; the query is forwarded as is. Keys come from `x-api-key` (configurable) or `Authorization: Bearer`.
- **Gateway responses** (`Content-Length: 0`, `X-RateLimit-*` and `Retry-After` where they apply): 400 malformed, 401 missing/invalid key, 404 no route, 413 body over 1MB, 429 over quota, 431 head over 8KB, 501 chunked request body, 502 upstream failure or response over 8MB, 503 shed (§17), 504 upstream timeout.
- **Left out:** chunked request bodies, `Expect: 100-continue`, pipelining, Upgrade, HEAD semantics, CORS, compression, TLS, `X-Forwarded-For`, hop-by-hop header rewriting, HTTP/2. One upstream address (resolved once at startup).

### 16. XDP Shield: Repeat 401 Offenders Dropped in the Kernel
User space decides who to block and the kernel enforces it, the split Cloudflare uses.
- **Detection.** Every 401 reports the client IP (a `getpeername` into a stack buffer on Linux) to a detector through a non-blocking queue, so loops never take a lock or make the BPF syscall. One goroutine counts 401s per IP in an expirable LRU (65,536 IPs). An IP reaching `SHIELD_401_THRESHOLD` (20) with no gap longer than `SHIELD_401_WINDOW` (10s) is written to the blocklist for `SHIELD_BLOCK_FOR` (1m).
- **Enforcement.** An XDP program (`internal/shield/bpf/xdp_shield.c`) parses Ethernet → IPv4 → TCP (IP options included) and drops a packet only if it goes to the proxy port and its source is in an `LRU_HASH` blocklist with an unexpired deadline (`bpf_ktime_get_ns`). Everything else passes, so a blocked client still reaches `:6060`, and Redis replies are never touched. A `PERCPU_ARRAY` counts passed and dropped proxy-port packets (`metergate_xdp_packets_total{action}`). The blocklist bounds itself (LRU), and expired entries are ignored until evicted, so no sweeper is needed.
- **Settings.** Off unless `SHIELD_IFACE` is set; if it is set and the program can't attach, startup fails. Generic (skb) mode, since Docker's veth devices don't do native XDP well.
- **Privileges.** Compose runs the Data Plane as uid 0 with `cap_drop: [ALL]` and `cap_add: [BPF, NET_ADMIN, PERFMON]`. The image's uid 1000 can't use added capabilities. `PERFMON` is needed because, without it, the verifier rejects the pointer arithmetic over the IP header length ("pointer arithmetic with it prohibited for !root"). File capabilities instead of uid 0 are on the todo list.
- **Dev caveat.** Requests from the macOS host through published ports all arrive from the same forwarding IP. Twenty bad keys from the host in 10s therefore block all host traffic to the proxy port for a minute. Run attack tests from a container on the compose network instead.
- **Build.** The compiled object and its Go bindings (bpf2go, cilium/ebpf) are committed; `make bpf-generate` rebuilds them in the pinned Go image with pinned clang-14.

### 17. Adaptive Load Shedding (AIMD)
When the upstream slows down, queueing more requests on it only grows latency for everyone. A concurrency limit sheds the excess early with `503` + `Retry-After: 1`. The slot is taken **before** the policy, so shed requests use no quota, and is held until the response finishes.
- **Signal.** Latency is sampled from admission to the upstream's response head (independent of how fast the client reads), and failures (502/504) are counted. A window closes once it has 8 samples or a failure.
- **Control.** Decrease when the window's average latency exceeds `OVERLOAD_LATENCY_TOLERANCE` × baseline (default 2), or anything failed. The new limit is 0.9 × the peak actually in flight (not 0.9 × a limit nobody reached), with a floor of `OVERLOAD_MIN_INFLIGHT` (8). Increase by one when the limit was hit and the window was healthy, up to `OVERLOAD_MAX_INFLIGHT`. The baseline drops to a faster window at once and drifts 1/64 of the way toward a slower one, so a permanently slower upstream becomes the new normal. It is never taken below 5ms, so jitter on a fast upstream isn't congestion.
- **Cost.** Atomics only on the request path, shared by all loops; per-loop shards are on the todo list.
- **Settings.** Off unless `OVERLOAD_MAX_INFLIGHT` is set (it is also the starting limit). Compose and `make dev` set 256. Envoy's adaptive concurrency filter is opt-in the same way.
- **Metrics.** `metergate_overload_inflight`, `metergate_overload_concurrency_limit`, `metergate_overload_shed_total`.
- **Overload scenario.** `make load-test UPSTREAM_WAIT=200ms` makes the load generator append `?wait=200ms`, so whoami answers after 200ms. Measured on compose (1000 req/s offered, 100 workers, 15s): 12,921 of 14,877 requests shed, the limit moved between 8 and 256, 2xx goodput 129/s and 2xx p99 209ms, i.e. no queueing beyond the upstream's own 200ms. The same run without the wait shed nothing and kept the limit at 256. Recovery is the slow additive half of AIMD: the baseline takes about 9s to adopt a 200ms upstream.

### 18. Dashboard: Four Panels, Each Backing One Claim
Grafana (`infra/grafana/dashboards/metergate.json`, `http://localhost:3001`, admin/admin) has an `$instance` selector, and each legend carries the instance's `io_engine`.

| Panel | Series | Claim |
|---|---|---|
| Gateway latency vs Go runtime (p99, log scale) | Gateway overhead; stop-the-world pauses (GC + other); scheduler latency; pauses + scheduler | MeterGate adds microseconds, and its tail sits below the Go runtime's own; the chaos header pushes the lines together |
| Allocations per request | `rate(go_memstats_mallocs_total) / rate(metergate_requests_total)`, with req/s | Zero-allocation hot path |
| Overload control | In flight and concurrency limit; shed/s as bars | Adaptive shedding (§17) |
| XDP shield | XDP drops/s vs 401/s | Repeat offenders are dropped in the kernel (§16) |

**Gateway overhead** is (first upstream write − request head) + (first client write − response head): the time a request spends in MeterGate, with upstream time and body transfer left out. A request the gateway answers itself (401, 429, 503) counts head → first write; upstream failures aren't counted. The start points are the loop's timestamp for the read that brought the data, and the end points are fresh clock reads: the reactor reads and writes in one pass, so loop timestamps alone would measure zero.

Panel 2 includes background work in its numerator: the aggregator (~500 allocations/s) and every `/metrics` scrape (~2,300 each). Read it under load. That is also why the load test samples the concurrency limit (a scrape every 250ms) only in the overload scenario.

GC assist doesn't appear in panel 1: assist makes an allocating goroutine do marking work, which Go reports as CPU time (`/cpu/classes/gc/mark/assist:cpu-seconds`), not as latency. With ≈ 0 allocations per request the loop threads don't trigger it; an assist-CPU series is on the todo list.

### 19. Linux Debugging Cheatsheet
The compose Data Plane runs in a Linux VM (Colima on macOS). The VM lacks `strace` and `bpftool`, so join the Data Plane's namespaces from a throwaway debug container instead:

```bash
docker run --rm -it --privileged \
  --pid=container:metergate-dataplane-1 --net=container:metergate-dataplane-1 \
  golang:1.27.1-bookworm bash
apt-get update && apt-get install -y strace=6.1-0.1 bpftool=7.1.0+6.1.194-1   # bookworm versions; bump if apt no longer has them
P=$(pgrep -f dataplane | head -1)
```

| Question | Command | What to look for |
|---|---|---|
| Which syscalls does each engine make? | `strace -f -c -e trace=io_uring_enter,epoll_pwait -p $P` | io_uring: about 10 `io_uring_enter`/s per idle loop, each a 100ms timeout returning `ETIME`. Remaining `epoll_pwait` calls are Go's own netpoller (`:6060`, Redis), not our loops |
| What is a ring doing? | `ls -l /proc/$P/fd \| grep io_uring`, then `cat /proc/$P/fdinfo/<fd>` | `SqHead`/`SqTail`, `CqHead`/`CqTail`, registered buffer rings |
| Are loops pinned? Any io-wq threads? | `grep -H Cpus_allowed_list /proc/$P/task/*/status`; `ps -T -p $P` | One CPU per loop thread with `IO_PIN_CPUS=true`; no `iou-wrk-*` threads |
| Is XDP attached? Who is blocked? | `bpftool net show dev eth0`; `bpftool map dump name blocklist`; `bpftool map dump name counters` | `xdp: eth0 generic`; blocked IPs with their deadline; per-CPU pass/drop counts |
| Is backpressure working? | `ss -tni` | A slow client shows `rwnd_limited` and a full Send-Q toward it, while the gateway's upstream socket holds unread bytes in Recv-Q instead of buffering them in memory |

On macOS (kqueue, native `make dev`): the listen backlog is capped by `kern.ipc.somaxconn` (128), so a burst of hundreds of new connections gets some reset by the kernel. Raise it with `sudo sysctl kern.ipc.somaxconn=1024` before load tests. Repeated stress runs against the fixed whoami port can also exhaust ephemeral ports (TIME_WAIT lasts 30s) and show up as 502s; wait 30s between runs.

## Local Development

MeterGate uses `.mise.toml` to strictly lock development tooling versions. Ensure you have `mise` installed, then run `mise install` to provision Go 1.27.1 and Node.js.

### Starting the Stack

```bash
# Boot the entire infrastructure stack in Docker (Databases, Control Plane, Data Plane)
make infra-up

# Force a rebuild of the Docker images before booting (if dependencies changed)
make infra-up BUILD=1
```

The dummy upstream is `traefik/whoami` (published on `localhost:8000`); it echoes each request, `?wait=200ms` delays the answer, and `/data?size=8&unit=KB` returns a body of that size.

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

# Pick the engine, or turn load shedding off (empty value)
IO_ENGINE=kqueue OVERLOAD_MAX_INFLIGHT= make dev
```

### Running Tests

```bash
# Execute unit, integration, and blackbox smoke tests across both planes
make test

# Data Plane on Linux from any host: io_uring, epoll, XDP, pinning, the seccomp fallback, coverage
make test-dp-linux

# Coverage gate on this OS (engine, overload, policy, shield >= 85%)
make cover
```

### API Documentation

- **Swagger UI:** [http://localhost:3000/docs](http://localhost:3000/docs)
  *(Note: You can use the Swagger UI to interactively test the system by dynamically provisioning new Tenants and API Keys).*
- **OpenAPI JSON:** [http://localhost:3000/docs-json](http://localhost:3000/docs-json)
- **GraphQL Playground:** [http://localhost:3000/graphql](http://localhost:3000/graphql)
### Observability

- **Prometheus Metrics:** [http://localhost:6060/metrics](http://localhost:6060/metrics) (Exposed by the Go Data Plane)
- **Go pprof Profiling:** [http://localhost:6060/debug/pprof](http://localhost:6060/debug/pprof) (Exposed by the Go Data Plane)
- **Grafana Dashboard:** [http://localhost:3001](http://localhost:3001) (Default Credentials: admin / admin). Four panels, each backing one claim; see §18.

To populate the Grafana dashboard with traffic, run the simple load generator:
```bash
make test-telemetry
```

### Load Testing & SLO Validation

`make load-test` drives sustained traffic at the Data Plane (`scripts/benchmark/loadtest.go`) and validates the SLOs from `infra/prometheus/prometheus-alerts.yaml` (policy eval P99 < 5ms, Redis `INCR` P99 < 10ms). The API key is read from `seed.json` automatically; the Control Plane must have published it to Redis (`make dev` or `make infra-up`), otherwise every request is a 401.

```bash
make load-test                                   # 3000 QPS for 30s, 50 workers
make load-test QPS=5000 DURATION=60s CONCURRENCY=100
make load-test CHAOS=true                        # every request sends the chaos header (§9)
make load-test UPSTREAM_WAIT=200ms CONCURRENCY=100   # overload scenario (§17)
```
Short names (`QPS`, `DURATION`, `CONCURRENCY`, `CHAOS`, `UPSTREAM_WAIT`) and `LOAD_TEST_*` names are both accepted. The report prints to the terminal and is written to `docs/benchmark_report.md` (`--report=` to change or skip). How to read it:
- **SLOs cover this run only.** The Data Plane's histograms are cumulative since boot, so the tool scrapes `/metrics` before and after the run and uses the difference. Each SLO line shows the interpolated P99, the bucket it lies in, and the sample count `n`. Zero samples is reported as **NO DATA** and fails the exit code, rather than passing as P99 = 0.
- **The Redis `INCR` SLO now reports NO DATA, as expected.** The Data Plane no longer sends `INCR` (§6); its Redis traffic is the aggregator's pipeline (`operation="PIPELINE_INCRBY"`). The alert and SLO will be replaced when the load test is finalised (todo), so until then the overall result reads INCOMPLETE.
- **Offered load is honest.** A 1ms pacer computes how many requests are owed from elapsed time. When every worker is busy, owed requests are counted as **Skipped (busy)** and a warning says the generator, not the Data Plane, is the limit. Raise `CONCURRENCY` or lower `QPS`.
- **Every outcome is counted:** 200, 429, 401/403, other status codes (e.g. 502 when the upstream is unreachable, 503 when shed) and **No response** (transport errors, with the first error message).
- **Overload control section:** 503s seen by the client, the `metergate_overload_shed_total` delta, the concurrency limit's range (sampled only with `UPSTREAM_WAIT`), 2xx goodput per second and 2xx P99.
- Response bodies are drained so connections are reused. Without that, every request opens a new TCP connection and macOS runs out of ephemeral ports (~16k) within seconds.
