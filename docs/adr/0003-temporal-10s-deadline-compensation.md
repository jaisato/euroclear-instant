# ADR-0003: Temporal for the 10-Second Deadline and Compensation

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** EuroClear Instant Architecture
- **Related:** [ADR-0002](0002-immutable-ledger-outbox-debezium.md), [ADR-0004](0004-uncertain-outcome-protocol-vop-degradation.md)

## Context and Problem Statement

Regulation (EU) 2024/886 mandates that a SEPA Instant credit transfer either settles irrevocably or reverts within **10 seconds** of receipt. During those 10 seconds, a `payments-worker` process may crash (`SIGKILL`), a receiving PSP may hang for 12 seconds, or a network partition may drop the `pacs.002` acknowledgement after the receiving bank already credited the beneficiary.

We need an orchestration mechanism that enforces deterministic 10-second timers, survives worker crashes mid-flight, deduplicates concurrent workflow launches, and executes compensation (`RevertPayment` / `pacs.004`) safely without ever double-dispatching `pacs.008` or double-settling.

## Decision Drivers

- **Durable sub-second timers:** 10-second SLA deadlines must survive worker restarts without clock drift or cron polling jitter.
- **Strict non-retryability of irrevocable side effects:** `SendPacs008` must execute **at most once** (`MaximumAttempts = 1`) and never execute after the 10 s deadline (`ScheduleToCloseTimeout = 9s`).
- **Deterministic replay & unit testability:** Time-sensitive edge cases (9.8 s acceptance, 10.3 s late ACK, duplicate signals, worker crash mid-activity) must be tested deterministically without sleeping real wall-clock seconds.
- **Built-in deduplication:** Retried API launches for the same payment must never spawn a second concurrent workflow.

## Considered Options

1. **Temporal (`SCTInstPayment` workflow in `services/payments/internal/workflow/`) backed by PostgreSQL persistence.**
2. **Custom state machine persisted in PostgreSQL + polling cron/sweep workers.**
3. **Kafka/Redpanda choreography with delayed retry topics.**

## Decision Outcome

Chosen option: **Option 1 — Temporal durable workflows (`SCTInstPayment`)**.

### Key Implementation Mechanisms (`services/payments/internal/workflow/`)

- **Deterministic WorkflowID & Deduplication (`types.go`, `starter.go`):**
  - `WorkflowID = "sctinst:" + sha256(strings.ToUpper(debtorBIC) + "|" + debtorAccountID + "|" + endToEndID)` paired with `WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE`.
  - Matches PostgreSQL's `UNIQUE (debtor_account_id, end_to_end_id)` scope so retries cannot start a duplicate execution even if `payments-api` crashes immediately after committing the reservation.
- **Hard 10-Second SLA Race (`workflow.go`):**
  - Starts a durable `workflow.NewTimer(timerCtx, 10s)` **before** dispatching `SendPacs008`.
  - Configures `SendPacs008` with `RetryPolicy{MaximumAttempts: 1}` and `ScheduleToCloseTimeout: 9s` so a queued activity can never fire after the SLA window.
  - Uses `workflow.NewSelector` to race `deadlineTimer`, `dispatchFuture`, and asynchronous `psp-response` signals (validating `sig.UETR == in.UETR` and ignoring duplicate signals).
- **Idempotent Ledger Transitions (`activities.go`, `payments/service.go`):**
  - `SettlePayment`, `RevertPayment`, and `MarkUncertain` lock the payment row (`SELECT ... FOR UPDATE`) and enforce a monotonic state machine (`reserved -> settled | reverted | uncertain`, `uncertain -> settled | reverted`; terminal `settled` and `reverted` are idempotent on repeat and return `ErrInvalidTransition` on conflicting transitions).
- **Crash-resilient execution:**
  - Verified with Temporal's time-skipping `testsuite` (9.8 s `ACCP`, 10.3 s late `ACCP` triggering `pacs.004`, duplicate signals, `WorkflowReplayer` history compatibility) AND live `SIGKILL` restarts of `payments-worker` during chaos tests with **0 stuck workflows, 0 duplicate settlements, and 0 € drift** ([chaos-invariants.md](../results/chaos-invariants.md)).

### Consequences

- **Positive:** Complex time-bounded state transitions read as straightforward, deterministic Go code; full execution history is inspectable in Temporal UI (`euroclear-instant-temporal.jasato.com`); worker crashes resume automatically on restart; OpenTelemetry traces propagate seamlessly across workflow and activity boundaries via `contrib/opentelemetry`.
- **Negative:** Adds Temporal server + `temporal`/`temporal_visibility` databases (~2.5 GiB RAM on the CCX33 node) and requires workflow determinism discipline (enforced by `WorkflowReplayer` unit tests in `workflow_test.go`).

## Pros and Cons of Rejected Options

- **Bespoke Postgres state machine + cron sweeper:** Cron intervals (e.g. every 1–5 s) add unacceptable jitter against a 10 s SLA, require hand-rolled distributed lease locking to prevent two sweepers double-compensating, and lack built-in history replay/visibility.
- **Kafka/Redpanda choreography with delay topics:** Kafka has no native per-message exact 10 s timer or signal-vs-timer race semantics; distributed state becomes scattered across topics and hard to audit or replay deterministically.
