.PHONY: check-escapes pre-commit test lint fmt fmt-check bpf-generate cover

check-escapes:
	@echo "Running Escape Analysis (Enforcing Zero-Allocation on Hot Path)..."
	@# Both targets: each OS compiles its own engine files (epoll/io_uring on linux, kqueue on darwin).
	@for os in linux darwin; do GOOS=$$os go build -gcflags="-m" ./... 2>&1; done | \
		grep "escapes to heap" | sort -u | \
		grep -E "^(internal/policy|internal/cache|internal/engine|internal/overload)/" | \
		grep -vF -f .escapeignore > .escapes_filtered || true; \
	if [ -s .escapes_filtered ]; then \
		echo "ERROR: Heap allocation detected in hot path!"; \
		cat .escapes_filtered; \
		rm -f .escapes_filtered; \
		exit 1; \
	else \
		echo "SUCCESS: Hot path is allocation-free!"; \
		rm -f .escapes_filtered; \
		exit 0; \
	fi

test:
	@echo "Running tests with race detector..."
	go test -v -race ./...

fmt:
	gofmt -l -w .

fmt-check:
	@files=$$(gofmt -l .); if [ -n "$$files" ]; then \
		echo "ERROR: gofmt needed (run make fmt):"; echo "$$files"; exit 1; \
	fi

lint: fmt-check
	@echo "Running govet..."
	go vet ./...

pre-commit: lint test check-escapes
	@echo "Pre-commit checks passed successfully."

# bpf2go needs clang, so the XDP object is built in the pinned Go builder. Its output is committed.
BPF_IMAGE := golang:1.27.1-bookworm
BPF_APT := clang-14=1:14.0.6-12 llvm-14=1:14.0.6-12 libbpf-dev=1:1.1.2-0+deb12u1

bpf-generate:
	docker run --rm -v "$(CURDIR)/../..":/src -v "$(shell go env GOMODCACHE)":/go/pkg/mod -w /src/src/dataplane \
		-e GOTOOLCHAIN=local -e GOFLAGS=-buildvcs=false $(BPF_IMAGE) sh scripts/bpf-generate.sh "$(BPF_APT)"

# Statement coverage of unit + in-process integration tests on this OS (needs Redis and whoami
# from make infra-deps-up). Fails when a key package is under COVER_MIN%.
COVER_MIN := 85
COVER_PKGS := internal/engine internal/overload internal/policy internal/shield
COVER_OUT ?= $(or $(TMPDIR),/tmp)/metergate-dp-cover.out

cover:
	go test -count=1 -race -tags=integration -coverpkg=./internal/... -coverprofile=$(COVER_OUT) ./...
	@awk -v min=$(COVER_MIN) -v pkgs="$(COVER_PKGS)" -f scripts/cover.awk $(COVER_OUT) > $(COVER_OUT).txt; \
		status=$$?; sort $(COVER_OUT).txt; rm -f $(COVER_OUT).txt; exit $$status
