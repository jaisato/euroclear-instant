# Load & Timeout Baseline Report (k6)

Measured locally on a single Linux/WSL2 Docker host (12 vCPU, Docker Engine + Compose) against the full Docker Compose stack (`make up-ci`: PostgreSQL 19, Redis 8, Redpanda, Temporal 1.32, Debezium 3.7, Rust `vop-service`, Go `payments-api`, `payments-worker`, `bank-simulator`, `fraud-detector`, `reconciliation`, and `sanctions-screener`) using digest-pinned `grafana/k6:1.0.0`.

## Reproducibility

```bash
# 1. Start stack (use `make up` instead of `make up-ci` when enabling OTEL_EXPORT=1 so Grafana LGTM runs)
make up-ci

# 2. Quick sustained verification (20 TPS, 15s, 100% settlement polling)
SMOKE=1 make load

# 3. Receiving-bank partition (<10s reversion) + 12s hang (9s dispatch timeout -> <10s uncertain -> pacs.028 resolution)
make load-timeout

# 4. Sustained stress profile with OTLP export to local Grafana LGTM (requires `make up`)
TPS=300 DURATION=10m OTEL_EXPORT=1 make load
```

## Measured Results (Single-Node Local Compose Baseline)

### 1. Sustained SEPA Instant Flow (`tests/load/sustained.js`)

| Profile | Arrival Rate | Total HTTP Reqs | HTTP Error Rate | `sepa_payment_errors` | `dropped_iterations` | VoP p50 / p95 / p99 | Payment Init p50 / p95 / p99 / p99.9 | E2E Settlement p50 / p95 / p99 | k6 Thresholds | Ledger Invariants (`ledgerctl verify`) |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Smoke (`SMOKE=1`, 15 s, 100% E2E poll) | 20 TPS (93.4 req/s) | 1,430 | **0.00%** | **0.00%** | 0 | 0.82 / 1.17 / 1.70 ms | **27.45 / 74.89 / 132.22 / 207.32 ms** | 187 / 750 / 1,258 ms | **PASS** | `ok: true`, 0 € drift, 0 duplicates |
| Saturation Stress (`TPS=100 DURATION=30s`, 10% E2E poll) | 100 TPS (528.2 req/s) | 22,739 | **0.00%** | > 0.1% (queue backlog) | 71 | 0.80 / 1.35 / 2.25 ms | 52.02 / 197.38 / 364.39 / 1,882.63 ms | 10,058 / 10,143 / 11,654 ms | **FAIL (saturated)** | `ok: true`, 0 € drift, 0 duplicates |

### 2. Receiving-Bank Partition & 12 s Timeout Scenario (`tests/load/bank-timeout.js`)

Run parameters: `TIMEOUT_ITERATIONS=6 TIMEOUT_VUS=3` (`n = 6` iterations per sub-scenario; `make load-timeout` defaults to `10` / `5`). Configures `bank-simulator` via `PUT /admin/faults` with per-BIC rules (`COBADEFFXXX` = `partition` 1.5 s, `BNPAFRPPXXX` = `timeout_12s` 12 s), injects intentional duplicate `Idempotency-Key` retries under both fault scenarios, and restores `mode: "accept"` in `teardown()` (and via shell `trap` on abnormal exit).

Under `timeout_12s`, `SendPacs008` hits its 9-second dispatch timeout before the 12-second receiving-bank hang, Temporal transitions the payment to `uncertain` (keeping the debtor liquidity hold protected), and `InquirePacs028` resolves the payment cleanly with zero stuck holds or duplicates.

| Metric | Measured Value | Threshold | Result |
| --- | --- | --- | --- |
| `http_req_failed` | **0.00%** (508 reqs) | `< 0.1%` | **PASS** |
| `sepa_payment_init_ms` (p50 / p95 / p99 / p99.9) | **29.38 / 45.15 / 47.85 / 48.46 ms** | `p99.9 < 250 ms` | **PASS** |
| `sepa_reverted_before_10s` (`partition` BIC, `n = 6`) | **100.0% (6/6)** | `100%` | **PASS** |
| `sepa_timeout12s_sla_guarded` (`timeout_12s` BIC, `n = 6`, `sawUncertain == true`) | **100.0% (6/6, max E2E 10.35 s)** | `100%` | **PASS** |
| `sepa_timeout_errors_total` (incl. duplicate retries in both scenarios) | **0** | `0` | **PASS** |
| `ledgerctl verify --json` | `ok: true`, `total_postings_sum: 0`, `unbalanced_journals: 0`, `mismatched_account_heads: 0`, `negative_accounts: 0`, `mismatched_active_holds: 0` | `0` drift | **PASS** |
| Duplicate payments (`uetr` / `(debtor_account_id, end_to_end_id)`) | **0** | `0` | **PASS** |

## Capacity Observations & Production Scaling Path (300–500 TPS)

1. **Rust VoP is CPU-bound and sub-3 ms at 100 TPS**: `vop-service` held `p99 = 2.25 ms` across ~3,000 requests over 30 s (100 req/s) with zero errors.
2. **HTTP reservation path stays zero-error at 528 req/s aggregate**: `payments-api` + PostgreSQL double-entry reservation + Redis EU sanctions screening returned `0.00%` HTTP errors across 22,739 requests.
3. **Single-node bottleneck identified honestly**: In local single-host Compose, `ledger`, `temporal`, and `temporal_visibility` share one un-tuned PostgreSQL 19 container, and all settlements serialize on one `settlement` omnibus row in `account_heads`. End-to-end settlement saturates above ~40 TPS on a single dev node (causing the 100 TPS stress run to fail latency thresholds as expected) while maintaining **100% accounting integrity (`0 €` drift, `0` duplicates)**.
4. **Reaching sustained 300–500 TPS in production**:
   - Dedicated CNPG cluster for `ledger` separated from Temporal persistence (tuned `shared_buffers`, `max_connections`, PgBouncer transaction pooling).
   - Sharded settlement omnibus sub-accounts (`settlement_00`..`settlement_15`, hashed by `payment_id % 16`) to eliminate single-row lock contention on `account_heads`.
   - Horizontal scaling of `payments-api` and `payments-worker` via the Helm chart HPA (`autoscaling.enabled=true`).
