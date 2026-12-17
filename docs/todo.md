
- Validate `shardCount` bounds at config load in both planes (zod and Go): every salt shard is a `GET` per aggregator tick, so a large count multiplies Redis reads.
- Detect mid-flight plan window/shard reconfiguration in the aggregator (flush the old window's keys on change) to prevent cross-window rate limit desynchronization.
- Redis Cluster: the aggregator's `MULTI` pipeline (`INCRBY`/`EXPIRE`/`GET` per salt key) is untested against the 3-shard cluster topology with `shardCount > 1`; add an integration test and check CROSSSLOT handling.
- Redis Cluster: bring back a cluster compose setup (removed with `docker-compose.cluster.yml`), and give the Data Plane a cluster client: with one address and no cluster flag, go-redis builds a single-node client that won't follow `MOVED`; set `IsClusterMode` from `REDIS_CLUSTER_MODE` or pass every node.
- Parameterize `idleEvictAfter` (60s) in the aggregator.
- ensure various cleanup routines vary their interval based on current req/sec load
- necessary src/controlplane/observability?
- Rewrite NestJS Intg tests as true binary blackbox tests (start service via CLI instead of using NestJS testing module)
- add e2e tests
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
