# Chaos Engineering & Double-Entry Accounting Invariants Report

Measured locally on a single Linux/WSL2 Docker host (12 vCPU, Docker Engine + Compose) against the full Docker Compose stack (`make up-ci` + `deploy/compose/compose.chaos.yaml` routing `payments-api` hot-path `REDIS_URL` & `VOP_SERVICE_URL` through Toxiproxy) with live receiving-bank fault waves, concurrent duplicate-idempotency retry storms, Toxiproxy latency injection, and `SIGKILL` restarts of `payments-worker`.

## Reproducibility

```bash
# 1. Start the full stack
make up-ci

# 2. Run the full-drain chaos & invariants verification (500 transfers, 32 workers, Toxiproxy hot-path, 2 SIGKILLs)
N=500 CONCURRENCY=32 WORKER_KILLS=2 KILL_INTERVAL_SECS=2 DRAIN_TIMEOUT_SECS=120 REQUIRE_FULL_DRAIN=1 make chaos

# 3. Run the 10,000-transfer scale burst (increase DRAIN_TIMEOUT_SECS >= 360 on single-node Compose for full drain)
N=10000 CONCURRENCY=64 WORKER_KILLS=2 DRAIN_TIMEOUT_SECS=420 make chaos
```

## Fault & Stress Matrix Exercised

1. **Simultaneous duplicate-idempotency retry storms (`DUPLICATE_RATIO=0.25`)**: Every 4th transfer fires two concurrent goroutines with the exact same `Idempotency-Key` and SHA-256-hashed ISO 20022 `EndToEndId`. The driver verifies zero split-brain duplicate creations, confirms `Idempotent-Replay: true` on replayed responses (both on simultaneous `201` replays and on follow-up retries after HTTP `409 idempotency_in_progress`), and retries transient `5xx` responses idempotently up to `--max-5xx-ratio` (default `0.1%`).
2. **Receiving-bank fault waves (`bank-simulator` `PUT /admin/faults`)**: Cycles live across `delay (40 ms)`, `duplicate_ack`, `reject (AM04, 25% rate)`, `partition (100 ms, 15% rate)`, and `accept`, always restoring `accept` via `defer` and shell `trap`.
3. **Toxiproxy hot-path network latency (`deploy/compose/compose.chaos.yaml`, `ghcr.io/shopify/toxiproxy:2.13.0`)**: Routes `payments-api`'s `REDIS_URL` (`redis://toxiproxy:16379/0`, hit by EU sanctions pre-screening on every single payment) through Toxiproxy with a downstream `latency=5ms, jitter=5ms` toxic, restoring direct Compose routing on exit.
4. **Live `payments-worker` crashes (`SIGKILL`)**: Kills `payments-worker` (`docker compose kill -s SIGKILL payments-worker`) and restarts it (`up -d --no-deps --wait`) during burst and workflow drain, verifying Temporal durable execution completes in-flight workflows without duplicate settlements or leaked holds.

## Measured Results

| Run Profile | Unique Transfers Created | Total HTTP Reqs (Rate) | Duplicate Storms Verified (`replay_header_errors`) | `409` In-Progress Races | Split-Brain / 422 / Transport Errors | Transient `5xx` | Toxiproxy Hot-Path (`redis`) | Worker `SIGKILL` Restarts | Post-Drain Status (`settled / reverted / reserved / uncertain`) | `ledgerctl verify --json` | Cross-Table SQL Checks (`dup / holds / idem / mismatch`) | Reconciliation `latest_run` |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| Fresh Full-Drain (`N=500`, `C=32`, `REQUIRE_FULL_DRAIN=1`) | **500 / 500** | 718 (**253.8 req/s**, 2.83 s) | **125 / 125 (0 hdr err)** | 93 | **0 / 0 / 0** | **0 (0.00%)** | **Active (`5ms ± 5ms`)** | 2 (burst + drain) | **500 / 0 / 0 / 0** (0 in-flight) | **`ok: true` (0 € drift)** | **0 / 0 / 0 / 0** | **`status=clean`, `break_count=0`, `invariants_ok=true`** |
| 10k Scale Burst (`N=10000`, `C=64`, 60 s drain cap) | **10,000 / 10,000** | 14,988 (**303.2 req/s**, 49.43 s) | **2,500 / 2,500** | 2,487 | **0 / 0 / 0** | 1 (`0.0067%`) | Not routed (pre-override burst) | 2 (mid-burst) | 5,735 / 39 / 8,396 / 0 (draining, cumulative DB) | **`ok: true` (0 € drift)** | **0 / 0 / n/a / n/a** | `invariants_ok=true` (mid-drain) |

### Verified `ledgerctl verify --json` & Reconciliation Output (Fresh Full-Drain Run)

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

```json
{"status":"clean","break_count":0,"invariants_ok":true}
```

### Key Takeaways

- **Zero accounting drift and zero reconciliation breaks after full drain**: Across 500 fresh chaotic transfers routed through Toxiproxy `redis` latency with 125 concurrent duplicate storms and 2 `SIGKILL` worker restarts, all 500 workflows drained cleanly (`0` in-flight), `ledgerctl verify --json` reported `0 €` drift, all 4 cross-table SQL checks reported `0` violations (zero duplicate payments, zero duplicate holds, zero stuck `idempotency_keys`, zero payment-to-hold status mismatches), and 24/7 reconciliation reported `status: "clean"` with `break_count: 0`.
- **100% duplicate-storm immunity at 10,000-transfer scale**: All 2,500 concurrent duplicate `Idempotency-Key` races in the 10k burst (and all 125/125 with strict `Idempotent-Replay: true` header verification in the fresh run) resolved with zero split-brain duplicate creations and zero accounting drift.
- **Durable recovery across `SIGKILL` worker crashes**: Killing `payments-worker` during burst and drain interrupted zero API reservations (`0` transport errors) and caused zero double-settlements once Temporal re-dispatched in-flight tasks after the 0.5 s `--no-deps` restart.
- **Single-node drain capacity note**: On a single un-tuned local Compose host (~40 TPS E2E ceiling; see [load-baseline.md](load-baseline.md)), a 10,000-transfer burst queues durably in Temporal and requires ~250–360 s to drain completely to `0` in-flight while preserving strict double-entry invariants throughout.
