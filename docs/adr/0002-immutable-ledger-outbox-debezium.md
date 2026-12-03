# ADR-0002: Immutable Double-Entry Ledger + Transactional Outbox with Debezium

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** EuroClear Instant Architecture
- **Related:** [ADR-0003](0003-temporal-10s-deadline-compensation.md), [ADR-0004](0004-uncertain-outcome-protocol-vop-degradation.md)

## Context and Problem Statement

Every SEPA Instant payment mutates customer liquidity (reserve hold -> settle or release) and must publish domain events (`FundsReserved`, `PaymentSettled`, `PaymentReverted`, `PaymentUncertain`) to downstream streaming consumers (`fraud-detector` and future audit/analytics pipelines; `reconciliation` independently queries PostgreSQL and `camt.053` directly). Two classic failure modes destroy financial integrity:
1. **Mutable balance columns (`UPDATE accounts SET balance = balance - $1`):** lose audit trail, allow silent drift between history and current balance, and make post-incident root-cause analysis impossible.
2. **Dual writes (commit PostgreSQL, then publish to Kafka/Redpanda in application code):** if the process crashes or the broker is unreachable in the milliseconds between `COMMIT` and `Produce`, the ledger changes without ever emitting an event (or vice versa), silently blinding downstream fraud detection and event consumers.

## Decision Drivers

- **Zero-sum accounting invariant enforced at the database layer:** no bug in application code may create or destroy money.
- **Immutability:** committed journals and postings must be append-only (`UPDATE`/`DELETE` forbidden).
- **Exact integer money arithmetic:** zero floating-point rounding drift (`BIGINT` EUR minor units / euro cents).
- **At-least-once event delivery with atomic database commit:** no lost events across process crashes.
- **Low operational RAM footprint:** avoid Kafka Connect JVM cluster overhead on a single-node deployment.

## Considered Options

1. **Append-only double-entry ledger (`journals`, `postings`, `account_heads`, `holds`) with PostgreSQL deferred zero-sum triggers + `outbox` table streamed by Debezium Server (WAL logical replication) to Redpanda.**
2. **Mutable `accounts.balance` column with `SELECT ... FOR UPDATE` and application-level dual write to Redpanda.**
3. **Append-only ledger + polling relay (`SELECT ... FROM outbox WHERE published = false`) running as a Go worker.**
4. **Append-only ledger + Debezium on full Apache Kafka Connect cluster.**

## Decision Outcome

Chosen option: **Option 1 — Immutable double-entry ledger + Transactional Outbox + Debezium Server CDC**.

### Key Implementation Mechanisms

- **Schema & database-enforced invariants (`services/payments/migrations/00001_ledger_schema.sql`):**
  - `journals` and `postings` have `BEFORE UPDATE OR DELETE` triggers (`prevent_ledger_mutation()`) raising `restrict_violation`.
  - Deferred constraint triggers (`trg_journals_balanced`, `trg_postings_zero_sum`) execute `assert_journal_balanced()` at `COMMIT`, requiring `COUNT(*) >= 2` postings and `SUM(amount_minor) = 0` per journal.
  - `account_heads` stores per-account verifiable balance snapshots (`last_seq`, `available_minor`, `held_minor`, `allow_negative`) with a composite FK to `accounts(id, allow_negative)` and `CHECK (allow_negative OR available_minor >= 0)`.
  - `ledger.postJournalTx` (`services/payments/internal/ledger/store.go`) updates participating `account_heads` rows in **strictly ascending `account_id` UUID order** with optimistic sequence checks (`WHERE account_id = $1 AND last_seq = $5`) before inserting `journals` and `postings`, eliminating AB-BA deadlocks under high concurrency.
- **Transactional Outbox + Debezium Server (`deploy/platform/debezium/deployment.yaml`, `deploy/compose/debezium/`):**
  - `CreateHoldTx`, `SettleHoldTx`, `ReleaseHoldTx`, and `MarkUncertain` insert the domain event into `outbox` inside the **same PostgreSQL transaction** as the journal/postings/payment update, carrying W3C `trace_parent`.
  - Debezium Server (`3.7.1.Final`, Quarkus-based, no Kafka Connect cluster) reads PostgreSQL's `wal_level=logical` replication slot (`dbz_outbox_slot`) using the Outbox Event Router SMT and publishes events to Redpanda topic `payments.events.v1` partitioned by `aggregate_id` (`payment_id`).
  - Consumers (`fraud-detector`) deduplicate idempotently on `event_id` (outbox UUID) via an atomic two-state Redis Lua script (`pending -> done`), making at-least-once CDC effectively-once for fraud alerts.
- **Continuous verification (`ledgerctl verify --json` & `reconciliation`):**
  - `VerifyInvariants` checks all 5 global invariants in a single `REPEATABLE READ` snapshot: `total_postings_sum == 0`, `unbalanced_journals == 0`, `mismatched_account_heads == 0`, `negative_accounts == 0`, and `mismatched_active_holds == 0`.

### Consequences

- **Positive:** Crash between `COMMIT` and Kafka publish is impossible to lose an event — PostgreSQL WAL already durably contains the `outbox` row before `COMMIT` returns. Verified by property-based tests (`rapid`), `OutboxRelay` crash-recovery tests (`redpandatest`), and 10,000+ chaotic concurrent transfers with **`0 €` drift** ([chaos-invariants.md](../results/chaos-invariants.md)).
- **Negative:** Logical replication slot (`dbz_outbox_slot`) retains WAL if Debezium stops for an extended period (mitigated by `DebeziumReplicationSlotInactive` and `DebeziumWalLagHigh` Prometheus alerts in `deploy/platform/monitoring/alerts.yaml` and runbook `docs/runbooks/postgres-backup-restore.md`). Single omnibus settlement row in `account_heads` serializes settlement commits above ~40 TPS on single-node Compose (scaling path: shard settlement omnibus into `settlement_00..15`).

## Pros and Cons of Rejected Options

- **Mutable balance + dual write:** Violates auditability and creates unrecoverable silent drift between ledger state and downstream fraud/event streams on process crash.
- **Polling outbox relay:** Works (and is implemented as `internal/events.OutboxRelay` for isolated integration tests), but adds polling latency and extra `SELECT`/`UPDATE` write amplification on PostgreSQL compared to WAL tailing with Debezium.
- **Kafka Connect cluster:** Adds heavy JVM memory overhead and REST worker management unnecessary when Debezium Server streams directly from PostgreSQL to Redpanda.
