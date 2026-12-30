# Use mise for environment management if it's installed, otherwise fallback to system tools.
# Both are recursively expanded (?=), so a mise installed by `make install-mise` earlier in the same
# make run (into ~/.local/bin, which may not be on PATH yet) is picked up by later recipes.
MISE ?= $(shell command -v mise 2>/dev/null || { test -x "$(HOME)/.local/bin/mise" && echo "$(HOME)/.local/bin/mise"; })
MISE_EXEC ?= $(if $(MISE),$(MISE) x -- ,)
# Pinned mise CLI: closest release before the AGENTS.md dependency cutoff (last commit date).
MISE_VERSION ?= v2026.10.2

# CP_REPLICAS / DP_REPLICAS (env) scale the planes; every replica shares the one Redis.
# One replica gets the fixed host ports the docs use. Scaled out, replicas share a range, which Docker
# hands out in turn (not from the start), so check `docker ps`.
export CP_HOST_PORTS ?= $(if $(filter-out 1,$(CP_REPLICAS)),3000-3005,3000)
export DP_HOST_PORTS ?= $(if $(filter-out 1,$(DP_REPLICAS)),8080-8085,8080)
export DP_METRICS_HOST_PORTS ?= $(if $(filter-out 1,$(DP_REPLICAS)),6060-6065,6060)
DEPS_TARGETS := postgres redis upstream prometheus grafana
COMPOSE_ARGS := -f infra/docker-compose.infra.yml -f infra/docker-compose.common.yml

.PHONY: help install install-mise install-tools install-deps install-node-deps install-go-deps test test-unit test-intg test-cp test-dp test-dp-linux cover fmt docs-check bpf-generate smoke-test infra-up infra-deps-up infra-down infra-deps-down db-migrate-dev db-migrate-deploy dev test-telemetry load-test

help:
	@printf '%s\n' "MeterGate targets: install install-mise install-tools install-deps install-node-deps install-go-deps test test-unit test-intg test-cp test-dp test-dp-linux cover fmt docs-check bpf-generate smoke-test infra-up infra-deps-up infra-down infra-deps-down db-migrate-dev db-migrate-deploy dev load-test"

# ---- Dependency installation --------------------------------------------------
# `make install` sets up a fresh machine: mise CLI -> pinned runtimes (.mise.toml) -> language deps.
# Docker images are pulled on demand by `make infra-deps-up`.
install: install-tools install-deps

install-mise:
	@if [ -n "$(MISE)" ]; then echo "mise already installed: $$($(MISE) --version)"; \
	else curl -fsSL https://mise.run | MISE_VERSION=$(MISE_VERSION) sh; fi

# Go and Node runtimes, pinned in .mise.toml.
install-tools: install-mise
	$(MISE) trust --yes
	$(MISE) install

install-deps: install-node-deps install-go-deps

# Control Plane (NestJS): exact versions from package-lock.json, then the Prisma client.
install-node-deps:
	$(MISE_EXEC)npm ci
	$(MISE_EXEC)npx prisma generate

# Data Plane (Go) modules. scripts/benchmark/loadtest.go uses only the standard library.
install-go-deps:
	cd src/dataplane && $(MISE_EXEC)go mod download && $(MISE_EXEC)go mod verify
infra-up: infra-deps-up
	@echo "Starting app..."
	docker-compose $(COMPOSE_ARGS) up $(if $(BUILD),--build,) -d

dev:
	@chmod +x scripts/dev.sh
	./scripts/dev.sh $(if $(OVERRIDE),--override-already-running,)

infra-down:
	@echo "Stopping infrastructure..."
	docker-compose $(COMPOSE_ARGS) down -v

infra-deps-up:
	@echo "Starting infrastructure dependencies only..."
	docker-compose $(COMPOSE_ARGS) up -d $(DEPS_TARGETS)
	@echo "Waiting for databases to initialize..."
	sleep 5
	@echo "Applying database schema and seeding..."
	DATABASE_URL=postgresql://metergate:metergate@localhost:5432/metergate?schema=public $(MISE_EXEC)npx prisma db push --accept-data-loss
	DATABASE_URL=postgresql://metergate:metergate@localhost:5432/metergate?schema=public $(MISE_EXEC)npm run prisma:seed

