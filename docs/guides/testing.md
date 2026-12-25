# Testing

## Running Tests

```bash
# Docs links, then unit, integration and blackbox smoke tests across both planes, then the Data Plane's Linux run
make test

# Same, without the Linux run (saves a few minutes)
SKIP_LINUX=1 make test

# Data Plane on Linux from any host: io_uring, epoll, XDP, pinning, the seccomp fallback, coverage
make test-dp-linux

# Coverage gate on this OS (engine, overload, policy, shield >= 85%)
make cover

# gofmt all Go code; make test fails while any Data Plane file is unformatted
make fmt
```

`make test-dp-linux` runs the suite in a privileged `golang` container. On macOS that container gets the kernel of Docker's Linux VM (Colima or Docker Desktop), so io_uring and XDP are tested against a real Linux kernel. Plain `go test` on macOS uses kqueue and skips the XDP tests.

## What `make test` Runs

1. **Docs links** (`make docs-check`, `scripts/docs-check`): every relative link and `#anchor` in the tracked Markdown must resolve to a file git ships, so a link to a gitignored file fails too. External URLs aren't fetched.
2. **Smoke test** (`tests/smoke/smoke.sh`): builds both planes, runs them as native processes against the Docker dependencies, and checks both health endpoints, `/metrics`, that an empty GraphQL request gets a 400, and that the seeded tenant and key are in the database. It sends no traffic through the proxy; the integration suites do.
3. **Control Plane:** Jest unit tests (`tests/unit`), then integration tests (`tests/integration`) against PostgreSQL and Redis.
4. **Data Plane unit:** a gofmt check, `go test -short ./...`, then the [escape-analysis gate](#escape-analysis-gate-on-go-125).
5. **Data Plane integration:** the [in-process suite](#in-process-integration-testing) on this OS's engines.
6. **Linux run:** `make test-dp-linux`, left out with `SKIP_LINUX=1`.

Each step that needs them starts the Docker dependencies first (`make infra-deps-up`).

## In-Process Integration Testing

Integration tests start MeterGate in-process through the same parameterless `app.New()` + `Run(ctx)` that `main` calls, configured only through environment variables (temporary config file, `IO_ENGINE`, port `0`). So the bootstrap under test is the production one, and the tests can seed Redis directly, read the app's addresses and engine, and count towards coverage. There is no mock upstream: every case runs against Redis and the `traefik/whoami` container (`?wait=` for a slow upstream, `/data` for chunked and oversized bodies, an unused port for a closed one).

One file (`src/dataplane/integration_test.go`, no OS build tags) runs every case once per engine the OS has: kqueue on macOS; io_uring and epoll on Linux. Only the two container addresses change per environment (`TEST_UPSTREAM_URL`, default `http://localhost:8000`; `REDIS_HOST`, default `localhost:6379`). Linux-only cases (XDP on `lo`, io_uring buffer starvation, CPU pinning, the io_uring → epoll fallback) skip elsewhere. `make test-dp-linux` runs the suite in the pinned Go image on the compose network, so it works from macOS too:
- `TEST_IO_URING=available` (privileged container): io_uring must work. `TEST_IO_URING=blocked` (Docker's default seccomp profile): `IO_ENGINE=auto` must fall back to epoll. Unset: unsupported io_uring subtests skip.
- `TEST_XDP=required`: the XDP tests fail instead of skipping without `CAP_BPF`/`CAP_NET_ADMIN`.

`make cover` fails when `engine`, `overload`, `policy` or `shield` is under 85% statement coverage on the current OS (unit + integration tests, generated bpf2go bindings excluded).

## Escape-Analysis Gate on Go 1.25+

`make check-escapes` fails the build when `-gcflags=-m` reports a heap escape in a hot-path package (`policy`, `cache`, `engine`, `overload`). It builds for `GOOS=linux` and `GOOS=darwin`, so each OS's engine files are checked from any host. `.escapeignore` skips cold code (construction, engine selection, lifecycle files) and one message: since Go 1.25 the compiler also prints `append escapes to heap` for every `append` whose growth path would allocate, including appends into a pooled buffer that never grows in practice. Allocation-free behaviour is asserted at runtime too: `testing.AllocsPerRun` benchmarks, and the integration test that, on each engine, warms up with 2,000 requests, measures 10,000 more, subtracts what the idle process allocates over the same time, and fails at 0.2 allocations per request or more. The same run with the chaos header must reach at least 1.5, its two fresh buffers (the test skips under `-race`, where `sync.Pool` drops items on purpose).
