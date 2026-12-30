
- Validate `shardCount` bounds at config load in both planes (zod and Go): every salt shard is a `GET` per aggregator tick, so a large count multiplies Redis reads.
- Detect mid-flight plan window/shard reconfiguration in the aggregator (flush the old window's keys on change) to prevent cross-window rate limit desynchronization.
- Redis Cluster: the aggregator's `MULTI` pipeline (`INCRBY`/`EXPIRE`/`GET` per salt key) is untested against the 3-shard cluster topology with `shardCount > 1`; add an integration test and check CROSSSLOT handling.
- Redis Cluster: bring back a cluster compose setup (removed with `docker-compose.cluster.yml`), and give the Data Plane a cluster client: with one address and no cluster flag, go-redis builds a single-node client that won't follow `MOVED`; set `IsClusterMode` from `REDIS_CLUSTER_MODE` or pass every node.
- Parameterize `idleEvictAfter` (60s) in the aggregator.
- ensure various cleanup routines vary their interval based on current req/sec load
- necessary src/controlplane/observability?
- Rewrite NestJS Intg tests as true binary blackbox tests (start service via CLI instead of using NestJS testing module)
- add e2e tests
- Lint: `npm run lint` fails with 54 errors, so nothing runs it, though AGENTS.md lists eslint as strict tooling. 53 are in the Control Plane tests (`no-unsafe-*` and `no-explicit-any` from `as any` mocks and untyped supertest bodies; mostly `tests/unit/cache-sync.spec.ts` and the integration specs); 1 is the empty `SyncModule`, which nothing imports. Fix them, then add `npm run lint` to `make test`.
- Probabilistic Sampling: Let the Data Plane use probabilistic sampling (e.g. 1%) when building OTLP JSON telemetry batches.
- Dynamic Plan Creation: Add API/GraphQL endpoints so admins can dynamically create/edit Tenant Plans at runtime (move away from static metergate.yml).
- API Key Generation: Add API/GraphQL endpoints so clients can generate and revoke API keys dynamically.
- verbose option for makefile tests cmds , for clean printing when verbose=0
- should -race be used?
- apikey/tenant blacklisting
- use resilient and livesness/readiness probe tracked sdk/network handles(e.g. redisConn)
- Prevent tenant/apikey duplicates
- IP consideration

## Data Plane traffic engineering (deferred from the event-loop upgrade)

### Load-test finalization: alerts and SLOs
- Remove the `RedisLatencyHigh` alert and the load test's Redis `INCR` SLO (no `INCR` is sent since the rate limiter moved off the request path; the SLO reports NO DATA).
- Add `GatewayOverheadP99High` (on `metergate_gateway_overhead_seconds`) and `RateLimitAggregationStale` (on `metergate_ratelimit_aggregation_age_seconds`).
- Pass/fail rule for the overload scenario (`UPSTREAM_WAIT`): e.g. 2xx p99 within upstream wait + margin, shed count > 0.
- Measure latency from the scheduled send time (coordinated omission); run the load generator from a container on the compose network; attack mode for the XDP panel; engine comparison (io_uring vs epoll vs kqueue) in the report.

### Charts and metrics left out of the four-panel dashboard
- Policy eval p99, gateway overhead p999, GC assist CPU (`/cpu/classes/gc/mark/assist:cpu-seconds`).
- Goodput, rejections by layer (XDP / shed / 401 / 429), latency breakdown, loop balance, engine efficiency (syscalls per request), rate-limit accuracy across instances, Redis pipeline latency, cache ops, per-loop counters, listen-queue overflows, `responses_total{code}`, blocked-IP gauge.

### Proxy features
- Several upstream instances: P2C + EWMA, Maglev hashing, outlier ejection; re-resolve the upstream address on connect failure (it is resolved once at startup).
- HTTP left out: chunked request bodies, `Expect: 100-continue`, pipelining, Upgrade, HEAD semantics, CORS, compression, `X-Forwarded-For`, hop-by-hop header rewriting.
- TLS / kTLS, HTTP/2, QUIC.
- Zero-downtime restart: hand the listening socket to the new process (`SCM_RIGHTS`), as in Envoy hot restart or Cloudflare's `tableflip`.
- Early client-abort detection while waiting on the upstream (`EPOLLRDHUP` / kqueue `EV_EOF` without read interest).
- Raw `accept4` into a stack buffer (x/sys `Accept4` allocates the peer sockaddr per connection).
- Tick deadline for a session waiting on an off-loop policy lookup (bounded today by the 3s resolve timeout).

### Event loops
- epoll/kqueue: edge-triggered mode, `EPOLLEXCLUSIVE`, busy polling, timing wheel, `TCP_DEFER_ACCEPT` / TCP Fast Open, `splice` / `writev`, `SO_ATTACH_REUSEPORT_EBPF`.
- io_uring: registered files, SQPOLL, linked timeouts, `SEND_ZC` / `SPLICE`; a multishot poll on idle pooled upstreams so a close is seen before reuse.
- Tailored seccomp profile allowing `io_uring_setup` / `io_uring_enter` / `io_uring_register` instead of `seccomp=unconfined`.

### Shield and overload
- XDP: IPv6 and VLAN parsing, native mode, drop-event ring buffer, map pinning across restarts, SYN-flood protection.
- Run the Data Plane as uid 1000 with file capabilities instead of uid 0 + added capabilities.
- Negative cache for invalid keys and a Count-Min Sketch for heavy hitters (random-key floods still cost one Redis `GET` each).
- AIMD: per-loop limiter shards (no shared cache lines), faster recovery (e.g. a gradient limit instead of +1).
- Chaos header: strip or disable `X-MeterGate-Chaos-Disable-Zero-Alloc` in production builds.

### Other
- Redraw the README architecture diagram for the event-loop Data Plane.
- Rust data plane (v2).

## Rate limiting while the aggregator can't reach Redis

**What happens today.** Every 100ms the aggregator flushes each Data Plane's local counts to Redis (`INCRBY`) and reads back the global sums. If that round trip keeps failing (Redis down or partitioned, or the tick stalls), each Data Plane keeps enforcing with its last known global sums plus its own counts. Those sums belong to the current window, so at the next rollover (1s, 60s or 1h, by the plan's unit) they age out to zero, and from then on each Data Plane only sees its own traffic. With N Data Planes the cluster can admit up to N × limit per window until Redis is back. No counts are lost (unflushed ones are retried every tick), but nothing alerts: `metergate_ratelimit_aggregation_age_seconds` grows, and `/ready` only checks a Redis ping.

