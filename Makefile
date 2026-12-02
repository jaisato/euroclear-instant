SHELL := bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help

PAYMENTS := services/payments
CONSOLE  := services/console
CARGO    := ./scripts/cargo.sh
COVERAGE_MIN ?= 95
# Keep in sync with .github/workflows/ci.yml (COVERAGE_MIN is also set in
# services/payments/.testcoverage.yml and services/console/vitest.config.ts).
GOLANGCI_LINT_VERSION    := v2.15.0
GO_TEST_COVERAGE_VERSION := v2.23.0
GOVULNCHECK_VERSION      := v1.10.0
GITLEAKS_VERSION         := v8.30.0
OPENTOFU_VERSION         := 1.9.1
TFLINT_VERSION           := v0.55.1
HELM_VERSION             := 3.17.3
KUBECONFORM_VERSION      := v0.6.7-alpine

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
.PHONY: lint lint-go lint-rust lint-web lint-infra lint-helm
lint: lint-go lint-rust lint-web lint-infra lint-helm ## Lint every component

lint-go: ## gofmt + golangci-lint (payments) and chaos driver vet
	@cd $(PAYMENTS) && out="$$(gofmt -l . 2>&1)"; if [ -n "$$out" ]; then echo "$$out"; exit 1; fi
	@cd tests/chaos && out="$$(gofmt -l . 2>&1)"; if [ -n "$$out" ]; then echo "$$out"; exit 1; fi
	@cd tests/chaos && go vet ./...
	@if command -v golangci-lint >/dev/null; then \
	  cd $(PAYMENTS) && golangci-lint run; \
	else \
	  docker run --rm -v "$(CURDIR):/repo" -v eci-go-cache:/root/.cache -v eci-go-mod:/go/pkg/mod \
	    -w /repo/$(PAYMENTS) golangci/golangci-lint:$(GOLANGCI_LINT_VERSION) golangci-lint run; \
	fi

lint-rust: ## rustfmt + clippy + cargo-deny (vop)
	$(CARGO) fmt --all -- --check
	$(CARGO) clippy --workspace --all-targets --locked -- -D warnings
	$(CARGO) deny --locked check

lint-web: ## eslint + tsc (console)
	cd $(CONSOLE) && npm run lint && npm run typecheck

lint-infra: ## tofu fmt/validate + tflint (infra/tofu)
	docker run --rm -v "$(CURDIR)/infra/tofu:/work:ro" -w /work \
	  ghcr.io/opentofu/opentofu:$(OPENTOFU_VERSION) fmt -check -recursive
	docker run --rm -v "$(CURDIR)/infra/tofu:/work:ro" -w /work \
	  -e TF_DATA_DIR=/tmp/.terraform \
	  -e TF_VAR_state_passphrase="local-validation-only-dummy-passphrase-32" \
	  --entrypoint /bin/sh ghcr.io/opentofu/opentofu:$(OPENTOFU_VERSION) -c \
	  'tofu init -backend=false -input=false && tofu validate'
	docker run --rm -v "$(CURDIR)/infra/tofu:/work:ro" -w /work \
	  ghcr.io/terraform-linters/tflint:$(TFLINT_VERSION) --recursive

lint-helm: ## helm lint + template + kubeconform (deploy/helm & deploy/platform)
	docker run --rm -v "$(CURDIR)/deploy:/deploy:ro" alpine/helm:$(HELM_VERSION) \
	  lint --strict /deploy/helm/euroclear-instant
	docker run --rm -v "$(CURDIR)/deploy:/deploy:ro" alpine/helm:$(HELM_VERSION) \
	  lint --strict /deploy/helm/euroclear-instant -f /deploy/helm/euroclear-instant/values-prod.yaml
	docker run --rm -v "$(CURDIR)/deploy:/deploy:ro" alpine/helm:$(HELM_VERSION) \
	  lint --strict /deploy/helm/euroclear-instant -f /deploy/helm/euroclear-instant/values-local-k3d.yaml
	docker run --rm -v "$(CURDIR)/deploy:/deploy:ro" alpine/helm:$(HELM_VERSION) \
	  template euroclear-instant /deploy/helm/euroclear-instant -n euroclear \
	  -f /deploy/helm/euroclear-instant/values-prod.yaml \
	  | docker run --rm -i ghcr.io/yannh/kubeconform:$(KUBECONFORM_VERSION) \
	    -strict -ignore-missing-schemas -kubernetes-version 1.32.0 -summary
	docker run --rm -v "$(CURDIR)/deploy:/deploy:ro" alpine/helm:$(HELM_VERSION) \
	  template euroclear-instant /deploy/helm/euroclear-instant -n euroclear \
	  -f /deploy/helm/euroclear-instant/values-local-k3d.yaml \
	  --set autoscaling.enabled=true --set pdb.enabled=true \
	  | docker run --rm -i ghcr.io/yannh/kubeconform:$(KUBECONFORM_VERSION) \
	    -strict -ignore-missing-schemas -kubernetes-version 1.32.0 -summary
	docker run --rm -v "$(CURDIR)/deploy/platform:/platform:ro" ghcr.io/yannh/kubeconform:$(KUBECONFORM_VERSION) \
	  -strict -ignore-missing-schemas -kubernetes-version 1.32.0 -summary \
	  /platform/namespaces.yaml /platform/rbac /platform/cnpg /platform/debezium /platform/cloudflared /platform/monitoring /platform/observability /platform/traefik/ops-ingresses.yaml

