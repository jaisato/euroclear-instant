# ADR-0004: Uncertain-Outcome Protocol and VoP Degradation under the IPR

- **Status:** Accepted
- **Date:** 2026-12-03
- **Deciders:** EuroClear Instant Architecture
- **Related:** [ADR-0003](0003-temporal-10s-deadline-compensation.md), [ADR-0005](0005-parameterised-versioned-vop-rules.md)

## Context and Problem Statement

Regulation (EU) 2024/886 (Instant Payments Regulation) creates three distinct operational failure modes where naive error handling causes either **duplicate payments**, **regulatory non-compliance**, or **total payment outages**:
1. **Network timeout / partition after dispatching `pacs.008`:** The originating PSP does not know whether the receiving PSP credited the beneficiary. Blindly retrying `pacs.008`, falling back to regular SEPA Credit Transfer (SCT), or immediately releasing funds when a late `ACCP` arrives at 10.3 s can cause double credit or unbacked settlement loss.
2. **Receiving PSP VoP responder outage or slowness:** VoP is mandatory prior to authorization, yet an external responding PSP's VoP endpoint may be down or slow. Failing closed on VoP would let a single broken beneficiary bank halt outbound instant payments; waiting indefinitely would destroy checkout UX.
3. **EU Sanctions screening directory outage:** Unlike VoP (a fraud-warning service that allows payer acknowledgement), executing a transfer without EU financial sanctions screening is a legal violation.

## Decision Drivers

- **Zero duplicate payments:** Never issue a second `pacs.008` and never fall back to standard SCT when an instant transfer's outcome is unknown.
- **Strict clearing consistency:** If the receiving PSP irrevocably credited the beneficiary (`ACCP`), even after the 10 s SLA, the ledger must reflect settlement and initiate a formal `pacs.004` return request rather than pretending the money never left.
- **Regulatory separation between VoP (fail-open to `NOAP` with warning) and EU Sanctions (fail-closed `503`/`403`).**

## Considered Options

1. **Asymmetric resilience protocols:** Never blindly retry `pacs.008` / never fall back to SCT (use `uncertain` + `pacs.028` inquiry + late `pacs.004` return); fail-open per-PSP VoP circuit breaker to `NOAP`; fail-closed EU sanctions pre-screening (`403`/`503`).
2. **Symmetric fail-closed / blind retry:** Retry `pacs.008` on timeout (or fall back to standard SCT), reject payments (`503`) whenever any external VoP responder is slow/down, and run synchronous fuzzy EU sanctions screening inline on every transfer.
3. **Symmetric fail-open:** Immediately release debtor holds on 10 s timeout without inquiring via `pacs.028`, and allow transfers to proceed if the Redis sanctions directory is unreachable.

## Decision Outcome

Chosen option: **Option 1 — Three explicit, asymmetric resilience protocols**.

### 1. Uncertain-Outcome Payment Protocol (`services/payments/internal/workflow/workflow.go`)