The aggregator can't die silently: an unrecovered panic in Go kills the whole process, so the container restarts. A tick can stall, but only as long as go-redis's timeouts (3s per read or write, plus retries), because the tick's context has no deadline of its own.

**Options, cheapest first.** 1 and 2 are small and independent; 3 is what actually bounds the drift.
1. **Alert on staleness.** Add `RateLimitAggregationStale` (also listed under "Load-test finalization") on `metergate_ratelimit_aggregation_age_seconds`, e.g. above 5s for 1m, so operators learn the limits have gone per-instance. No behaviour change.
2. **Deadline each tick.** Give `tick` a context timeout of about 1s (10 ticks), so one slow round trip can't hold the aggregator through go-redis's timeouts and retries, and the staleness metric moves sooner. A few lines in `aggregator.go`, plus a test with a Redis that never answers.
3. **Split the limit while stale.** Each Data Plane heartbeats into Redis (e.g. `SET metergate:dp:{id} EX 5`), and the aggregator counts the live ones each tick. Once the sums are older than a threshold (e.g. 1s), `CheckAndRecord` enforces `limit ÷ last known instance count` on its local counts, so the cluster stays near the limit instead of N × limit. Costs: one more key and a count per tick; a Data Plane that joins during the outage isn't counted; a small limit split many ways needs a floor of 1 per instance, which still lets up to N through. Needs tests for entering and leaving the stale state.
4. **Fail closed after a bound.** After X seconds without a successful aggregation, refuse (429 or 503) every rate-limited request. Strictest, but it turns a Redis outage into an outage of every limited route; only worth it where overage costs more than downtime.
