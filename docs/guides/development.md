# Development

MeterGate uses `.mise.toml` to strictly lock development tooling versions. `make install` sets up a fresh machine: it installs the pinned `mise` CLI if it's missing (into `~/.local/bin`), then Go 1.27.1, Node.js 24.24.0 and D2 0.12.1 (diagrams only), then the npm and Go modules. Docker (Colima or Docker Desktop) is the only other requirement.

## Deterministic Development Environment (`mise`)

To guarantee environment reproducibility, we use `mise` to lock Node.js and Go compiler versions in `.mise.toml`. The `Makefile` prefixes build and test commands with `mise x --`, and `scripts/dev.sh` and `tests/smoke/smoke.sh` load `mise env`, so they use the pinned runtimes even in a shell where `mise` isn't activated. Without `mise` they fall back to whatever Go and Node are on the `PATH`.

## Starting the Stack

```bash
# Boot the entire infrastructure stack in Docker (Databases, Control Plane, Data Plane)
make infra-up

# Force a rebuild of the Docker images before booting (if dependencies changed)
make infra-up BUILD=1
```

The dummy upstream is `traefik/whoami` (published on `localhost:8000`); it echoes each request, `?wait=200ms` delays the answer, and `/data?size=8&unit=KB` returns a body of that size.

## Scaling Replicas

Run several Control Planes and Data Planes to test distributed behaviour (e.g. rate limit aggregation). Scale them with environment variables:

```bash
# Boot 3 Control Planes and 3 Data Planes via Docker Compose
CP_REPLICAS=3 DP_REPLICAS=3 make infra-up

# Run the blackbox smoke test against 3 native Control Planes and 3 native Data Planes
CP_REPLICAS=3 DP_REPLICAS=3 make smoke-test
```
*Note: In Docker, one replica gets fixed host ports (proxy 8080, metrics 6060, Control Plane 3000), and `infra-up` fails if one is taken. Above one replica, `make` switches that plane to a range (proxy 8080-8085, metrics 6060-6065, Control Plane 3000-3005). Docker hands range ports out in turn rather than from the start, so check `docker ps` for who got which. `CP_HOST_PORTS`, `DP_HOST_PORTS` and `DP_METRICS_HOST_PORTS` override either choice. The smoke test runs native processes on fixed ports instead (Control Plane 3100+, proxy 8180+, metrics 6160+) and checks each one.*

All replicas share the single Redis from `infra/docker-compose.infra.yml`. Redis Cluster mode is on the [todo list](../todo.md).

## Native Development Workflow

```bash
# Boots the dependencies in Docker (Postgres, Redis, whoami, Prometheus, Grafana) and runs both planes natively
make dev

# If you have zombie processes holding ports 3000 or 8080, you can forcefully kill them:
make dev OVERRIDE=1

# Pick the engine, or turn load shedding off (empty value)
IO_ENGINE=kqueue OVERLOAD_MAX_INFLIGHT= make dev
```

## API Documentation

- **Swagger UI:** [http://localhost:3000/docs](http://localhost:3000/docs)
  *(Note: You can use the Swagger UI to interactively test the system by dynamically provisioning new Tenants and API Keys).*
- **OpenAPI JSON:** [http://localhost:3000/docs-json](http://localhost:3000/docs-json)
- **GraphQL Playground:** [http://localhost:3000/graphql](http://localhost:3000/graphql)

## Diagrams

The README's system design is hand-written D2: `docs/diagrams/system-design.d2`. Edit it, then run the command on its first line to re-render the SVG next to it:

```bash
mise exec -- d2 docs/diagrams/system-design.d2 docs/diagrams/system-design.svg
```

Commit both files; nothing checks they're in sync. The layout is TALA with a fixed seed (`tala-seeds`), so the same source gives the same picture. TALA doesn't route edges around zone titles, so a change can put a line through one: try other seeds before restructuring.