infra-deps-down:
	@echo "Stopping infrastructure dependencies only..."
	docker-compose $(COMPOSE_ARGS) rm -f -s -v $(DEPS_TARGETS)

db-migrate-dev:
	@echo "Creating Prisma migration..."
	DATABASE_URL=postgresql://metergate:metergate@localhost:5432/metergate?schema=public $(MISE_EXEC)npx prisma migrate dev

db-migrate-deploy:
	@echo "Deploying Prisma migrations..."
	DATABASE_URL=postgresql://metergate:metergate@localhost:5432/metergate?schema=public $(MISE_EXEC)npx prisma migrate deploy

# Includes the Data Plane's Linux run in Docker; SKIP_LINUX=1 leaves it out.
test: docs-check smoke-test test-cp test-dp $(if $(filter 1,$(SKIP_LINUX)),,test-dp-linux)

test-cp-unit:
	@echo "Running Control Plane unit tests..."
	$(MISE_EXEC)npm run test:unit

test-cp-intg: infra-deps-up
	@echo "Running Control Plane integration tests..."
	$(MISE_EXEC)npm run test:integration

test-cp: test-cp-unit test-cp-intg

test-dp-unit:
	cd src/dataplane && $(MISE_EXEC)make fmt-check
	@echo "Running Data Plane unit tests..."
	cd src/dataplane && $(MISE_EXEC)go test -v -short ./...
	@echo "Running Escape Analysis (Zero Allocation Check)..."
	cd src/dataplane && $(MISE_EXEC)make check-escapes

test-dp-intg: infra-deps-up
	@echo "Running Data Plane integration tests..."
	cd src/dataplane && $(MISE_EXEC)go test -v -tags=integration -run=Integration ./...

test-dp: test-dp-unit test-dp-intg

# epoll, io_uring, XDP and CPU pinning need a Linux kernel, so these runs use the pinned Go image
# on the compose network. On macOS the container gets the kernel of Docker's VM (Colima or Docker Desktop):
#   1. privileged: io_uring and XDP must work. Unit + in-process integration tests with the
#      coverage gate, then the allocation test (it skips under -race).
#   2. Docker's default seccomp profile blocks io_uring, so IO_ENGINE=auto must fall back to epoll.
DP_LINUX_IMAGE := golang:1.27.1-bookworm
DP_LINUX_RUN = docker run --rm --network metergate_default --cpus=2 \
	-v "$(CURDIR)":/src -v "$(shell $(MISE_EXEC)go env GOMODCACHE)":/go/pkg/mod -v metergate-gobuild:/root/.cache/go-build \
	-w /src/src/dataplane -e GOTOOLCHAIN=local -e GOFLAGS=-buildvcs=false \
	-e TEST_UPSTREAM_URL=http://upstream:80 -e REDIS_HOST=redis:6379

test-dp-linux: infra-deps-up
	@echo "Running Data Plane tests on Linux (privileged: io_uring, epoll, XDP)..."
	$(DP_LINUX_RUN) --privileged -e TEST_IO_URING=available -e TEST_XDP=required $(DP_LINUX_IMAGE) sh -c '\
		make cover COVER_OUT=/tmp/cover.out || exit 1; \
		go test -count=1 -tags=integration -run Allocations -v . > /tmp/alloc.txt; s=$$?; \
		grep -E "per request|^(ok|FAIL)" /tmp/alloc.txt; exit $$s'
	@echo "Running Data Plane tests on Linux (default seccomp: io_uring blocked)..."
	$(DP_LINUX_RUN) -e TEST_IO_URING=blocked $(DP_LINUX_IMAGE) go test -count=1 -race ./internal/engine/

# gofmt every Go file in the repo; test-dp-unit fails while any is left unformatted.
fmt:
	cd src/dataplane && $(MISE_EXEC)make fmt
	$(MISE_EXEC)gofmt -l -w scripts

