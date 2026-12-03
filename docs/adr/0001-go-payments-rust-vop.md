# ADR-0001: Go for the Payments Core, Rust for VoP (vs Java 25 Virtual Threads)

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** EuroClear Instant Architecture
- **Related:** [ADR-0005](0005-parameterised-versioned-vop-rules.md), [ADR-0006](0006-single-node-k3s-helm-cloudflare-tunnel.md)

## Context and Problem Statement

EuroClear Instant executes SEPA Instant (SCT Inst) credit transfers under Regulation (EU) 2024/886 within a hard **10-second** end-to-end execution window, preceded by a synchronous **Verification of Payee (VoP)** check and daily/intraday **EU sanctions pre-screening**, running inside a single-node **Hetzner CCX33 (32 GiB RAM)** Kubernetes cluster alongside PostgreSQL, Redpanda, Temporal, Debezium, Redis, and Grafana LGTM.

We must choose the implementation language(s) for:
1. The transactional payments core (`payments-api`, `payments-worker`, `bank-simulator`, `fraud-detector`, `reconciliation`, `ledgerctl`).
2. The CPU-intensive Unicode/fuzzy matching VoP engine (`vop-service`) and XML EU sanctions pre-screener (`sanctions-screener`).

## Decision Drivers

- **Predictable tail latency (p99 / p99.9):** VoP must respond in `< 5 ms` p99; payment initiation targets `< 250 ms` p99.9 without stop-the-world GC spikes.
- **Container memory density:** Seven application workloads (six Go/Rust deployments plus `console`, alongside the `sanctions-screener` CronJob — seven distroless Go/Rust container images in total) share 32 GiB RAM with six stateful infrastructure services.
- **First-class Temporal, PostgreSQL, and Kafka SDKs:** Production-grade deterministic workflow replay (`go.temporal.io/sdk`), `pgx/v5`, and `franz-go`.
- **Memory safety & zero-allocation string processing:** Unicode NFKD normalization, diacritic folding, Jaro-Winkler, OSA Damerau-Levenshtein, and European phonetic rules run on untrusted user strings on every transfer.
- **Operational simplicity:** Static distroless images (`CGO_ENABLED=0` for Go; static musl/glibc-minimal for Rust) with fast cold start and minimal CVE surface.

## Considered Options

1. **Go 1.27 modular monolith for the payments core + Rust 1.100 workspace (`vop-core`, `vop-service`, `sanctions-screener`) for VoP and sanctions.**
2. **Java 25 with Virtual Threads (`StructuredTaskScope`) and Spring Boot / Quarkus for all backend services.**
3. **Rust across the entire backend (payments core + VoP).**
4. **Go across the entire backend (payments core + VoP).**

## Decision Outcome

Chosen option: **Option 1 — Go 1.27 modular monolith (`services/payments`) + Rust 1.100 workspace (`services/vop`)**.

- `services/payments` compiles seven lean static binaries (`api`, `worker`, `banksim`, `fraud`, `recon`, `ledgerctl`, `healthcheck`) from a single Go module sharing `internal/ledger`, `internal/iso20022`, `internal/idempotency`, `internal/workflow`, and `internal/platform/telemetry`.
- `services/vop` compiles `vop-service` (axum/tokio HTTP service) and `sanctions-screener` (batch EU FSF XML parser + Redis publisher) from a shared `vop-core` library crate, ensuring identical Unicode normalization and matching rules across live VoP and daily sanctions pre-screening.

### Measured Evidence

- **VoP micro-benchmark & HTTP latency:** `vop-core` Criterion micro-benchmarks match pairs in `~1.0–2.6 µs` per comparison (`1.015 µs` natural person, `2.600 µs` legal entity), and `vop-service` via `payments-api` measured **`p50 = 0.80 ms`, `p95 = 1.35 ms`, `p99 = 2.25 ms`** under 100 TPS sustained load ([load-baseline.md](../results/load-baseline.md)).
- **Payments initiation latency:** `payments-api` (EU sanctions Redis lookup + ACID hold + Outbox insert + Temporal start) measured **`p50 = 27.45 ms`, `p99 = 132.22 ms`, `p99.9 = 207.32 ms`** in smoke verification.
- **Memory footprint:** All 7 distroless Go/Rust containers run comfortably within `64–128 MiB` memory requests (`deploy/helm/euroclear-instant/values.yaml`), leaving ample headroom for PostgreSQL, Temporal, Redpanda, and Grafana LGTM on a 32 GiB node.

### Consequences

- **Positive:** Sub-millisecond GC pauses in Go and zero GC in Rust; native official Temporal Go SDK (`WorkflowReplayer` determinism tests); zero-copy XML parsing (`quick-xml`) and shared normalization logic between VoP and sanctions in Rust; distroless images with 0 CRITICAL Trivy findings.
- **Negative:** Two backend toolchains (`go` + `cargo`), two linters (`golangci-lint` + `clippy`/`cargo-deny`), and a network hop (`payments-api -> vop-service`) between Go and Rust. Mitigated by `Makefile` unified targets (`make lint`, `make test`, `make cover`), `scripts/cargo.sh` containerized Rust wrapper, and W3C `traceparent` propagation across the HTTP boundary.

## Pros and Cons of Rejected Options

- **Java 25 + Virtual Threads:** Excellent throughput and strong adoption in Spanish retail banking, plus official Temporal Java SDK. Rejected for this deployment because 6–7 JVM processes impose significantly higher baseline RSS (typically 256–512 MiB+ per container) and warmup jitter on a single 32 GiB node, and GraalVM native-image complicates Temporal reflection/serialization. Note: in an enterprise bank already standardized on Java 25, a JVM modular monolith is a completely viable alternative.
- **All-Rust backend:** Temporal's Rust SDK is newer and less battle-tested for complex workflow replay than Go/Java, and Go's compile/iteration speed + `pgx/v5` + `franz-go` ecosystem are stronger for I/O-bound orchestration.
- **All-Go backend:** Viable, but separating VoP + sanctions into Rust gives GC-free deterministic latency for CPU-bound string matching, enforces stricter compile-time invariants on untrusted Unicode/XML inputs, and isolates VoP as an independently scalable EPC boundary.
