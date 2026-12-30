# Data Plane

The Go reverse proxy and quota enforcement engine. How it fits with the Control Plane and Redis is in [architecture](../../docs/guides/architecture.md).

## Code Layout

```text
cmd/dataplane/        main: JSON logger, app.New(), Run until SIGINT/SIGTERM
internal/app/         bootstrap: env + config, wiring, the :6060 server (/health, /ready, /metrics, pprof)
internal/engine/      event loops (io_uring, epoll, kqueue), connection state machine, HTTP framing
internal/policy/      key lookup, route match, sliding-window limiter, the 100ms aggregator
internal/cache/       sharded L1 cache of API keys, singleflight on a miss
internal/overload/    AIMD concurrency limiter
internal/shield/      401 detector and the XDP program (bpf/xdp_shield.c + bpf2go bindings)
internal/config/      metergate.yml loader, Redis client and its warm pool
internal/telemetry/   Prometheus metrics, slog setup
integration_test.go   in-process suite, run once per engine the OS has
```

## Configuration

Plans, routes, the upstream and the key cache TTL come from `infra/metergate.yml` (shared with the Control Plane); some of it can be overridden by env. Everything else is an environment variable, checked at boot: a bad value stops startup ([fail-fast boot](../../docs/guides/architecture.md#crash-only--fail-fast-data-plane-boot)).

| Env var | Default | Meaning |
|---|---|---|
| `METERGATE_CONFIG_PATH` | `/app/config/metergate.yml` | The shared config file |
| `METERGATE_KEY_HASH_SECRET` | required | Secret in the API key hash; must match the Control Plane's |
| `REDIS_HOST` | required | `host:port`; several, comma-separated, make a cluster client |
| `METERGATE_PORT` | `8080` | Proxy port. `server.port` in the config is the Control Plane's, so the Data Plane ignores it |
| `METERGATE_METRICS_PORT` | `6060` | Diagnostics port: probes, metrics, pprof |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` for the JSON logs |
| `METERGATE_UPSTREAM_URL` | `proxy.upstreamUrl` from the config | `http://host[:port]` only |
| `METERGATE_L1_API_KEY_TTL_SECONDS` | `cache.l1.apiKeyTtlSeconds` (30) | How long a resolved key is trusted before it's re-read from Redis; at least 1. [Tuning and warnings](../../docs/guides/architecture.md#tuning-the-api-key-caches) |
| `IO_ENGINE` | `auto` | `auto`, `io_uring`, `epoll` or `kqueue` ([I/O engines](#io-engines-own-event-loops-thread-per-core)) |
| `IO_PIN_CPUS` | `false` | Pin each loop thread to one CPU (Linux) |
| `SHIELD_IFACE` | off | Interface for the [XDP shield](#xdp-shield-repeat-401-offenders-dropped-in-the-kernel) |
| `SHIELD_401_THRESHOLD`, `SHIELD_401_WINDOW`, `SHIELD_BLOCK_FOR` | `20`, `10s`, `1m` | When a client gets blocked, and for how long |
| `OVERLOAD_MAX_INFLIGHT` | off | Turns on [load shedding](#adaptive-load-shedding-aimd); also the starting limit |
| `OVERLOAD_MIN_INFLIGHT`, `OVERLOAD_LATENCY_TOLERANCE` | `8`, `2` | Limit floor; latency multiple that counts as congestion |
| `REDIS_POOL_SIZE`, `REDIS_MIN_IDLE_CONNS` | `10 × GOMAXPROCS`, half the pool | [Warm Redis pool](#pre-warmed-redis-connection-pool) |

### GC Settings

The image sets `GOGC=800` and `GOMEMLIMIT=1000MiB`. With `GOGC=800` a collection starts when the heap reaches 9× the live heap (the default, 100, means 2×), so the GC runs far less often; the soft memory limit makes it work harder as the process nears 1000MiB. The request path allocates almost nothing, so most of what it collects comes from background work (the aggregator, `/metrics` scrapes). Compose sets a CPU limit but no memory limit. Under a container memory limit below about 1GB, lower `GOMEMLIMIT` to match, or the kernel can kill the container before the GC reacts. Native `make dev` runs with Go's defaults.

## I/O Engines: Own Event Loops, Thread-per-Core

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

Left out on purpose (see [docs/todo.md](../../docs/todo.md)): edge-triggered epoll, `EPOLLEXCLUSIVE`, busy polling, a timing wheel, `TCP_DEFER_ACCEPT`/TCP Fast Open, `splice`/`writev`, `SO_ATTACH_REUSEPORT_EBPF`, registered files, SQPOLL, linked timeouts, `SEND_ZC`.

## HTTP Scope

This is a gateway for a load test, not a general HTTP server. Headers are parsed with fasthttp's header parser only (no allocations in steady state); MeterGate's own code frames bodies and writes its responses.
- **Supported:** HTTP/1.1 keep-alive, GET and POST, request bodies with `Content-Length` up to 1MB; upstream responses with `Content-Length` or chunked (passed through untouched, only scanned for its end), up to 8MB. The path is everything before `?`; the query is forwarded as is. Keys come from `x-api-key` (configurable) or `Authorization: Bearer`.
- **Gateway responses** (`Content-Length: 0`, `X-RateLimit-*` and `Retry-After` where they apply): 400 malformed, 401 missing/invalid key, 404 no route, 413 body over 1MB, 429 over quota, 431 head over 8KB, 501 chunked request body, 502 upstream failure or response over 8MB, 503 shed ([load shedding](#adaptive-load-shedding-aimd)), 504 upstream timeout.
- **Left out:** chunked request bodies, `Expect: 100-continue`, pipelining, Upgrade, HEAD semantics, CORS, compression, TLS, `X-Forwarded-For`, hop-by-hop header rewriting, HTTP/2. One upstream address (resolved once at startup).

## XDP Shield: Repeat 401 Offenders Dropped in the Kernel

User space decides who to block and the kernel enforces it, the split Cloudflare uses.
- **Detection.** Every 401 reports the client IP (a `getpeername` into a stack buffer on Linux) to a detector through a non-blocking queue, so loops never take a lock or make the BPF syscall. One goroutine counts 401s per IP in an expirable LRU (65,536 IPs). An IP reaching `SHIELD_401_THRESHOLD` (20) with no gap longer than `SHIELD_401_WINDOW` (10s) is written to the blocklist for `SHIELD_BLOCK_FOR` (1m).
- **Enforcement.** An XDP program (`internal/shield/bpf/xdp_shield.c`) parses Ethernet → IPv4 → TCP (IP options included) and drops a packet only if it goes to the proxy port and its source is in an `LRU_HASH` blocklist with an unexpired deadline (`bpf_ktime_get_ns`). Everything else passes, so a blocked client still reaches `:6060`, and Redis replies are never touched. A `PERCPU_ARRAY` counts passed and dropped proxy-port packets (`metergate_xdp_packets_total{action}`). The blocklist bounds itself (LRU), and expired entries are ignored until evicted, so no sweeper is needed.
- **Settings.** Off unless `SHIELD_IFACE` is set; if it is set and the program can't attach, startup fails. Generic (skb) mode, since Docker's veth devices don't do native XDP well.
- **Privileges.** Compose runs the Data Plane as uid 0 with `cap_drop: [ALL]` and `cap_add: [BPF, NET_ADMIN, PERFMON]`. The image's uid 1000 can't use added capabilities. `PERFMON` is needed because, without it, the verifier rejects the pointer arithmetic over the IP header length ("pointer arithmetic with it prohibited for !root"). File capabilities instead of uid 0 are on the todo list.
- **Dev caveat.** Requests from the macOS host through published ports all arrive from the same forwarding IP. Twenty bad keys from the host in 10s therefore block all host traffic to the proxy port for a minute. Run attack tests from a container on the compose network instead.
- **Build.** The compiled object and its Go bindings (bpf2go, cilium/ebpf) are committed; `make bpf-generate` rebuilds them in the pinned Go image with pinned clang-14.

## Adaptive Load Shedding (AIMD)

When the upstream slows down, queueing more requests on it only grows latency for everyone. A concurrency limit sheds the excess early with `503` + `Retry-After: 1`. The slot is taken **before** the policy, so shed requests use no quota, and is held until the response finishes.
- **Signal.** Latency is sampled from admission to the upstream's response head (independent of how fast the client reads), and failures (502/504) are counted. A window closes once it has 8 samples or a failure.
- **Control.** Decrease when the window's average latency exceeds `OVERLOAD_LATENCY_TOLERANCE` × baseline (default 2), or anything failed. The new limit is 0.9 × the peak actually in flight (not 0.9 × a limit nobody reached), with a floor of `OVERLOAD_MIN_INFLIGHT` (8). Increase by one when the limit was hit and the window was healthy, up to `OVERLOAD_MAX_INFLIGHT`. The baseline drops to a faster window at once and drifts 1/64 of the way toward a slower one, so a permanently slower upstream becomes the new normal. It is never taken below 5ms, so jitter on a fast upstream isn't congestion.
- **Cost.** Atomics only on the request path, shared by all loops; per-loop shards are on the todo list.
- **Settings.** Off unless `OVERLOAD_MAX_INFLIGHT` is set (it is also the starting limit). Compose and `make dev` set 256. Envoy's adaptive concurrency filter is opt-in the same way.
- **Metrics.** `metergate_overload_inflight`, `metergate_overload_concurrency_limit`, `metergate_overload_shed_total`.
- **Overload scenario.** `make load-test UPSTREAM_WAIT=200ms` makes the load generator append `?wait=200ms`, so whoami answers after 200ms. Measured on compose (1000 req/s offered, 100 workers, 15s): 12,921 of 14,877 requests shed, the limit moved between 8 and 256, 2xx goodput 129/s and 2xx p99 209ms, i.e. no queueing beyond the upstream's own 200ms. The same run without the wait shed nothing and kept the limit at 256. Recovery is the slow additive half of AIMD: the baseline takes about 9s to adopt a 200ms upstream.

## Pre-Warmed Redis Connection Pool

Redis is off the request path ([two-tier aggregation](../../docs/guides/architecture.md#two-tier-quota-aggregation-redis-off-the-request-path)), but two things still need connections quickly: the aggregator's round trip every 100ms, and the L1-miss lookups for keys not yet in memory, which a burst of new keys turns into concurrent `GET`s. On a cold go-redis pool those pay the TCP handshake: measured locally (Redis via Colima's port forward), 50 concurrent commands took p50 32ms / p99 43ms cold versus p99 ≈ 2ms warm. Like a database pool's minimum size, the Data Plane therefore keeps a warm floor of connections:

| Env var | Default | Meaning |
|---|---|---|
| `REDIS_POOL_SIZE` | `10 × GOMAXPROCS` (go-redis default) | Max connections per Redis node |
| `REDIS_MIN_IDLE_CONNS` | `REDIS_POOL_SIZE / 2` | Warm floor, pre-dialled at boot and topped up on every checkout (`0` disables) |

- **Boot:** `InitRedisClient` waits up to 2s for the floor to be dialled before the Data Plane serves, and logs `Redis connection pool warmed`. With several comma-separated addresses in `REDIS_HOST`, go-redis builds a cluster client whose per-node pools appear as slots are discovered, so the floor may only be partly reached at boot; that is logged, not fatal.
- **`ConnMaxIdleTime = -1` whenever the floor is enabled.** go-redis otherwise drops connections idle for 30 minutes, and does so lazily at checkout, so the first burst after a quiet period would discard the warm floor and dial inline anyway. Dead sockets are still caught by go-redis's checkout health check and by TCP keepalive.
- **Cost:** one socket per connection on each side and one Redis client slot each (Redis `maxclients` defaults to 10,000), multiplied by Data Plane replicas and Redis nodes. A Redis server `timeout`, or a load balancer that closes idle connections, causes background reconnects, not request-path dials.

## Chaos Engineering: Zero-Allocation vs Heap Buffers

To show what the zero-allocation hot path buys, any request can opt out of it with the header `X-MeterGate-Chaos-Disable-Zero-Alloc: true`. That request gets two freshly allocated heap buffers (response and upstream) instead of the connection's pooled ones, the cost a typical proxy pays on every request. Measured:

| | Allocations / request | Gateway overhead p99 |
|---|---|---|
| Normal | 0.003–0.011 (in-process test, Linux io_uring/epoll) · 0.22–0.35 at 4000 req/s in Prometheus, mostly background work | 145–190µs |
| Chaos header | ≈ 2.0 · 2.25–2.40 | 209–236µs |

(Compose, io_uring, 2 CPUs, 4000 req/s from the macOS host; ranges across runs, last on 2026-12-30.) The extra garbage also shows up as GC-driven latency, and the chaos tail moves with GC pauses (a 3000 req/s run measured 902µs): during a chaos run the overload limiter ([load shedding](#adaptive-load-shedding-aimd)) saw the latency inflation and lowered its limit from 256 to 43.

`make load-test CHAOS=true` sends the header on every request; no restart is needed, and an SLO breach does not fail the exit code (the breach is the point). `metergate_dataplane_info{io_engine="..."} 1` reports the running engine.

**Caveat:** a client-controlled header that makes the gateway allocate more is a lever an attacker could pull. The cost is bounded (two buffers per request, no amplification), but a production deployment would strip or disable it; that is on the todo list.
