# Chaos Engineering & Double-Entry Accounting Invariants Report

Measured locally on a single Linux/WSL2 Docker host (12 vCPU, Docker Engine + Compose) against the full Docker Compose stack (`make up-ci` + `--profile chaos` Toxiproxy) with live receiving-bank fault waves, concurrent duplicate-idempotency retry storms, Toxiproxy latency injection, and mid-flight `SIGKILL` restarts of `payments-worker`.

## Reproducibility

```bash
# 1. Start the full stack
make up-ci

# 2. Run the default 10,000-transfer chaos & invariants suite
make chaos

# 3. Run the fast CI profile (1,000 transfers, 32 workers, 2 mid-flight SIGKILL restarts)
N=1000 CONCURRENCY=32 WORKER_KILLS=2 make chaos
```

## Fault & Stress Matrix Exercised

1. **Simultaneous duplicate-idempotency retry storms (`DUPLICATE_RATIO=0.25`)**: Every 4th transfer fires two concurrent goroutines with the exact same `Idempotency-Key` and ISO 20022 `EndToEndId`. The driver verifies zero split-brain duplicate creations and confirms exact `Idempotent-Replay: true` matching the primary `payment.id` whenever the second goroutine receives HTTP `409 Conflict` (`idempotency_in_progress`).
2. **Receiving-bank fault waves (`bank-simulator` `PUT /admin/faults`)**: Cycles live every 4 s across `delay (40 ms)`, `duplicate_ack`, `reject (AM04, 25% rate)`, `partition (100 ms, 15% rate)`, and `accept`, always restoring `accept` via `defer` and shell `trap`.
3. **Toxiproxy network latency (`ghcr.io/shopify/toxiproxy:2.13.0`)**: Injects downstream `latency=15ms, jitter=10ms` toxic on `vop-service` during the chaos window and removes it on exit.
4. **Live `payments-worker` crashes (`SIGKILL`)**: Kills `payments-worker` mid-flight (`docker compose kill -s SIGKILL payments-worker`) and restarts it (`up -d --no-deps --wait`), verifying Temporal durable execution resumes in-flight workflows without duplicate settlements or leaked holds.

## Measured Results

| Run Profile | Unique Transfers Created | Total HTTP Reqs (Rate) | Duplicate Storms Verified | `409` In-Progress Races | Split-Brain / 422 / Transport Errors | Transient `5xx` | Bank Fault Waves | Worker `SIGKILL` Restarts | `ledgerctl verify --json` | Duplicate Payments / Holds | Reconciliation `invariants_ok` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Full Scale (`N=10000`, `CONCURRENCY=64`) | **10,000 / 10,000** | 14,988 (**303.2 req/s**, 49.43 s) | **2,500 / 2,500 (100%)** | 2,487 | **0 / 0 / 0** | 1 (`0.0067%`) | 12 | 2 | **`ok: true` (0 € drift)** | **0 / 0** | **`true`** |
| CI Profile (`N=1000`, `CONCURRENCY=32`) | **1,000 / 1,000** | 1,500 (**252.8 req/s**, 5.93 s) | **250 / 250 (100%)** | 250 | **0 / 0 / 0** | **0 (`0.00%`)** | 2 | 2 | **`ok: true` (0 € drift)** | **0 / 0** | **`true`** |

### Verified `ledgerctl verify --json` Output (Post-Chaos, > 15,000 Cumulative Transfers)

```json
{
  "ok": true,
  "total_postings_sum": 0,
  "unbalanced_journals": 0,
  "mismatched_account_heads": 0,
  "negative_accounts": 0,
  "mismatched_active_holds": 0
}
```

### Key Takeaways

- **Zero accounting drift across 10,000+ concurrent chaotic transfers**: Every single double-entry journal sums to `0`, every `account_heads` snapshot matches the sum of immutable `postings`, zero customer accounts ever went negative, and every active liquidity hold matches `account_heads.held_minor`.
- **100% duplicate-storm immunity**: All **2,500 / 2,500** concurrent duplicate `Idempotency-Key` races resolved cleanly (`2,487` caught in-flight via HTTP `409`, followed by verified `Idempotent-Replay: true` returning the identical `payment.id`), with **0 duplicate `uetr`**, **0 duplicate `(debtor_account_id, end_to_end_id)`**, and **0 duplicate holds**.
- **Durable recovery across `SIGKILL` worker crashes**: Killing `payments-worker` mid-flight interrupted zero API reservations (`0` transport errors) and caused zero double-settlements once restarted (`up -d --no-deps --wait` recovered in 0.5 s).
- **Single-node drain behavior**: At 303 req/s reservation rate on a single local Compose host, Temporal queues in-flight workflows durably and drains them continuously after the burst without losing a single cent or violating any invariant (see [load-baseline.md](load-baseline.md) for the production horizontal scaling path).
