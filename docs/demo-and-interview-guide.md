# Interactive Demo Script & Technical Interview Defense Guide

This guide provides:
1. A **90-second interactive demo script** exercising every core capability of EuroClear Instant (VoP outcomes, 10-second Temporal SLA under a 12-second receiving-bank hang, double-entry audit trail, and Grafana Tempo trace drill-down).
2. **Evidence-backed architectural answers** to the three core Staff/Senior backend interview questions for this system, plus scaling ("what breaks first at 10× traffic?") and regulated-bank hardening checklists.

---

## Part 1 — 90-Second Interactive Demo Walkthrough

### Prerequisites (Local WSL2 / Linux Docker Compose)

```bash
# 1. Boot the full stack (infra + apps + Grafana LGTM observability)
make up

# 2. Seed funded demo debtor accounts (10000000-0000-4000-8000-000000000001..000020)
#    and then run one EU sanctions pre-screening pass:
./scripts/seed-load-accounts.sh
make sanctions-run

# 3. Verify all services and Grafana are healthy
OBS=1 make smoke
```

> [!TIP]
> `scripts/seed-load-accounts.sh` creates 20 funded debtor accounts (`10000000-0000-4000-8000-000000000001` through `...000020`). Paste `10000000-0000-4000-8000-000000000001` into the Console's **Debtor Account ID** field (replacing the placeholder `11111111-1111-4111-8111-111111111111` in `presets.ts`), or create your own debtor account via `POST /v1/accounts`.

Open the local UIs:
- **EuroClear Instant Console:** `http://localhost:23000` (or `https://euroclear-instant.jasato.com` when deployed to production)
- **Grafana LGTM (Dashboards + Tempo Traces):** `http://localhost:23001` (`admin` / `admin`)
- **Temporal UI:** `http://localhost:28233`
- **Redpanda Console:** `http://localhost:28088`

### Demo Sequence (5 Scenarios in 90 Seconds)

Five quick-select presets are preloaded in [presets.ts](../services/console/lib/presets.ts) and backed by [directory.rs](../services/vop/crates/vop-service/src/directory.rs) (the 4 VoP scenarios below plus a 5th **Trading Name (Legal)** preset matching `"Inditex"` against `"Industria de Diseño Textil, S.A."` on `ES9121000418450200051332`):

1. **`MTCH` Happy Path (< 200 ms E2E):**
   - Select **Exact Match (`MTCH`)** (`María García López`, `ES7921000813610123456789`, `CAIXESBBXXX`, `€250.00`).
   - Click **1. Verify Payee (VoP)** -> green `MTCH` badge in `VopResultCard.tsx` showing sub-millisecond `latency_us` (with `rules_version: 2.0.0-sim` returned in the `/api/vop` JSON payload).
   - Click **2. Authorise & Send Instant Transfer** -> `PaymentLiveStatus.tsx` streams status over SSE (`/api/payments/[id]/stream`) from `reserved` to `settled` with the generated **UETR** and **EndToEndId**.
   - Open `LedgerAuditPanel.tsx` -> observe the exact two immutable double-entry journals (`SEPA Instant hold ...` / `hold:` and `SEPA Instant settle ...` / `settle:`) summing to `0 €` across `debtor/available`, `debtor/held`, and `settlement/available`.

2. **`CMTC` Close Match with EPC Suggested Name:**
   - Select **Close Match (`CMTC`)** (`Maria Garcia` -> registered holder `María García López`).
   - Click **1. Verify Payee (VoP)** -> amber warning displays `suggested_name: "María García López"` with a one-click button to adopt the registered name (or explicitly acknowledge liability).

3. **`NMTC` APP-Fraud Liability Gate (Anti-Enumeration):**
   - Select **Name Mismatch (`NMTC`)** (`Max Mustermann` on `DE89370400440532013000`, `COBADEFFXXX`).
   - Click **1. Verify Payee (VoP)** -> red `NMTC` alert: `suggested_name` is **omitted** and internal `score` is **withheld** to prevent name enumeration / hill-climbing. The submit button stays disabled until the payer explicitly checks the liability acknowledgement box.

4. **`NOAP` Per-PSP Circuit Breaker Degradation ([ADR-0004](adr/0004-uncertain-outcome-protocol-vop-degradation.md)):**
   - Select **PSP Degraded (`NOAP`)** (`DE44500105175407324931`, `FAILDEFFXXX`).
   - Click **1. Verify Payee (VoP)** -> `vop-service` degrades cleanly to `NOAP` (`degraded: true`: calls 1–2 return `reason_code: PSP_UNAVAILABLE`, and call 3+ short-circuits immediately with `CIRCUIT_OPEN`) without blocking healthy Spanish/German banks.