- If `SendPacs008` returns a transport error, times out at `DefaultDispatchTimeout` (9 s), or the 10 s deadline fires before finality:
  1. The workflow **never retries `SendPacs008`** and **never falls back to SCT**.
  2. It calls `MarkUncertain` (setting `payments.status = 'uncertain'`, emitting `PaymentUncertain` via Outbox, and **keeping the debtor liquidity hold `active`** so funds cannot be double-spent).
  3. It runs an exponential-backoff **`pacs.028` status inquiry loop** (`DefaultInquiryMaxAttempts = 5`, `500 ms -> 4 s`) while continuing to listen for late `psp-response` signals:
     - If `pacs.028` / signal returns **`RJCT`** (e.g., `NOOR` unknown at beneficiary bank): calls `RevertPayment` -> releases hold back to debtor `available_minor` and marks `reverted`.
     - If `pacs.028` / signal returns **`ACCP` after the 10 s deadline (`isLate() == true`)**: calls `SettlePayment` **exactly once** (preserving clearing consistency with the receiving PSP's `camt.053` statement) and immediately issues **`SendPacs004Return`** (`ReasonCode: ReasonTimeoutInquiry` / `"TM01"`, returning `PaymentResult{LateAcceptance: true, ReturnRequested: true}`) to recover the funds through the scheme return flow.
     - If all inquiry attempts remain unresolved: leaves status `uncertain` with the hold intact for 24/7 reconciliation & operator triage (`docs/runbooks/reconciliation-break-incident.md`).

### 2. Per-PSP VoP Circuit Breaker & Graceful Degradation (`services/vop/crates/vop-service/src/circuit_breaker.rs`)

- `vop-service` maintains an isolated `Closed -> Open -> HalfOpen` circuit breaker keyed by **responding PSP BIC / country+bank prefix** (`psp_routing_key`), with a strict per-call timeout (`VOP_CALL_TIMEOUT`, default `500 ms` < outer `REQUEST_TIMEOUT`).
- When a responding PSP times out, errors, or its circuit is `Open`, `vop-service` **degrades cleanly to EPC outcome `NOAP`** (`degraded: true`, `requires_acknowledgement: true`, `reason_code: PSP_TIMEOUT | PSP_UNAVAILABLE | CIRCUIT_OPEN`), without tripping unrelated PSPs.
- Similarly, `payments-api`'s `vopclient` (`services/payments/internal/vopclient/client.go`) fails open to `NOAP` (`degraded: true`) if `vop-service` itself is unreachable, recording `euroclear_vop_outcomes_total{outcome="NOAP",degraded="true"}` and triggering the `VopCircuitBreakerOpen` alert (`deploy/platform/monitoring/alerts.yaml`).
- In the Console UI (`services/console/components/TransferSimulator.tsx`), `CMTC`, `NMTC`, and `NOAP` all display an explicit warning and require **payer liability acknowledgement** before enabling transfer submission.

### 3. Fail-Closed EU Sanctions Pre-Screening (`services/vop/crates/sanctions-screener/`, `services/payments/internal/sanctions/`)

- Because full fuzzy sanctions screening against the EU Financial Sanctions File (FSF) cannot run synchronously inside a 10 s payment path, `sanctions-screener` pre-screens the entire customer base via a daily Kubernetes CronJob (`0 4 * * *`, with `networkPolicy.sanctionsEgress.enabled: false` by default and intraday ETag/SHA-256 skip when triggered manually or on a shorter schedule) and publishes SHA-256-hashed IBAN verdicts (`sanc:{sha256(iban)}`) to Redis, audited in `sanctions_runs` and the append-only `sanctions_audit` table (`00003_sanctions_audit.sql`, protected by `trg_sanctions_audit_immutable`).
- At payment initiation, `payments-api` performs a sub-millisecond in-memory Redis lookup (`GET sanc:{sha256(iban)}`):
  - Hit `blocked` -> HTTP **`403 Forbidden`** (`sanctions_blocked`), zero hold created.
  - Missing snapshot or Redis unavailable -> HTTP **`503 Service Unavailable`** (`sanctions_unavailable`) — **strictly fail-closed** (verified live when starting a fresh stack before running `sanctions-screener`).

### Consequences

- **Positive:** Zero duplicate payments across 12 s receiving-bank timeouts and partitions (`bank-timeout.js`: 100% `< 10 s` reversion on partition, 100% `< 10 s` `uncertain` SLA guard on 12 s hang, 0 duplicates); isolated VoP degradation prevents cascading outages across European PSPs; sanctions compliance cannot be bypassed by a Redis outage.
- **Negative:** An `uncertain` payment temporarily locks debtor liquidity until `pacs.028` confirms finality (acceptable and legally preferable to double-spending or overdraft exposure); fresh environments must execute `sanctions-screener` after seeding customer accounts.

## Pros and Cons of Rejected Options

- **Symmetric fail-closed / blind retry:** Retrying `pacs.008` or falling back to SCT risks double crediting the beneficiary if the original transfer actually settled; failing closed on VoP turns any slow external European bank into a platform-wide outbound outage; inline fuzzy sanctions screening blows the 10 s latency budget.
- **Symmetric fail-open:** Releasing holds on timeout without confirming via `pacs.028` lets a payer spend funds that the receiving bank already credited (unbacked bank loss); failing open on Redis sanctions outages violates Regulation (EU) 2024/886 Article 5d obligations.
