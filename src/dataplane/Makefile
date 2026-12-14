.PHONY: check-escapes pre-commit test lint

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
