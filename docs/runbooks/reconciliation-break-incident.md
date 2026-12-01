# Runbook: Reconciliation Break & SEPA Instant SLA Incident

> **Alerts**: `ReconciliationBreakDetected`, `SepaInstantLatencyHigh`, `SepaInstantSlaBreach`, `VopCircuitBreakerOpen`

## Golden Rule

The EuroClear Instant ledger (`journals`, `postings`) is **strictly append-only and immutable**. **NEVER run `UPDATE` or `DELETE` on `journals` or `postings`.** Any real accounting correction must be booked as a new balanced compensating journal entry.

## 1. Assess Blast Radius Immediately

```bash
# 1. Check latest reconciliation breaks & liquidity position
curl -fsS https://euroclear-instant.jasato.com/api/reconciliation/report | jq '{latest_run, breaks, liquidity}'

# 2. Check ledger double-entry invariants
curl -fsS https://euroclear-instant.jasato.com/api/audit/ledger?limit=25 | jq '.invariants'

# 3. Check active bank-simulator fault injection policy (demo/test environments)
curl -fsS https://euroclear-instant.jasato.com/api/faults | jq .
```

## 2. Classify the Break Type

| `break_type` | Meaning | Likely Cause | Action |
|---|---|---|---|
| `missing_in_bank` | Ledger marked `settled`, beneficiary bank has no settled record | Premature settlement or bank simulator restarted (in-memory state reset) | Inspect Temporal workflow history for the `uetr` in `https://euroclear-instant-temporal.jasato.com`; verify `pacs.002` receipt. |
| `missing_in_ledger` | Bank settled transfer, ledger shows `reverted` / `uncertain` / absent | Late bank ACK after 10s SLA expiry (`timeout_12s` / network partition) | **Critical irrevocable funds exposure.** Confirm payment status (`uncertain` vs `reverted`), inspect `holds` table, and escalate for compensating settlement journal. |
| `amount_mismatch` | Ledger and bank settled different minor amounts | Message corruption or currency/minor-unit parsing defect | Halt payouts (`payments-worker` scale to 0) and inspect raw `pacs.008` / `pacs.002` payloads. |

## 3. Deep-Dive Investigation

1. **Run CLI invariant check directly against PostgreSQL**:
   ```bash
   kubectl port-forward svc/euroclear-pg-rw -n data 15432:5432 &
   PF_PID=$!
   PG_PW="$(kubectl get secret euroclear-pg-app -n data -o jsonpath='{.data.password}' | base64 -d)"
   (cd services/payments && DATABASE_URL="postgres://ledger:${PG_PW}@127.0.0.1:15432/ledger?sslmode=require" \
     go run ./cmd/ledgerctl verify --json) | jq .
   kill "$PF_PID"
   ```
   - Exit code `0`: internal double-entry invariants are intact (issue is external bank state or timing).
   - Exit code `2`: **internal accounting drift detected** — immediately scale `payments-api` and `payments-worker` to `0` and escalate.
2. **Inspect Temporal workflow execution**:
   - Open `https://euroclear-instant-temporal.jasato.com` (Cloudflare Access email login), namespace `payments`.
   - Search by `WorkflowId = payment-<payment_id>` or `uetr`.
   - Check activity retries, `pacs.002` status queries, and whether the 10-second SLA timer fired while the bank call was in flight.
3. **Inspect Outbox & Fraud pipeline**:
   - Verify `debezium` `/q/health/ready` is `UP` and `fraud-detector` consumer group lag in `https://euroclear-instant-redpanda.jasato.com` is near zero.

## 4. Triage SEPA Instant Latency / VoP `NOAP` Spikes

- If `SepaInstantLatencyHigh` / `SepaInstantSlaBreach` fires:
  1. Check `/api/faults` for injected `delay` / `timeout_12s` / `partition` rules.
  2. Check PostgreSQL lock waits (`kubectl logs euroclear-pg-1 -n data | grep 'still waiting'`) and CPU/memory throttling (`kubectl top pods -n euroclear -n data`).
  3. Check Temporal matching/history backlog in Grafana (`https://euroclear-instant-grafana.jasato.com`).
- If `VopCircuitBreakerOpen` fires:
  1. Check `vop-service` logs: `kubectl logs deployment/euroclear-instant-vop-service -n euroclear --tail=200`.
  2. Remember EPC VoP degrades fail-open to `NOAP` (`requires_acknowledgement: true`) per PSP BIC circuit breaker; verify whether traffic targets fault-test BICs (`FAILDEFFXXX`, `SLOWFRPPXXX`) or an actual responding PSP outage.

## 5. Recovery & Post-Mortem

1. Reset any unintended fault policy (`DELETE /api/faults` or `POST /api/faults` with `{"mode":"accept"}`).
2. Trigger an on-demand reconciliation run (`POST /api/reconciliation/run`) and confirm `latest_run.status == "clean"` and `break_count == 0`.
3. Record root cause, affected `uetr`s, and preventive actions in an incident report.