5. **12-Second Receiving-Bank Timeout & Distributed Trace:**
   - In `FaultInjectorPanel.tsx` (backed by `/api/faults` -> `bank-simulator` `PUT /admin/faults`), click the global **`12s Timeout (pacs.004)`** (or **`Partition (NOOR)`**) preset — or apply a per-BIC rule via `PUT /api/faults` (`by_bic`) — and submit a transfer.
   - Watch the live SLA timer in `PaymentLiveStatus.tsx`: at 9 s, `SendPacs008` times out without blind retry; Temporal transitions the payment to **`uncertain`** (keeping the debtor hold `active` so funds cannot be double-spent) and resolves it via **`pacs.028`** (`InquirePacs028`) -> either `reverted` (on `RJCT`/`NOOR`) or settled-once + `pacs.004` return (on late `ACCP`).
   - Reset `bank-simulator` to **`accept`**, inspect the complete end-to-end trace in Grafana Tempo (`http://localhost:23001`), and verify zero drift from the CLI:
     ```bash
     (cd services/payments && DATABASE_URL="postgres://ledger:${LEDGER_DB_PASSWORD:-ledger-local}@127.0.0.1:${POSTGRES_PORT:-25432}/ledger?sslmode=disable" go run ./cmd/ledgerctl verify --json)
     ```
     Expected: `{"ok":true,"total_postings_sum":0,"unbalanced_journals":0,"mismatched_account_heads":0,"negative_accounts":0,"mismatched_active_holds":0}`.

---

## Part 2 — Technical Interview Defense (Core Architecture Questions)

### Question 1
> **ES:** *«¿Qué sucede exactamente si el commit en PostgreSQL finaliza con éxito pero el proceso cae milisegundos antes de publicar en Kafka?»*
> **EN:** *“What happens if the PostgreSQL commit succeeds, but the process crashes milliseconds before publishing to Kafka?”*

**Answer (grounded in [ADR-0002](adr/0002-immutable-ledger-outbox-debezium.md)):**

Nothing is lost because the application process **never publishes directly to Kafka/Redpanda in the hot path** (eliminating the dual-write failure mode completely):

1. **Atomic single-transaction commit:** Inside `services/payments/internal/ledger/store.go` (`CreateHoldTx`, `SettleHoldTx`, `ReleaseHoldTx`, and `InsertOutboxTx` called by `MarkUncertain` in `services/payments/internal/payments/service.go`), the domain event (`FundsReserved`, `PaymentSettled`, `PaymentReverted`, or `PaymentUncertain`) — including the W3C `trace_parent` — is inserted into the `outbox` table (`services/payments/migrations/00001_ledger_schema.sql`) inside the **exact same PostgreSQL ACID transaction** as the journal, postings, hold, and payment row.
2. **WAL durability precedes client acknowledgment:** By the time `COMMIT` returns, PostgreSQL has already flushed the `outbox` row to its Write-Ahead Log (`wal_level=logical`). If `payments-api` or `payments-worker` receives `SIGKILL` one millisecond later, the ledger change and its event exist atomically in WAL.
3. **Out-of-process CDC tailing:** **Debezium Server** (`deploy/platform/debezium/deployment.yaml`, `deploy/compose/debezium/`) tails the PostgreSQL logical replication slot (`dbz_outbox_slot`) via the Outbox Event Router SMT and publishes the record to Redpanda topic `payments.events.v1` partitioned by `aggregate_id` (`payment_id`).
4. **Effectively-once downstream consumption:** Because CDC guarantees **at-least-once** delivery (Debezium could re-emit an event after a restart), `fraud-detector` (`services/payments/internal/fraud/`) deduplicates on `event_id` (the outbox UUID) using an atomic two-state Redis Lua script (`pending -> done`), preventing duplicate velocity increments or duplicate fraud alerts.
5. **Verified by tests:** Proven both by crash-recovery integration tests (`services/payments/internal/events/`) and live `SIGKILL` worker restarts under chaos (`docs/results/chaos-invariants.md`).

---

### Question 2
> **ES:** *«¿Por qué elegir doble entrada inmutable frente a actualizar una columna de saldo con `SELECT FOR UPDATE`?»*
> **EN:** *“Why choose an immutable double-entry ledger over updating a mutable balance column with `SELECT FOR UPDATE`?”*