.PHONY: secrets vuln
secrets: ## Scan git history for leaked secrets (gitleaks)
	docker run --rm -v "$(CURDIR):/repo" -w /repo ghcr.io/gitleaks/gitleaks:$(GITLEAKS_VERSION) \
	  git --redact --verbose --config .gitleaks.toml .

vuln: ## Go vulnerability scan (govulncheck)
	cd $(PAYMENTS) && go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

.PHONY: test test-go test-rust test-web vop-bench
test: test-go test-rust test-web ## Run all tests

test-go: ## Go tests with the race detector
	cd $(PAYMENTS) && go test -race ./...
	cd tests/chaos && go test -race ./...

test-rust: ## Rust tests (includes 1,000-pair VoP dataset eval)
	$(CARGO) test --workspace

vop-bench: ## Run VoP 1,000-pair accuracy eval and criterion micro-benchmarks
	$(CARGO) test -p vop-core --test dataset_eval -- --nocapture
	$(CARGO) bench -p vop-core --bench vop_bench -- --quick

test-web: ## Vitest suite
	cd $(CONSOLE) && npm test

.PHONY: cover cover-go cover-rust cover-web
cover: cover-go cover-rust cover-web ## Enforce >=95% line coverage per component

cover-go: ## Go coverage gate (config in .testcoverage.yml)
	cd $(PAYMENTS) && go test -race -covermode=atomic -coverpkg=./... -coverprofile=cover.out ./...
	cd $(PAYMENTS) && go run github.com/vladopajic/go-test-coverage/v2@$(GO_TEST_COVERAGE_VERSION) --config=.testcoverage.yml

cover-rust: ## Rust coverage gate (excludes src/main.rs wiring)
	$(CARGO) llvm-cov --workspace --locked --ignore-filename-regex '/src/main\.rs$$' --fail-under-lines $(COVERAGE_MIN) --summary-only

cover-web: ## Vitest coverage gate (thresholds in vitest.config.ts)
	cd $(CONSOLE) && npm run test:coverage

##@ Local environment (Docker Compose)
COMPOSE     := docker compose -f deploy/compose/compose.yaml
COMPOSE_DEV := $(COMPOSE) -f deploy/compose/compose.dev.yaml

.PHONY: up up-infra up-ci dev down reset ps logs smoke sanctions-run
up: ## Full stack: infra + apps + observability (built images)
	$(COMPOSE) --profile infra --profile apps --profile obs up -d --build --wait --wait-timeout 600

up-infra: ## Infrastructure only (Postgres, Redis, Redpanda, Temporal)
	$(COMPOSE) --profile infra up -d --wait --wait-timeout 300

up-ci: ## infra + apps (no obs), used by CI
	$(COMPOSE) --profile infra --profile apps up -d --build --wait --wait-timeout 600

dev: ## Infra in containers + apps with hot reload (Ctrl+C to stop apps)
	$(COMPOSE_DEV) --profile infra --profile apps up --build

down: ## Stop every service (keeps volumes)
	$(COMPOSE) --profile infra --profile apps --profile jobs --profile obs --profile chaos down --remove-orphans

reset: ## Stop everything and DELETE local volumes (databases, topics)
	$(COMPOSE_DEV) --profile infra --profile apps --profile jobs --profile obs --profile chaos down -v --remove-orphans

ps: ## Service status
	$(COMPOSE) --profile infra --profile apps --profile obs --profile chaos ps

logs: ## Follow logs (S=service to filter)
	$(COMPOSE) --profile infra --profile apps --profile obs --profile chaos logs -f --tail=200 $(S)

smoke: ## Smoke-test the running environment (OBS=1 to include Grafana)
	./scripts/smoke.sh $(if $(OBS),--with-obs,)

.PHONY: e2e load load-timeout chaos
e2e: ## Run Playwright E2E smoke tests against the running Console stack
	cd $(CONSOLE) && npm run test:e2e

load: ## Run k6 sustained SEPA Instant load test (TPS=300 DURATION=10m, SMOKE=1 for quick check)
	./scripts/run-k6.sh sustained

load-timeout: ## Run k6 receiving-bank partition & 12s timeout SLA verification
	./scripts/run-k6.sh bank-timeout

chaos: ## Run chaos & accounting invariants suite (N=10000 CONCURRENCY=64 WORKER_KILLS=2)
	./scripts/chaos.sh

sanctions-run: ## Run one EU sanctions pre-screening pass against Compose Postgres + Redis
	$(COMPOSE) --profile infra --profile apps --profile jobs run --rm --no-deps -e SANCTIONS_FORCE_REFRESH=true sanctions-screener

##@ Local Kubernetes (k3d / WSL2 parity)
.PHONY: k3d-up k3d-down
k3d-up: ## Create local k3d cluster and apply namespaces + CI RBAC
	k3d cluster create euroclear --agents 0 --k3s-arg "--disable=traefik@server:0" -p "28080:80@loadbalancer"
	kubectl apply -f deploy/platform/namespaces.yaml
	kubectl apply -f deploy/platform/rbac/ci-deployer-rbac.yaml

k3d-down: ## Delete local k3d cluster
	k3d cluster delete euroclear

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
