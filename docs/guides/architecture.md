# Architecture

How the two planes split the work, what they share through Redis, and how the Data Plane keeps Redis off the request path. The [system diagram](../../README.md#metergate) at the top of the README shows the whole picture; the Data Plane's internals are in [its README](../../src/dataplane/README.md).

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
- **Control Plane:** a Zod schema covers the whole file (server, proxy, cache TTLs, routes, plans). Anything missing or malformed fails startup with Zod's error. The one default is `shardCount: 1`. `cache.l2.apiKeyTtlSeconds` must be above the 10s sync interval.
- **Data Plane:** parses the same file and checks less: every rate unit must be `second`, `minute` or `hour`, an upstream URL is required (`METERGATE_UPSTREAM_URL` can override it), and `cache.l1.apiKeyTtlSeconds` must be at least 1. Its environment is checked too; see [fail-fast boot](#crash-only--fail-fast-data-plane-boot).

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

The Go Data Plane follows a strict Fail-Fast philosophy at startup: an unreachable Redis, a missing `REDIS_HOST` or `METERGATE_KEY_HASH_SECRET`, an invalid setting (`LOG_LEVEL`, `IO_ENGINE`, `IO_PIN_CPUS`, `OVERLOAD_*`, `SHIELD_*`, `REDIS_POOL_SIZE`, ports, upstream URL, key cache TTL) or an XDP shield that cannot attach makes the process exit with a descriptive error. Orchestrators then restart or isolate it, rather than it serving traffic half-configured.

At runtime the probes are split (both on the `:6060` port). `GET /health` (liveness) does not touch Redis: rate limiting keeps working through a Redis outage ([two-tier aggregation](#two-tier-quota-aggregation-redis-off-the-request-path)), so restarting the Data Plane would only hurt. `GET /ready` (readiness) pings Redis, since new keys and fresh global sums need it.

## Failure Boundaries

Rate limiting runs on memory and rides out a Redis outage. Key validation fails closed: a Data Plane trusts a resolved key only for its L1 TTL, then re-reads it from Redis, and the Redis entry itself expires unless the Control Plane's sync rewrites it. Each layer buys time, then a key it can't confirm gets a 401.

| Event | Keys get a 401 after at most | Until |
|---|---|---|
| Redis down | L1 TTL | Redis is back |
| Control Plane or PostgreSQL down | L2 TTL + L1 TTL | A sync runs again |
| Key revoked | 10s (next sync) + L1 TTL | For good |
| Tenant deleted (its keys go with it) | L2 TTL + L1 TTL | For good |

With the defaults (both TTLs 30s): a Redis outage starts failing keys within 30s, and a Control Plane outage within 60s. The Control Plane outage adds the L2 TTL because the Data Plane never talks to it: the last sync wrote each key with a 30s expiry, so the key leaves Redis within 30s, and each Data Plane's in-memory copy, refreshed just before that, lasts up to 30s more. Deletes take the same path, since a deleted key is never removed from Redis; it just stops being rewritten.

During a Redis outage rate limiting carries on with the last known sums plus local counts ([two-tier aggregation](#two-tier-quota-aggregation-redis-off-the-request-path)); `/health` stays up and `/ready` fails.

### Tuning the API Key Caches

Both TTLs trade outage tolerance against how quickly a revoke or delete takes effect, so they are per-environment settings for the platform team. The env var overrides the value in `infra/metergate.yml`; compose passes both through from your shell (`METERGATE_L1_API_KEY_TTL_SECONDS=120 make infra-up`).

| Setting | Read by | Default | Raising it | Lowering it |
|---|---|---|---|---|
| `METERGATE_L1_API_KEY_TTL_SECONDS` (`cache.l1.apiKeyTtlSeconds`) | Data Plane | 30 | Rides out longer Redis outages and sends fewer `GET`s, but a revoked or deleted key keeps working on each Data Plane for that much longer | Revokes land sooner, but every active key costs each Data Plane a Redis `GET` per TTL, and the request that triggers it waits on Redis (off the event loop, up to 3s) |
| `METERGATE_L2_API_KEY_TTL_SECONDS` (`cache.l2.apiKeyTtlSeconds`) | Control Plane | 30 | Rides out longer Control Plane or PostgreSQL outages, but a deleted tenant's keys keep working for that much longer. Revokes are unaffected: the sync rewrites a revoked key within 10s | A deleted tenant's keys stop working sooner, but each key must outlive the gap between syncs (see below) |

> [!WARNING]
> - **L1 at 1-5s:** Redis load grows with active keys × Data Planes ÷ TTL, and a Redis hiccup turns into 401s within seconds. The Data Plane refuses to start below 1.
> - **L2 at or below 10s:** keys expire between syncs and fail at random; the Control Plane refuses to start. Below about 30s (3 sync intervals), one slow or missed sync is enough to drop keys.
> - **Either at hours or more:** that is how long a deleted tenant (L2 + L1) or a revoked key (L1) stays usable. Keep L1 at minutes at most if revocation matters, and raise L2 for Control Plane outages instead: it doesn't delay revokes.
