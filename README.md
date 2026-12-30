# MeterGate

An API gateway that meters requests and enforces per-tenant rate limits, with Redis kept off the request path and about zero heap allocations per request.

[Quickstart](#quickstart) · [Architecture](docs/guides/architecture.md) · [Data Plane](src/dataplane/README.md) · [Benchmarks](#benchmarks) · [Documentation](#documentation)

MeterGate splits management from traffic. A NestJS **Control Plane** keeps tenants and API keys in PostgreSQL and publishes them to Redis. A Go **Data Plane** proxies traffic on its own event loops (io_uring, epoll or kqueue), checks each key and rate limit from memory, and merges its counts with the other replicas' through Redis every 100ms.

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

*The diagram predates the event-loop Data Plane and is being redrawn; the [Data Plane README](src/dataplane/README.md) describes the current design.*

## Highlights

- **Redis off the request path.** Requests are admitted from in-memory counts with a sliding window; an aggregator syncs every replica's counts in one Redis round trip every 100ms. [More](docs/guides/architecture.md#two-tier-quota-aggregation-redis-off-the-request-path)
- **About zero allocations per request.** Buffers come from pools and per-loop slabs. An escape-analysis gate checks it at build time and an allocation test at runtime. [More](docs/guides/testing.md#escape-analysis-gate-on-go-125)
- **Own event loops, one per CPU.** io_uring (kernel ≥ 6.1) or epoll on Linux, kqueue on macOS; no `net/http` on the traffic path. [More](src/dataplane/README.md#io-engines-own-event-loops-thread-per-core)
- **XDP shield.** Clients that keep failing authentication are dropped in the kernel before they reach the proxy. [More](src/dataplane/README.md#xdp-shield-repeat-401-offenders-dropped-in-the-kernel)
- **Adaptive load shedding.** An AIMD concurrency limit answers 503 early when the upstream slows down, before any quota is spent. [More](src/dataplane/README.md#adaptive-load-shedding-aimd)
- **Crash-only boot, split probes.** A bad setting or an unreachable Redis stops startup; liveness doesn't depend on Redis, readiness does. [More](docs/guides/architecture.md#crash-only--fail-fast-data-plane-boot)

## Benchmarks

Measured locally: Docker Compose on Colima, Data Plane on io_uring with 2 CPUs, load from the macOS host. Last re-run 2026-12-30.

| Measure | Result |
|---|---|
| Heap allocations per request | ≈ 0.01 (in-process test, io_uring and epoll; it fails at 0.2). ≈ 2.0 with the chaos header that turns pooling off |
| Gateway overhead p99 at 4000 req/s | 145–190µs across runs; 209–236µs with the chaos header |
| Overload: 1000 req/s at an upstream that takes 200ms | 12,921 of 14,877 requests shed with a 503; 2xx p99 209ms, so nothing queued beyond the upstream's own 200ms |

![Grafana dashboard during three load-test runs: normal, chaos header, slow upstream](docs/images/grafana-dashboard.png)

*Three [load-test](#load-testing) runs, left to right: 4000 req/s while a container sends bad keys; 4000 req/s with the chaos header; 1000 req/s at an upstream that takes 200ms. **Latency:** MeterGate's p99 overhead stays around 100–200µs, under the Go scheduler's own p99 (about 1ms), until the chaos header's garbage drives GC pauses to about 10ms and takes it up with them. **Allocations:** about 0.5 per request under load (scrapes and the aggregator included), about 2.5 with the chaos header; in the third run the load test polls `/metrics` every 250ms and each scrape allocates about 2,300 objects, so the ratio reads high there. **Overload:** the concurrency limit drops from 256 when GC slows the chaos run, falls to its floor of 8 when the upstream slows, then settles near 100 while the excess is shed with 503s. **XDP:** the bad-key client gets 20 401s, then its packets are dropped in the kernel. [What each panel shows](docs/guides/observability.md#dashboard-four-panels-each-backing-one-claim).*

How the numbers were measured: [chaos engineering](src/dataplane/README.md#chaos-engineering-zero-allocation-vs-heap-buffers), [load shedding](src/dataplane/README.md#adaptive-load-shedding-aimd), [load testing](#load-testing).

## Quickstart

You need Docker (Colima or Docker Desktop), `make`, `git` and `curl`. `make install` brings the rest: a pinned [mise](https://mise.jdx.dev), Go, Node.js and the project's modules.

```bash
make install    # pinned mise, Go 1.27.1, Node.js 24.24.0, npm and Go modules
make infra-up   # Postgres, Redis, both planes, a whoami upstream, Prometheus and Grafana
```

Send a request through the proxy with the seeded demo key. Its tenant is on the `free` plan: 6 requests a minute on these routes.

```bash
curl -i -H "x-api-key: mg_demo_local_plaintext_key" localhost:8080/tickets
# HTTP/1.1 200 OK with X-RateLimit-Remaining: 5 and X-RateLimit-Reset, then whoami's echo of the request

for i in 1 2 3 4 5 6; do
  curl -s -o /dev/null -w "%{http_code} " -H "x-api-key: mg_demo_local_plaintext_key" localhost:8080/tickets
done
# 200 200 200 200 200 429
```

Then open Grafana at [localhost:3001](http://localhost:3001) (admin/admin) or Swagger at [localhost:3000/docs](http://localhost:3000/docs) to add tenants and keys. `make infra-down` stops everything. To run the planes natively instead, see [development](docs/guides/development.md).

## Load Testing

`make load-test` drives sustained traffic through the proxy with the bench key from `seed.json` (a 10M-a-minute plan, so requests reach the upstream). The stack must be running (`make infra-up` or `make dev`). Watch it in Grafana while it runs.

```bash
make load-test                                               # 3000 req/s for 30s, 50 workers
make load-test QPS=4000 CONCURRENCY=100                      # the first run in the screenshot
make load-test QPS=4000 CONCURRENCY=100 CHAOS=true           # pooling off on every request (chaos header)
make load-test QPS=1000 CONCURRENCY=100 UPSTREAM_WAIT=200ms  # slow upstream: load shedding
```

`QPS`, `DURATION`, `CONCURRENCY`, `CHAOS` and `UPSTREAM_WAIT` (or their `LOAD_TEST_*` names) set the run. The report prints to the terminal and is saved to `docs/benchmark_report.md` (gitignored). Reading it:
- **Every outcome is counted:** 200, 429, 401/403, other codes (502 when the upstream is unreachable, 503 when shed) and no response, with the first error.
- **SLOs cover this run only.** The p99s for policy evaluation (< 5ms) and Redis `INCR` (< 10ms), from `infra/prometheus/prometheus-alerts.yaml`, come from `/metrics` scraped before and after the run. An SLO with no samples reads NO DATA and fails the exit code. The Data Plane no longer sends `INCR`, so every run currently ends INCOMPLETE with exit code 1 until the SLOs are replaced ([todo](docs/todo.md)); with `CHAOS=true` the exit code ignores SLOs.
- **Offered load is honest.** A 1ms pacer works out how many requests are owed. When every worker is busy they count as **Skipped (busy)**, with a warning that the generator, not the Data Plane, is the limit: raise `CONCURRENCY` or lower `QPS`.
- **Overload section:** 503s seen by the client, the `metergate_overload_shed_total` delta, the concurrency limit's range (sampled only with `UPSTREAM_WAIT`), 2xx goodput and 2xx p99.

## Local Endpoints

| URL | What |
|---|---|
| [localhost:8080](http://localhost:8080) | Data Plane proxy. Routes come from `infra/metergate.yml`: `POST /graphql` and `GET /tickets` |
| [localhost:6060](http://localhost:6060/metrics) | Data Plane diagnostics: `/health`, `/ready`, `/metrics`, `/debug/pprof` |
| [localhost:3000/docs](http://localhost:3000/docs) | Control Plane Swagger UI (`/docs-json` for the spec) |
| [localhost:3000/graphql](http://localhost:3000/graphql) | GraphQL playground (only a `health` query so far) |
| [localhost:3001](http://localhost:3001) | Grafana, admin/admin |
| [localhost:9090](http://localhost:9090) | Prometheus |
| [localhost:8000](http://localhost:8000) | `traefik/whoami`, the dummy upstream |
| `localhost:5432`, `localhost:6379` | PostgreSQL (`metergate`/`metergate`) and Redis |

## Components

| Component | Path | Does | Docs |
|---|---|---|---|
| Control Plane | `src/controlplane/` | NestJS REST API for tenants and keys, PostgreSQL through Prisma, publishes keys to Redis | [README](src/controlplane/README.md) |
| Data Plane | `src/dataplane/` | Go proxy: key check, rate limits, XDP shield, load shedding | [README](src/dataplane/README.md) |
| Config | `infra/metergate.yml` | Routes, plans and limits, cache TTLs, the upstream; read by both planes | [Validation](docs/guides/architecture.md#strict-configuration-validation) |
| Infra | `infra/` | Compose files, Prometheus alerts, the Grafana dashboard | [Development](docs/guides/development.md) |

## Common Commands

| Command | Does |
|---|---|
| `make install` | Pinned mise, Go and Node.js, then npm and Go modules |
| `make infra-up` / `make infra-down` | Start the whole stack in Docker (`BUILD=1` rebuilds the images) / stop it |
| `make dev` | Dependencies in Docker, both planes as native processes (`OVERRIDE=1` frees ports 3000 and 8080) |
| `make test` | Docs link check, smoke tests, both planes' unit and integration tests, then the Data Plane's Linux run |
| `SKIP_LINUX=1 make test` | The same without the Linux run |
| `make test-dp-linux` | Data Plane tests on a Linux kernel in Docker: io_uring, epoll, XDP, coverage |
| `make cover` | Coverage gate on this OS: 85% for engine, overload, policy and shield |
| `make fmt` | gofmt all Go code |
| `make docs-check` | Fail on a broken relative link or `#anchor` in the Markdown |
| `make load-test` | Sustained load with an SLO report; `CHAOS=true` and `UPSTREAM_WAIT=200ms` are the two scenarios |
| `make bpf-generate` | Rebuild the XDP object and its Go bindings |

## Documentation

| Doc | TL;DR |
|---|---|
| [Architecture](docs/guides/architecture.md) | The two planes and what they share in Redis, two-tier rate limiting, key salting, config validation, fail-fast boot, what breaks when Redis or the Control Plane is down |
| [Data Plane](src/dataplane/README.md) | Event loops and io_uring, HTTP scope, XDP shield, AIMD shedding, the warm Redis pool, the chaos header, every env var |
| [Control Plane](src/controlplane/README.md) | REST endpoints, where GraphQL stands, env vars |
| [Development](docs/guides/development.md) | mise, the stack in Docker or native, scaling replicas |
| [Testing](docs/guides/testing.md) | What `make test` runs, in-process integration tests, the Linux run, the coverage and escape-analysis gates |
| [Observability](docs/guides/observability.md) | Logs, metrics and probes, histogram buckets, the four-panel Grafana dashboard |
| [Operations](docs/guides/operations.md) | Debugging the Linux Data Plane with strace and bpftool; macOS limits for load tests |
| [Todo](docs/todo.md) | Known gaps and deferred work |

## Design Decisions

- **Count locally, sync every 100ms.** Admission is exact per instance; across instances the error is at most one aggregator tick of traffic. [More](docs/guides/architecture.md#two-tier-quota-aggregation-redis-off-the-request-path)
- **Sliding window, not fixed.** No 2× burst at a window edge, and real `X-RateLimit-Remaining`, `X-RateLimit-Reset` and `Retry-After` values. [More](docs/guides/architecture.md#two-tier-quota-aggregation-redis-off-the-request-path)
- **Own event loops instead of `net/http`.** Each loop owns its connections, buffers and upstream pool, so the hot path takes no locks. [More](src/dataplane/README.md#io-engines-own-event-loops-thread-per-core)
- **A deliberately small HTTP subset.** HTTP/1.1 keep-alive, GET and POST, bodies up to 1MB; no TLS, HTTP/2 or chunked request bodies. [More](src/dataplane/README.md#http-scope)
- **User space decides, the kernel drops.** A goroutine counts 401s per IP; an XDP program drops the IPs it blocks. [More](src/dataplane/README.md#xdp-shield-repeat-401-offenders-dropped-in-the-kernel)
- **Shed before the policy.** The concurrency slot is taken before the quota check, so shed requests use no quota. [More](src/dataplane/README.md#adaptive-load-shedding-aimd)
- **Key validation fails closed, with tunable TTLs.** A Data Plane trusts a key for its L1 TTL and Redis keeps it for its L2 TTL; past those, an outage gives 401s rather than unchecked keys. [More](docs/guides/architecture.md#failure-boundaries)
- **The Data Plane never touches PostgreSQL.** It reads keys from Redis and plans from `infra/metergate.yml`. [More](docs/guides/architecture.md#synchronisation-contract-control-plane--data-plane)
- **Logs to stdout only.** No log files, tracing or log shipper. [More](docs/guides/observability.md#observability-philosophy)

## Dev-Only Hacks and Caveats

Settings that are fine for local work and wrong for production, and what the tests depend on:

- **`seccomp=unconfined`** on the compose Data Plane, because Docker's default profile blocks io_uring. [More](src/dataplane/README.md#io-engines-own-event-loops-thread-per-core)
- **uid 0 with only `BPF`, `NET_ADMIN` and `PERFMON`** for the XDP shield, in generic (skb) mode on Docker's veth. [More](src/dataplane/README.md#xdp-shield-repeat-401-offenders-dropped-in-the-kernel)
- **One forwarding IP from the macOS host.** 20 bad keys from the host in 10s block all host traffic to the proxy for a minute; run attack tests from a container. [More](src/dataplane/README.md#xdp-shield-repeat-401-offenders-dropped-in-the-kernel)
- **The chaos header** `X-MeterGate-Chaos-Disable-Zero-Alloc: true` lets any client turn pooling off for its request. Production would strip it. [More](src/dataplane/README.md#chaos-engineering-zero-allocation-vs-heap-buffers)
- **GC tuning in the image:** `GOGC=800` with `GOMEMLIMIT=1000MiB`. Compose sets no memory limit, so a container limit under 1GB needs a lower `GOMEMLIMIT`. [More](src/dataplane/README.md#gc-settings)
- **The Linux tests run privileged** (`make test-dp-linux`) on the compose network, on the kernel of Docker's VM on macOS. [More](docs/guides/testing.md#running-tests)
- **macOS limits native load tests:** `kern.ipc.somaxconn` is 128, and TIME_WAIT can exhaust ephemeral ports. [More](docs/guides/operations.md#linux-debugging-cheatsheet)
- **Demo secrets:** the key hash secret `local-demo-secret-change-me`, Grafana's admin/admin, and the API keys in `seed.json` are public.

## Tech Stack

| Layer | Choice |
|---|---|
| Data Plane | Go 1.27.1; go-redis v9.22.0; fasthttp v1.74.0 (header parser only); cilium/ebpf v0.22.0 (bpf2go, clang-14); client_golang v1.24.1; golang-lru v2.0.7; yaml.v3 |
| Control Plane | NestJS 11.1.9 on Node.js 24.24.0; Prisma 6.19.0; Apollo GraphQL; ioredis 5.8.2; Zod 4.1.12 |
| Storage | PostgreSQL 17.4; Redis 7.4.2 |
| Observability | Prometheus 2.54.1; Grafana 11.2.0; `slog` JSON logs |
| Dev and test | mise; Docker Compose; `traefik/whoami` v1.12.0; Jest 30.2.0; testify |

## Repository Layout

```text
src/controlplane/   NestJS Control Plane
src/dataplane/      Go Data Plane (its own go.mod)
prisma/             schema, migrations, seed script
infra/              compose files, metergate.yml, Prometheus, Grafana
scripts/            dev.sh, the load test, the docs link checker
tests/              Control Plane unit and integration tests, the smoke test
docs/               guides and the todo list
seed.json           demo tenants and their API keys
```

## Status

A working demo that runs locally with Docker Compose; there is no CI or release yet. Open items, all in [docs/todo.md](docs/todo.md):

- A Redis Cluster setup and a cluster client for the Data Plane (today every replica shares one Redis).
- Production hardening: a seccomp profile that allows only io_uring, file capabilities instead of uid 0, and stripping the chaos header.
- The load test's Redis `INCR` SLO reports NO DATA, since the Data Plane no longer sends `INCR`, so a run reads INCOMPLETE until the SLOs are replaced.
- The HTTP features left out on purpose (chunked request bodies, TLS, HTTP/2 and more) are listed in [HTTP scope](src/dataplane/README.md#http-scope).
