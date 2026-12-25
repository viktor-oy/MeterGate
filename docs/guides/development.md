# Development

MeterGate uses `.mise.toml` to strictly lock development tooling versions. Ensure you have `mise` installed, then run `mise install` to provision Go 1.27.1 and Node.js.

## Deterministic Development Environment (`mise`)

To guarantee environment reproducibility, we use `mise` to lock Node.js and Go compiler versions in `.mise.toml`. The `Makefile` dynamically injects `mise x --` into all build/test commands. This is a principal-level safeguard: it ensures developers inherently use the correct runtimes if `mise` is installed, while gracefully degrading to global tooling if it is not, avoiding hard vendor lock-in.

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

# Run the Blackbox Smoke Test suite against a native 3x3 cluster
CP_REPLICAS=3 DP_REPLICAS=3 make smoke-test
```
*Note: In Docker, ports are mapped dynamically (e.g. 8080-8085). In Native (`smoke-test`), the script dynamically increments and tests all individual host ports.*

All replicas share the single Redis from `infra/docker-compose.infra.yml`. Redis Cluster mode is on the todo list.

## Native Development Workflow

```bash
# Boots only Redis & Postgres in Docker, and runs the Go and NestJS services natively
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
