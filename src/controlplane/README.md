# Control Plane

The NestJS management API and the source of truth for tenants and API keys. How it hands state to the Data Plane is in [architecture](../../docs/guides/architecture.md).

## Endpoints

| Method and path | Does |
|---|---|
| `POST /tenants` | Create a tenant (`slug`, `name`, `planCode`); 409 if the slug exists |
| `GET /tenants`, `GET /tenants/:id` | List tenants, or get one |
| `DELETE /tenants/:id` | Delete a tenant and its keys |
| `POST /api-keys` | Create a key for a tenant. The raw key (`mg_...`) is returned once; only its hash is stored |
| `GET /api-keys/tenant/:tenantId` | List a tenant's keys (prefix only, never the key) |
| `POST /api-keys/:id/revoke` | Revoke a key; the Data Plane sees it after the next sync and its cache TTL |
| `GET /health` | Liveness |
| `/docs`, `/docs-json`, `/graphql` | Swagger UI and OpenAPI JSON (not served with `NODE_ENV=production`); GraphQL, with the playground outside production |

## Configuration

| Env var | Default | Meaning |
|---|---|---|
| `METERGATE_CONFIG_PATH` | `infra/metergate.yml` | The config file shared with the Data Plane |
| `METERGATE_PORT` | `server.port` from the config (3000) | HTTP port |
| `METERGATE_API_KEY_HEADER` | `server.apiKeyHeader` (`x-api-key`) | Header named in the OpenAPI security scheme |
| `METERGATE_KEY_HASH_SECRET` | `local-demo-secret-change-me` | Secret in the API key hash; must match the Data Plane's |
| `DATABASE_URL` | none | PostgreSQL, through Prisma |
| `REDIS_URL` | `redis://localhost:6379` | Several, comma-separated, make a cluster client (ioredis) |
| `REDIS_CLUSTER_MODE` | `false` | `true` forces the cluster client with a single URL |
| `METERGATE_L2_API_KEY_TTL_SECONDS` | `cache.l2.apiKeyTtlSeconds` (30) | Expiry of the key entries the sync writes to Redis; must be above the 10s sync interval. [Tuning and warnings](../../docs/guides/architecture.md#tuning-the-api-key-caches) |
| `NODE_ENV` | none | `production` turns off Swagger and the GraphQL playground |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`; an unknown value stops startup |

## Dual-Protocol Control Plane API

The plan is two front doors to the same data, one per audience:

- **OpenAPI REST (`/docs`):** for scripts, CI/CD and Infrastructure-as-Code (Terraform/Pulumi). There is no admin UI on purpose: tenants and keys are managed through the API rather than by clicking.
- **GraphQL (`/graphql`):** for nested tenant and plan queries without over-fetching. So far it only has a `health` query; the tenant and key resolvers aren't written yet.
