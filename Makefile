SHELL := bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help

PAYMENTS := services/payments
CONSOLE  := services/console
CARGO    := ./scripts/cargo.sh
COVERAGE_MIN ?= 95

##@ General
.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage: make \033[36m<target>\033[0m\n"} /^[a-zA-Z0-9_.-]+:.*?##/ { printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

.PHONY: setup
setup: ## Install console dependencies and pre-commit hooks
	cd $(CONSOLE) && npm ci
	@if command -v pre-commit >/dev/null; then \
	  pre-commit install --hook-type pre-commit --hook-type commit-msg; \
	else \
	  echo "pre-commit not installed (pipx install pre-commit)"; \
	fi

##@ Quality
.PHONY: lint lint-go lint-rust lint-web
lint: lint-go lint-rust lint-web ## Lint every component

lint-go: ## gofmt + go vet (payments)
	@cd $(PAYMENTS) && out="$$(gofmt -l . 2>&1)"; if [ -n "$$out" ]; then echo "$$out"; exit 1; fi
	cd $(PAYMENTS) && go vet ./...

lint-rust: ## rustfmt + clippy (vop)
	$(CARGO) fmt --all -- --check
	$(CARGO) clippy --workspace --all-targets -- -D warnings

lint-web: ## eslint + tsc (console)
	cd $(CONSOLE) && npm run lint && npm run typecheck

.PHONY: test test-go test-rust test-web
test: test-go test-rust test-web ## Run all tests

test-go: ## Go tests with the race detector
	cd $(PAYMENTS) && go test -race ./...

test-rust: ## Rust tests
	$(CARGO) test --workspace

test-web: ## Vitest suite
	cd $(CONSOLE) && npm test

.PHONY: cover cover-go cover-rust cover-web
cover: cover-go cover-rust cover-web ## Enforce >=95% line coverage per component

cover-go: ## Go coverage gate (excludes cmd/*/main.go wiring)
	cd $(PAYMENTS) && go test -race -covermode=atomic -coverpkg=./... -coverprofile=cover.out ./...
	cd $(PAYMENTS) && grep -v -E '/cmd/[^/]+/main\.go:' cover.out > cover.gate.out
	@cd $(PAYMENTS) && total=$$(go tool cover -func=cover.gate.out | awk '/^total:/ {sub("%","",$$3); print $$3}'); \
	  echo "Go coverage: $${total}% (min $(COVERAGE_MIN)%)"; \
	  awk -v t="$$total" -v m="$(COVERAGE_MIN)" 'BEGIN { exit (t+0 >= m+0) ? 0 : 1 }'

cover-rust: ## Rust coverage gate (excludes main.rs wiring)
	$(CARGO) llvm-cov --workspace --ignore-filename-regex 'main\.rs$$' --fail-under-lines $(COVERAGE_MIN) --summary-only

cover-web: ## Vitest coverage gate (thresholds in vitest.config.ts)
	cd $(CONSOLE) && npm run test:coverage

##@ Build
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
GO_LDFLAGS := -s -w \
  -X github.com/jaisato/euroclear-instant/services/payments/internal/version.Version=$(VERSION) \
  -X github.com/jaisato/euroclear-instant/services/payments/internal/version.Commit=$(COMMIT)

.PHONY: build
build: ## Build all binaries and the console
	cd $(PAYMENTS) && CGO_ENABLED=0 go build -trimpath -ldflags "$(GO_LDFLAGS)" -o bin/ ./cmd/...
	$(CARGO) build --workspace --release
	cd $(CONSOLE) && npm run build
