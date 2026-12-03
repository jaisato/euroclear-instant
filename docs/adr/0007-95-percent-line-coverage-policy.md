# ADR-0007: ≥95 % Line-Coverage Policy per Component

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** EuroClear Instant Architecture
- **Related:** [ADR-0001](0001-go-payments-rust-vop.md), [ADR-0003](0003-temporal-10s-deadline-compensation.md)

## Context and Problem Statement

Payment systems fail on rarely-hit error paths: optimistic lock conflicts, PostgreSQL `23505` unique constraint violations, partial idempotency aborts, Temporal late-acceptance signals, circuit-breaker half-open probes, and fail-closed sanctions errors. Conventional 70–80 % coverage thresholds routinely leave those exact error branches untested.

At the same time, chasing 100 % coverage indiscriminately encourages brittle tests around trivial `main()` signal-wiring or artificially inflated assertions that do not verify real concurrency or behavioral invariants.

## Decision Drivers

- **Force testing of error, rollback, and edge-case branches** across all three stacks (`Go`, `Rust`, `TypeScript`).
- **Keep exclusions narrow, explicit, and audited in version control.**
- **Complement line coverage with behavioral proofs** (property-based tests, Temporal replay tests, 1,000-pair VoP dataset eval, Playwright E2E, k6 load/timeout, and 10k chaos invariants) that are measured independently rather than counted as coverage padding.

## Considered Options

1. **Hard CI gate of ≥95 % line coverage per component (`Go`, `Rust`, `TypeScript`) with narrow wiring-only exclusions, plus separate behavioral/invariant test suites.**
2. **80 % line coverage threshold (industry average).**
3. **100 % strict coverage including `cmd/*/main.go` entrypoints.**

## Decision Outcome

Chosen option: **Option 1 — ≥95 % per-component CI coverage gate + thin `main` pattern + dedicated behavioral suites**.

### Enforced Gates & Narrow Exclusions

| Component | Tool & Command | Threshold | Explicit Exclusions | Verified Coverage (Phase 6) |
|---|---|---|---|---|
| **Go (`services/payments`)** | `go test -race -covermode=atomic -coverpkg=./...` + `vladopajic/go-test-coverage/v2` (`.testcoverage.yml`) | **≥ 95.0 % total** | `(^\|/)cmd/[^/]+/main\.go$`, `\.pb\.go$`, `(^\|/)internal/gen/`, `(^\|/)mock_[^/]+\.go$`, `(^\|/)internal/testutil/` | **95.0 %** (`2,970 / 3,126`) |
| **Rust (`services/vop`)** | `cargo llvm-cov --workspace --locked --fail-under-lines 95` | **≥ 95.0 % lines** | `/src/main\.rs$` (process wiring only) | **97.10 %** (`4,453 / 4,586`) |
| **TypeScript (`services/console`)** | Vitest + `@vitest/coverage-v8` (`vitest.config.ts`) | **≥ 95 % lines, statements, functions; ≥ 90 % branches** | `.next/**`, `**/*.d.ts`, `*.config.*`, `e2e/**`, `tests/**`, `coverage/**`, `node_modules/**` | **99.07 % lines** (`967 / 976`), **100 % funcs** (`160 / 160`), **90.44 % branches** |

### Architectural Pattern: Thin Entrypoints, Testable App Packages

- Every Go binary in `services/payments/cmd/<name>/main.go` delegates immediately to `internal/app/<name>.Run(ctx, getenv, stdout, ...)` (with `cmd/healthcheck/main.go` delegating to `internal/platform/probe.Run(...)`), so configuration parsing, migrations, health checkers, HTTP routing, Temporal/Kafka wiring, and graceful shutdown are fully exercised by tests.
- Every Rust binary (`vop-service`, `sanctions-screener`) exposes its router/engine in `lib.rs` with injectable directories, clocks, and env readers, leaving `main.rs` as thin startup glue.
- Standalone behavioral suites — `tests/chaos/` (tested with `go test -race` in `ci.yml`), `tests/load/` (k6), `tests/vop-dataset/` (1,000-pair accuracy eval), and `services/console/e2e/` (Playwright) — prove end-to-end invariants without distorting unit/integration coverage metrics.

### Consequences

- **Positive:** Caught real edge-case bugs during development (e.g., duplicate `IBAN` race on `EnsureSettlementAccount`, fail-open OTLP init, BFF traceparent forwarding, circuit-breaker half-open probe exhaustion) before PRs reached `main`; every PR publishes exact coverage figures in GitHub Actions Job Summaries.
- **Negative:** Adding small features requires accompanying tests for failure branches, which slightly increases PR authoring effort (deliberately accepted for financial-core code).

## Pros and Cons of Rejected Options

- **80 % threshold:** Leaves `ErrInvalidTransition`, `ErrDuplicateIBAN`, circuit-breaker open/half-open transitions, and BFF body-limit paths largely uncovered.
- **100 % including `main()`:** Forces artificial subprocess-exec hacks to hit `os.Exit(1)` lines with zero safety benefit over the thin-entrypoint `internal/app/*` pattern.