**Answer (grounded in [ADR-0002](adr/0002-immutable-ledger-outbox-debezium.md) & [C4 Sequence 3](architecture/c4-and-sequences.md#sequence-3--double-entry-accounting-lifecycle-account_heads--deferred-zero-sum-triggers)):**

A mutable `UPDATE accounts SET balance = balance - $1` row destroys causal history and lets a single application bug silently create or destroy money. In EuroClear Instant, immutability + double-entry turns accounting correctness into a **database-enforced mathematical invariant**:

1. **Conservation of money at the DB engine layer:** In `services/payments/migrations/00001_ledger_schema.sql`, `journals` and `postings` are protected by `BEFORE UPDATE OR DELETE` triggers (`prevent_ledger_mutation()`) that unconditionally reject mutations, and by deferred constraint triggers (`trg_journals_balanced`, `trg_postings_zero_sum`) that assert `COUNT(*) >= 2` and `SUM(amount_minor) = 0` on every `COMMIT`. All amounts use exact `BIGINT` EUR minor units (zero floating-point drift).
2. **Fast reads without scanning history — plus provable non-drift:** `account_heads` stores an O(1) materialized balance snapshot (`available_minor`, `held_minor`, `last_seq`, `allow_negative`) with a composite FK to `accounts(id, allow_negative)` and `CHECK (allow_negative OR available_minor >= 0)`. Crucially, `account_heads` is never trusted blindly: `ledgerctl verify --json` (`VerifyInvariantsTx` in a single `REPEATABLE READ` snapshot) recomputes every account's balance from `SUM(postings)` and verifies `mismatched_account_heads == 0`.
3. **Deadlock-free concurrency without coarse locking:** `ledger.postJournalTx` updates participating `account_heads` rows in **strictly ascending `account_id` UUID order** with optimistic sequence verification (`WHERE account_id = $1 AND last_seq = $5`) before inserting `journals` and `postings` (and `resolveHoldTx` enforces lock order `holds -> sorted account_heads`). This eliminates AB-BA deadlocks under parallel traffic.
4. **Regulator-grade auditability & clean reversions:** Reversals (`ReleaseHoldTx`) and returns never erase history — they append a compensating journal, preserving full traceability for SEPA disputes, EU audits, and 24/7 `camt.053` reconciliation (`services/payments/internal/recon/`).
5. **Measured proof:** Zero drift (`0 €`, `total_postings_sum: 0`, `mismatched_account_heads: 0`) across `rapid` property-based tests, 22,739 k6 load requests, and 10,000+ chaotic concurrent transfers ([chaos-invariants.md](results/chaos-invariants.md)).

---

### Question 3
> **ES:** *«Si el banco receptor no confirma a los 9,8 segundos, ¿cómo evitas acreditar dos veces si el acuse llega a los 10,3 segundos?»*
> **EN:** *“If the receiving bank hasn’t confirmed by 9.8 seconds, how do you avoid crediting twice if the acknowledgement arrives at 10.3 seconds?”*

**Answer (grounded in [ADR-0003](adr/0003-temporal-10s-deadline-compensation.md) & [ADR-0004](adr/0004-uncertain-outcome-protocol-vop-degradation.md)):**

Avoiding double credit (and unbacked settlement loss) requires **five cooperating layers** across `payments-api`, Temporal (`SCTInstPayment`), `bank-simulator`, and PostgreSQL:

1. **Deterministic single-instance orchestration:** `payments-api` starts `SCTInstPayment` with a deterministic `WorkflowID = sctinst:<sha256(debtorBIC|debtorAccountID|endToEndId)>` and `WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE`, backed by HTTP `Idempotency-Key` SHA-256 locks and PostgreSQL `UNIQUE (debtor_account_id, end_to_end_id)` + `UNIQUE (uetr)`. A client or gateway retry cannot spawn a second payment or workflow.
2. **Zero blind retries & zero SCT fallback:** Inside `services/payments/internal/workflow/workflow.go`, `SendPacs008` is configured with `RetryPolicy{MaximumAttempts: 1}` and `ScheduleToCloseTimeout: 9s` (`DefaultDispatchTimeout`), raced against a durable 10 s SLA timer (`DefaultExecutionDeadline`). We **never** send a second `pacs.008` and **never** fall back to regular SEPA Credit Transfer.
3. **Hold preserved in `uncertain` state at the deadline:** When the 9 s dispatch timeout or 10 s deadline triggers without finality, the workflow calls `MarkUncertain` (`payments.status = 'uncertain'`, emitting `PaymentUncertain`), **keeping the debtor liquidity hold `active`** so the payer cannot re-spend funds that may already be in flight at the beneficiary bank.
4. **Status inquiry (`pacs.028`) + late signal handling (`10.3 s` `ACCP`):** The workflow enters an exponential-backoff `InquirePacs028` loop (`500 ms -> 4 s`, up to 5 attempts) while listening on the `psp-response` Temporal signal channel:
   - If the receiving bank confirms `RJCT` / `NOOR` (never received/credited), `RevertPayment` safely releases the hold back to debtor `available_minor` (`status = 'reverted'`).
   - If the late `ACCP` arrives at **10.3 s** (`isLate() == true`), the workflow does **not** ignore it or release the hold — because the receiving bank has irrevocably credited the beneficiary! Instead, it calls **`SettlePayment` exactly once** (matching the receiving bank's `camt.053` statement so clearing books stay balanced) and immediately invokes **`SendPacs004Return`** (`ReasonCode: "TM01"`, returning `PaymentResult{LateAcceptance: true, ReturnRequested: true}`) to recover funds through the formal ISO 20022 payment-return flow.
5. **Monotonic database state machine (`SELECT ... FOR UPDATE`):** Even if a late webhook signal and a `pacs.028` poll both deliver `ACCP` concurrently, `payments.Service.SettlePayment` (`services/payments/internal/payments/service.go`) locks the `payments` row (`lockPaymentTx` `FOR UPDATE`) and returns an idempotent `nil` no-op if `pay.Status == StatusSettled`, while `ledger.SettleHoldTx` locks the `holds` row (`FOR UPDATE`) and rejects any non-`active` hold with `ErrHoldAlreadyResolved` — making double-posting structurally impossible.
6. **Verified by tests:** Proven deterministically via Temporal time-skipping tests (`services/payments/internal/workflow/workflow_test.go`) and live against `bank-simulator` `timeout_12s` + duplicate `Idempotency-Key` retries in `make load-timeout` (`100%` `uncertain` SLA guard, `0` duplicates, `0 €` drift; [load-baseline.md](results/load-baseline.md)).

---

## Part 3 — Bonus Senior/Staff Questions

### What Breaks First at 10× Traffic (and How to Scale)?

Measured honestly on single-node Compose ([load-baseline.md](results/load-baseline.md)):

1. **First bottleneck (~40 TPS E2E on single node): Single `settlement` omnibus row in `account_heads` + shared Postgres I/O** (`ledger` and `temporal` sharing one un-tuned container).
   - *Fix:* Separate CNPG PostgreSQL clusters for `ledger` and `temporal` (with PgBouncer transaction pooling), and **shard the omnibus settlement account** into 16 sub-accounts (`settlement_00..15`, selected by `payment_id % 16`) so parallel settlements no longer serialize on a single `account_heads` row.
2. **Second bottleneck: Single-node Temporal matching/history throughput & single `payments-worker` pod.**
   - *Fix:* Enable Helm HPA (`autoscaling.enabled=true`) + PDBs (`pdb.enabled=true`) across a multi-AZ Kubernetes cluster, scale `payments-worker` replicas and Temporal `history`/`matching` shards.
3. **Third bottleneck: Debezium single-task WAL throughput & Redis single-threaded fraud Lua windows.**
   - *Fix:* Partition `payments.events.v1` (`16–32` partitions keyed by `payment_id`), scale `fraud-detector` consumer group replicas, and move Redis to Redis Cluster / Valkey sharded by `debtor_account_id` hash tags.

### Hardening Checklist Before Operating as a Regulated EU PSP

Because EuroClear Instant is a portfolio architecture, moving to a real licensed EU PSP (under PSD2/PSD3, DORA, and Regulation (EU) 2024/886) would add:
- **Clearing connectivity:** mTLS + HSM-signed `pacs.008` / `pacs.002` / `pacs.004` / `pacs.028` connectivity to **ECB TIPS** or **EBA Clearing RT1** (replacing `bank-simulator`).
- **Real EPC VoP Directory (EDS):** Mutual TLS + JWS-signed requests against the official **EPC Directory Service** and real responding PSP endpoints (replacing the seeded directory in `vop-service`).
- **Real Sanctions & AML:** Licensed EU FSF + UN + OFAC feeds with real-time delta ingestion, analyst case management, and SAR filing workflows.
- **Multi-region Active-Active / DORA compliance:** Multi-AZ synchronous PostgreSQL replication (`RPO = 0`), external KMS/HSM key custody (replacing SOPS/age), immutable WORM audit storage, and formal penetration testing.
