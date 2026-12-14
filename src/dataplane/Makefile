.PHONY: check-escapes pre-commit test lint bpf-generate

check-escapes:
	@echo "Running Escape Analysis (Enforcing Zero-Allocation on Hot Path)..."
	@# Both targets: each OS compiles its own engine files (epoll/io_uring on linux, kqueue on darwin).
	@for os in linux darwin; do GOOS=$$os go build -gcflags="-m" ./... 2>&1; done | \
		grep "escapes to heap" | sort -u | \
		grep -E "^(internal/policy|internal/cache|internal/engine)/" | \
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

lint:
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
