# Architecture

How the two planes split the work, what they share through Redis, and how the Data Plane keeps Redis off the request path. The Data Plane's internals are in [its README](../../src/dataplane/README.md).

## Two Planes

The architecture is split into two distinct planes:

1. **Control Plane (NestJS):**
- Exposes both OpenAPI REST (Swagger at `/docs`) and GraphQL (`/graphql`) sharing the exact same underlying services.
- Acts as the single source of truth for Tenant, Plan, and API Key metadata.
- **Leader-Elected Cache Syncing**: Asynchronously publishes authoritative cache states (Tenants/Keys) to the Redis L2 cluster. Uses a Redis Distributed Lock (`SET NX EX`) to ensure only one Control Plane node executes the heavy database sweep, preventing stampedes in horizontally scaled, multi-replica clusters.
2. **Data Plane (Go 1.27):** A reverse proxy built on its own event loops (io_uring or epoll on Linux, kqueue on macOS) with no `net/http` on the traffic path. It validates API keys and enforces distributed rate limits from in-memory state, so Redis is never on the request path, and a request costs about zero heap allocations. An XDP program drops clients that keep failing authentication, and an adaptive concurrency limit sheds load before a slow upstream backs requests up.

## Synchronisation Contract (Control Plane → Data Plane)

| Data | Redis Key Pattern | Written By | Read By |
|---|---|---|---|
| API key validation cache | `metergate:cache:apikey:{sha256(secret:key)}` | Control Plane | Data Plane, on an L1 miss (off the event loop) |
| Plan configuration (shard info) | `metergate:plan:{planCode}` | Control Plane | Not read: the Data Plane takes plans from `infra/metergate.yml` |
| Rate limit counters | `metergate:rate:{tenant}:{route}:{window}:{salt}` | Data Plane aggregator (`INCRBY` + `EXPIRE` in one `MULTI`, every 100ms) | Data Plane aggregator (`GET` of every salt shard) |

## Strict Configuration Validation

The system uses Zod schemas to validate `infra/metergate.yml` at boot time. If any required configuration (plan definitions, route tables, cache TTLs) is missing or malformed, the service immediately panics with a descriptive error rather than silently falling back to defaults.

## Two-Tier Quota Aggregation (Redis Off the Request Path)

A request never waits on Redis. The two tiers split the work:

1. **Request path (memory only).** Each (tenant, route) has a state of atomics: the last global sums for the previous and current window, and local `pending` counts split by window parity. The decision is a sliding-window estimate,
   `estimate = prev × (time left in window / window) + current + pending`,
   admitted with a compare-and-swap on `pending`. No locks, no I/O. Admission is exact per instance; across instances the error is bounded by one aggregator tick of traffic. A sliding window removes the 2× burst a fixed window allows at its boundary, and gives real `X-RateLimit-Remaining`, `X-RateLimit-Reset` and `Retry-After` values.
2. **Aggregator (every 100ms, one round trip).** It swaps out the pending counts and sends one `MULTI`/`EXEC` pipeline: `INCRBY` + `EXPIRE` on a random salt key of each window (so no key is left without a TTL), then a `GET` of every salt shard to read the global sums back. At a window rollover the current sum becomes `prev`.
   - **Flush failure:** the counts go back into `pending` and are sent next tick. An ambiguous failure may count twice, which errs on the side of limiting.
   - **Read failure (degraded mode):** the last known sums are kept, and enforcement continues on them plus local counts. `metergate_ratelimit_aggregation_age_seconds` shows how stale they are.
   - **Idle targets** (60s without traffic and nothing pending) are evicted; any counts still unflushed at eviction are flushed on later ticks first.

The round trip is timed as `metergate_redis_operation_duration_seconds{operation="PIPELINE_INCRBY"}` (or `PIPELINE_GET` when nothing was flushed).

## Plan-Based Key Salting

Each plan in `infra/metergate.yml` declares a `shardCount` property (e.g., `free: 1`, `starter: 3`). This enables the Data Plane to distribute high-velocity Enterprise traffic across multiple Redis salt buckets (`shard_0`..`shard_N`), preventing single-key hotspot contention on the Redis cluster.

## Crash-Only / Fail-Fast Data Plane Boot

The Go Data Plane follows a strict Fail-Fast philosophy at startup: an unreachable Redis, an invalid setting (`IO_ENGINE`, `IO_PIN_CPUS`, `OVERLOAD_*`, `SHIELD_*`, ports, upstream URL) or an XDP shield that cannot attach makes the process exit with a descriptive error. Orchestrators then restart or isolate it, rather than it serving traffic half-configured.

At runtime the probes are split. `GET /health` (liveness) does not touch Redis: the Data Plane keeps enforcing through a Redis outage ([two-tier aggregation](#two-tier-quota-aggregation-redis-off-the-request-path)), so restarting it would only hurt. `GET /ready` (readiness) pings Redis, since new keys and fresh global sums need it.