# Relative links and #anchors in the repo's Markdown must resolve. GOWORK=off: the checker is its
# own module, outside a local go.work.
docs-check:
	cd scripts/docs-check && GOWORK=off $(MISE_EXEC)go vet ./... && GOWORK=off $(MISE_EXEC)go test ./... \
		&& GOWORK=off $(MISE_EXEC)go run . -root ../..

# Coverage gate on this OS: engine, overload, policy and shield each >= 85%.
cover: infra-deps-up
	cd src/dataplane && $(MISE_EXEC)make cover

# Rebuild the XDP object and its Go bindings (clang in the pinned builder image).
bpf-generate:
	cd src/dataplane && $(MISE_EXEC)make bpf-generate

test-unit: test-cp-unit test-dp-unit
test-intg: test-cp-intg test-dp-intg

smoke-test: infra-deps-up
	@echo "Running smoke tests..."
	./tests/smoke/smoke.sh

TEST_API_KEY ?= $(shell node -e "console.log(require('./seed.json').apiKey.plaintext)")
TEST_HEADER_NAME ?= x-api-key

test-telemetry:
	@echo "Running simple load generator to populate telemetry dashboard..."
	@for i in {1..50}; do \
		curl -s -o /dev/null -w "Req 1: %{http_code} " -H "$(TEST_HEADER_NAME): $(TEST_API_KEY)" http://localhost:8080/graphql; \
		curl -s -o /dev/null -w "Req 2: %{http_code} " -H "$(TEST_HEADER_NAME): $(TEST_API_KEY)" http://localhost:8080/tickets; \
		curl -s -o /dev/null -w "Req 3: %{http_code}\n" http://localhost:8080/graphql; \
		sleep 0.1; \
	done
	@echo "Load generation complete. Check Grafana at http://localhost:3001 (admin:admin)"

# Parameterised load / stress test.
# Sustains configurable QPS against the Data Plane and validates SLOs from prometheus-alerts.yaml.
# API key is auto-read from seed.json when not supplied (same approach as test-telemetry).
# Short names (QPS, DURATION, CONCURRENCY, CHAOS) and LOAD_TEST_* names are both accepted.
#   make load-test                              # M3-safe defaults: 3000 QPS for 30s, 50 workers
#   make load-test QPS=5000 DURATION=60s        # Custom run
#   make load-test CHAOS=true                   # Every request sends X-MeterGate-Chaos-Disable-Zero-Alloc: true; breach does not fail exit code
#   make load-test UPSTREAM_WAIT=200ms          # Overload scenario: whoami answers after 200ms; the report shows what was shed
LOAD_TEST_QPS         ?= $(or $(QPS),3000)
LOAD_TEST_DURATION    ?= $(or $(DURATION),30s)
LOAD_TEST_CONCURRENCY ?= $(or $(CONCURRENCY),50)
LOAD_TEST_API_KEY     ?= $(shell node -e "try{console.log(require('./seed.json').bench.apiKey.plaintext)}catch(e){}" 2>/dev/null)
LOAD_TEST_CHAOS       ?= $(or $(CHAOS),false)
LOAD_TEST_UPSTREAM_WAIT ?= $(UPSTREAM_WAIT)

load-test:
	@echo "Running MeterGate load test (QPS=$(LOAD_TEST_QPS), duration=$(LOAD_TEST_DURATION), concurrency=$(LOAD_TEST_CONCURRENCY), chaos=$(LOAD_TEST_CHAOS))..."
	$(MISE_EXEC)go run scripts/benchmark/loadtest.go \
		--qps=$(LOAD_TEST_QPS) \
		--duration=$(LOAD_TEST_DURATION) \
		--concurrency=$(LOAD_TEST_CONCURRENCY) \
		--chaos=$(LOAD_TEST_CHAOS) \
		$(if $(LOAD_TEST_UPSTREAM_WAIT),--upstream-wait=$(LOAD_TEST_UPSTREAM_WAIT),) \
		$(if $(LOAD_TEST_API_KEY),--api-key=$(LOAD_TEST_API_KEY),)
