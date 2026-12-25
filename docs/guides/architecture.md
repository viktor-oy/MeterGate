# Architecture

How the two planes split the work, what they share through Redis, and how the Data Plane keeps Redis off the request path. The Data Plane's internals are in [its README](../../src/dataplane/README.md).

## Two Planes

The architecture is split into two distinct planes:

1. **Control Plane (NestJS):**
- Serves an OpenAPI REST API for tenants and API keys (Swagger at `/docs`). GraphQL (`/graphql`) only answers a `health` query so far.
- Acts as the single source of truth for tenants and API keys (PostgreSQL). Plans live in `infra/metergate.yml`, which both planes read.
- **Leader-Elected Cache Syncing**: publishes every API key (with its tenant, plan and revoked flag) and each plan's shard count to Redis. Each replica syncs once at startup; after that, every 10s, only the replica that takes a Redis lock (`SET NX EX`, 5s TTL) sweeps the database, so scaling the Control Plane out doesn't multiply the sweeps.
2. **Data Plane (Go 1.27):** A reverse proxy built on its own event loops (io_uring or epoll on Linux, kqueue on macOS) with no `net/http` on the traffic path. It validates API keys and enforces distributed rate limits from in-memory state: rate limiting never waits on Redis, and only a key not yet in memory costs one Redis `GET`, made off the event loop. A request costs about zero heap allocations. An XDP program drops clients that keep failing authentication, and an adaptive concurrency limit sheds load before a slow upstream backs requests up.

## Synchronisation Contract (Control Plane → Data Plane)

| Data | Redis Key Pattern | Written By | Read By |
|---|---|---|---|
| API key validation cache | `metergate:cache:apikey:{sha256(secret:key)}` | Control Plane | Data Plane, on an L1 miss (off the event loop) |
| Plan configuration (shard info) | `metergate:plan:{planCode}` | Control Plane | Not read: the Data Plane takes plans from `infra/metergate.yml` |
| Rate limit counters | `metergate:rate:{tenant}:{route}:{window}:{salt}` | Data Plane aggregator (`INCRBY` + `EXPIRE` in one `MULTI`, every 100ms) | Data Plane aggregator (`GET` of every salt shard) |

## Strict Configuration Validation

Both planes read `infra/metergate.yml` at boot and refuse to start on a bad one, rather than silently falling back to defaults:
- **Control Plane:** a Zod schema covers the whole file (server, proxy, cache TTLs, routes, plans). Anything missing or malformed fails startup with Zod's error. The one default is `shardCount: 1`.
- **Data Plane:** parses the same file and checks less: every rate unit must be `second`, `minute` or `hour`, and an upstream URL is required (`METERGATE_UPSTREAM_URL` can override it). Its environment is checked too; see [fail-fast boot](#crash-only--fail-fast-data-plane-boot).

## Two-Tier Quota Aggregation (Redis Off the Request Path)

Rate limiting never waits on Redis. The two tiers split the work:

1. **Request path (memory only).** Each (tenant, route) has a state of atomics: the last global sums for the previous and current window, and local `pending` counts split by window parity. The decision is a sliding-window estimate,
   `estimate = prev × (time left in window / window) + current + pending`,
   admitted with a compare-and-swap on `pending`. No locks, no I/O. Admission is exact per instance; across instances the error is bounded by one aggregator tick of traffic. A sliding window removes the 2× burst a fixed window allows at its boundary, and gives real `X-RateLimit-Remaining`, `X-RateLimit-Reset` and `Retry-After` values.
2. **Aggregator (every 100ms, one round trip).** It swaps out the pending counts and sends one `MULTI`/`EXEC` pipeline: `INCRBY` + `EXPIRE` on a random salt key of each window (so no key is left without a TTL), then a `GET` of every salt shard to read the global sums back. At a window rollover the current sum becomes `prev`.
   - **Flush failure:** the counts go back into `pending` and are sent next tick. An ambiguous failure may count twice, which errs on the side of limiting.
   - **Read failure (degraded mode):** the last known sums are kept, and enforcement continues on them plus local counts. `metergate_ratelimit_aggregation_age_seconds` shows how stale they are.
   - **Idle targets** (60s without traffic and nothing pending) are evicted; any counts still unflushed at eviction are flushed on later ticks first.

The round trip is timed as `metergate_redis_operation_duration_seconds{operation="PIPELINE_INCRBY"}` (or `PIPELINE_GET` when nothing was flushed).

## Plan-Based Key Salting

Each plan in `infra/metergate.yml` declares a `shardCount` (`free: 1`, `starter: 3`, `bench: 3`). The aggregator spreads a target's counts over that many salt keys (the trailing `0`..`shardCount-1` in `metergate:rate:...:{salt}`) and sums them when it reads. In a Redis Cluster the salt keys hash to different slots, so a busy tenant's writes spread over several nodes instead of one hot key; on the single Redis used today they only split the key.

## Crash-Only / Fail-Fast Data Plane Boot

The Go Data Plane follows a strict Fail-Fast philosophy at startup: an unreachable Redis, a missing `REDIS_HOST` or `METERGATE_KEY_HASH_SECRET`, an invalid setting (`IO_ENGINE`, `IO_PIN_CPUS`, `OVERLOAD_*`, `SHIELD_*`, `REDIS_POOL_SIZE`, ports, upstream URL) or an XDP shield that cannot attach makes the process exit with a descriptive error. Orchestrators then restart or isolate it, rather than it serving traffic half-configured.

At runtime the probes are split (both on the `:6060` port). `GET /health` (liveness) does not touch Redis: rate limiting keeps working through a Redis outage ([two-tier aggregation](#two-tier-quota-aggregation-redis-off-the-request-path)), so restarting the Data Plane would only hurt. `GET /ready` (readiness) pings Redis, since new keys and fresh global sums need it.

## Failure Boundaries

- **Redis down:** rate limiting carries on with the last known sums plus local counts. Key validation doesn't outlast the in-memory (L1) cache: once a key's entry expires (`cache.l1.apiKeyTtlSeconds`, 30s) its next lookup fails, and requests with that key get a 401 until Redis is back.
- **Control Plane or PostgreSQL down:** the Data Plane doesn't need either, but nothing refreshes the keys in Redis. They expire after `cache.l2.apiKeyTtlSeconds` (30s), so about a minute later (L2 plus L1 TTL) every key gets a 401. New keys and revocations wait for the next sync.
