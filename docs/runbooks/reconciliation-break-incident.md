# Runbook: Reconciliation Break & SEPA Instant SLA Incident

> **Alerts**: `ReconciliationBreakDetected`, `SepaInstantLatencyHigh`, `SepaInstantSlaBreach`, `VopCircuitBreakerOpen`

## Golden Rule

The EuroClear Instant ledger (`journals`, `postings`) is **strictly append-only and immutable**. **NEVER run `UPDATE` or `DELETE` on `journals` or `postings`.** Any real accounting correction must be booked as a new balanced compensating journal entry.

## 1. Assess Blast Radius Immediately

```bash
# 1. Check latest reconciliation breaks & liquidity position
curl -fsS 'https://euroclear-instant.jasato.com/api/reconciliation/report' | jq '{latest_run, breaks, liquidity}'

# 2. Check ledger double-entry invariants
curl -fsS 'https://euroclear-instant.jasato.com/api/audit/ledger?limit=25' | jq '.invariants'

# 3. Check active bank-simulator fault injection policy (demo/test environments)
curl -fsS 'https://euroclear-instant.jasato.com/api/faults' | jq .
```

## 2. Classify the Break Type

| `break_type` | Meaning | Likely Cause | Action |
|---|---|---|---|
| `missing_in_bank` | Ledger marked `settled`, beneficiary bank has no settled record | Premature settlement or `bank-simulator` restarted/reset (in-memory state cleared) | Inspect Temporal workflow history; verify `pacs.002` receipt. |
| `missing_in_ledger` | Bank settled transfer, ledger shows no matching payment | Missed ledger write or external bank booking without origin record | **Critical irrevocable funds exposure.** Inspect `payments` & `holds`, escalate for compensating journal. |
| `status_mismatch` | Bank settled transfer, ledger shows `reverted` / `uncertain` / non-settled | Late bank ACK after 10s SLA expiry (`timeout_12s` / network partition) | **Critical irrevocable funds exposure.** Check Temporal timeout trace and book compensating settlement if confirmed. |
| `amount_mismatch` | Ledger and bank settled different minor amounts | Message corruption or currency/minor-unit parsing defect | Scale `payments-worker` to `0` and inspect raw `pacs.008` / `pacs.002` payloads. |
| `duplicate_in_bank` | Bank reports multiple settlements for the same `uetr` | Missing idempotency deduplication on beneficiary side | Inspect `duplicate_ack` fault policy and confirm single ledger posting. |
| `malformed_entry` | Bank settlement statement row could not be parsed | Schema drift or corrupted statement payload | Inspect `reconciliation` pod logs and raw `/v1/statements` response. |

## 3. Deep-Dive Investigation

1. **Run CLI invariant check directly against PostgreSQL**:
   ```bash
   set -euo pipefail
   kubectl port-forward svc/euroclear-pg-rw -n data 15432:5432 >/dev/null 2>&1 &
   PF_PID=$!
   trap 'kill "$PF_PID" 2>/dev/null || true' EXIT
   for _ in $(seq 1 30); do
     bash -c '</dev/tcp/127.0.0.1/15432' 2>/dev/null && break
     sleep 1
   done
   PG_PW_ENC="$(kubectl get secret euroclear-pg-app -n data -o jsonpath='{.data.password}' | base64 -d | jq -sRr @uri)"
   VERIFY_RC=0
   REPORT="$(cd services/payments && DATABASE_URL="postgres://ledger:${PG_PW_ENC}@127.0.0.1:15432/ledger?sslmode=require" \
     go run ./cmd/ledgerctl verify --json)" || VERIFY_RC=$?
   printf '%s\n' "$REPORT" | jq .
   echo "ledgerctl exit code: ${VERIFY_RC}"
   ```
   - Exit code `0`: internal double-entry invariants are intact (issue is external bank state or timing).
   - Exit code `2`: **internal accounting drift detected** — immediately scale `payments-api` and `payments-worker` to `0` and escalate.
2. **Inspect Temporal workflow execution**:
   - Open `https://euroclear-instant-temporal.jasato.com` (Cloudflare Access email login), namespace `payments`.
   - Filter by `WorkflowType = "SCTInstPayment"` or look up the deterministic WorkflowID `sctinst:<sha256(UPPER(debtor_bic)|debtor_account_id|end_to_end_id)>`.
   - Check activity retries, `pacs.002` status queries, and whether the 10-second SLA timer fired while the bank call was in flight.
3. **Inspect Outbox & Fraud pipeline**:
   - Verify `debezium` `/q/health/ready` is `UP` and `fraud-detector` consumer group lag in `https://euroclear-instant-redpanda.jasato.com` is near zero.

## 4. Triage SEPA Instant Latency / VoP `NOAP` Spikes

- If `SepaInstantLatencyHigh` / `SepaInstantSlaBreach` fires:
  1. Check `/api/faults` for injected `delay` / `timeout_12s` / `partition` rules.
  2. Check PostgreSQL lock waits and CPU/memory throttling:
     ```bash
     kubectl logs -n data -l cnpg.io/cluster=euroclear-pg,cnpg.io/instanceRole=primary -c postgres --tail=200 | grep 'still waiting'
     kubectl top pods -n euroclear
     kubectl top pods -n data
     ```
  3. Check Temporal matching/history backlog in Grafana (`https://euroclear-instant-grafana.jasato.com`).
- If `VopCircuitBreakerOpen` fires:
  1. Check `vop-service` logs: `kubectl logs deployment/euroclear-instant-vop-service -n euroclear --tail=200`.
  2. Remember EPC VoP degrades fail-open to `NOAP` (`requires_acknowledgement: true`, `degraded: true`) per PSP BIC circuit breaker; verify whether traffic targets fault-test BICs (`FAILDEFFXXX`, `SLOWFRPPXXX`) or an actual responding PSP outage.

## 5. Recovery & Post-Mortem

1. Reset any unintended fault policy via `PUT /api/faults` (do **not** call `POST /api/faults/reset` unless intentionally resetting the demo simulator, because `/api/faults/reset` wipes in-memory bank settlements and creates `missing_in_bank` breaks):
   ```bash
   curl -fsS -X PUT 'https://euroclear-instant.jasato.com/api/faults' \
     -H 'Content-Type: application/json' \
     -d '{"mode":"accept"}' | jq .
   ```
2. Trigger an on-demand reconciliation run (`curl -fsS -X POST 'https://euroclear-instant.jasato.com/api/reconciliation/run' | jq .`) and confirm `latest_run.status == "clean"` and `latest_run.break_count == 0`.
3. Record root cause, affected `uetr`s, and preventive actions in an incident report.
