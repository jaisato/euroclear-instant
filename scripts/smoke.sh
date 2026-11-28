#!/usr/bin/env bash
# Smoke-tests the local Compose environment. Usage: scripts/smoke.sh [--with-obs]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ENV_FILE="${ROOT}/deploy/compose/.env"
if [[ -f "${ENV_FILE}" ]]; then
  # Load unset variables from deploy/compose/.env without executing shell code.
  while IFS='=' read -r key value; do
    [[ -z "${key}" || "${key}" == \#* ]] && continue
    [[ "${key}" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
    value="${value%$'\r'}"
    if [[ -z "${!key+x}" ]]; then
      export "${key}=${value}"
    fi
  done < "${ENV_FILE}"
fi

COMPOSE=(docker compose -f "${ROOT}/deploy/compose/compose.yaml")
WITH_OBS=false
[[ "${1:-}" == "--with-obs" ]] && WITH_OBS=true

failures=0
pass() { printf '  \033[32m✔\033[0m %s\n' "$1"; }
fail() { printf '  \033[31m✘\033[0m %s\n' "$1"; failures=$((failures + 1)); }

http_ok() { # name url [expected-substring]
  local body
  if body="$(curl -fsS --max-time 5 "$2")"; then
    if [[ -z "${3:-}" || "${body}" == *"$3"* ]]; then pass "$1"; return; fi
    fail "$1 (unexpected body: ${body:0:120})"
  else
    fail "$1 ($2 unreachable)"
  fi
}

echo "Applications"
http_ok "payments-api /livez"   "http://localhost:${PAYMENTS_API_PORT:-28080}/livez" '"status":"ok"'
http_ok "payments-api /readyz"  "http://localhost:${PAYMENTS_API_PORT:-28080}/readyz" '"postgres":"ok","redis":"ok"'
http_ok "payments-api /v1/info" "http://localhost:${PAYMENTS_API_PORT:-28080}/v1/info" '"service":"payments-api"'
http_ok "vop-service /livez"    "http://localhost:${VOP_PORT:-28081}/livez" '"status":"ok"'
http_ok "vop-service /v1/info"  "http://localhost:${VOP_PORT:-28081}/v1/info" '"MTCH"'
http_ok "bank-simulator /livez" "http://localhost:${BANK_SIMULATOR_PORT:-28082}/livez" '"status":"ok"'
http_ok "bank-simulator /admin/faults" "http://localhost:${BANK_SIMULATOR_PORT:-28082}/admin/faults" '"mode":'
http_ok "payments-worker /readyz" "http://localhost:${PAYMENTS_WORKER_PORT:-28083}/readyz" '"postgres":"ok","temporal":"ok"'
http_ok "debezium /q/health/live" "http://localhost:${DEBEZIUM_PORT:-28084}/q/health/live" '"debezium"'
http_ok "fraud-detector /readyz" "http://localhost:${FRAUD_DETECTOR_PORT:-28085}/readyz" '"kafka":"ok","postgres":"ok","redis":"ok"'
http_ok "reconciliation /readyz" "http://localhost:${RECON_PORT:-28086}/readyz" '"postgres":"ok"'
if recon_body="$(curl -fsS --max-time 5 -X POST "http://localhost:${RECON_PORT:-28086}/v1/reconciliation/run")" \
  && [[ "${recon_body}" == *'"breaks":[]'* && "${recon_body}" == *'"invariants_ok":true'* ]]; then
  pass "reconciliation POST /v1/reconciliation/run -> 0 breaks, invariants ok"
else
  fail "reconciliation run failed (${recon_body:0:200})"
fi
http_ok "reconciliation GET /v1/reconciliation/report" "http://localhost:${RECON_PORT:-28086}/v1/reconciliation/report" '"invariants_ok":true'
if vop_body="$(curl -fsS --max-time 5 -X POST -H 'Content-Type: application/json' \
  -d '{"iban":"ES7921000813610123456789","party_name":"Maria Garcia Lopez"}' \
  "http://localhost:${PAYMENTS_API_PORT:-28080}/v1/vop")" && [[ "${vop_body}" == *'"outcome":"MTCH"'* ]]; then
  pass "payments-api POST /v1/vop -> vop-service MTCH"
else
  fail "payments-api POST /v1/vop failed (${vop_body:-unreachable})"
fi
http_ok "console /api/livez"    "http://localhost:${CONSOLE_PORT:-23000}/api/livez" '"service":"console"'
headers="$(curl -fsSI --max-time 5 "http://localhost:${CONSOLE_PORT:-23000}/" || true)"
if grep -qi '^content-security-policy:' <<< "${headers}"; then
  pass "console sends security headers"
else
  fail "console security headers missing"
fi

echo "Infrastructure"
dbs="$("${COMPOSE[@]}" exec -T postgres psql -U postgres -tAc \
  "select string_agg(datname, ',' order by datname) from pg_database where datname in ('ledger','temporal','temporal_visibility')" || true)"
if [[ "${dbs}" == "ledger,temporal,temporal_visibility" ]]; then
  pass "postgres databases (ledger, temporal, temporal_visibility)"
else
  fail "postgres databases missing (got '${dbs}')"
fi
if [[ "$("${COMPOSE[@]}" exec -T postgres psql -U postgres -tAc 'show wal_level')" == "logical" ]]; then
  pass "postgres wal_level=logical"
else
  fail "postgres wal_level is not logical"
fi
dbz_slot="$("${COMPOSE[@]}" exec -T postgres psql -U postgres -d ledger -tAc \
  "select count(*) from pg_replication_slots where slot_name = 'dbz_outbox_slot' and active" || true)"
if [[ "${dbz_slot}" == "1" ]]; then
  pass "debezium logical replication slot (dbz_outbox_slot)"
else
  fail "debezium replication slot missing (got '${dbz_slot}')"
fi
if "${COMPOSE[@]}" --profile infra --profile apps --profile jobs run --rm --no-deps sanctions-screener >/dev/null; then
  sanc_runs="$("${COMPOSE[@]}" exec -T postgres psql -U postgres -d ledger -tAc \
    "select count(*) from sanctions_runs where status in ('completed','skipped')" || true)"
  if [[ "${sanc_runs}" =~ ^[1-9][0-9]*$ ]]; then
    pass "sanctions-screener batch run & audit (${sanc_runs} run(s))"
  else
    fail "sanctions-screener audit missing (got '${sanc_runs}')"
  fi
else
  fail "sanctions-screener execution failed"
fi
if [[ "$("${COMPOSE[@]}" exec -T redis redis-cli ping)" == "PONG" ]]; then pass "redis PING"; else fail "redis PING"; fi
rp_health="$("${COMPOSE[@]}" exec -T redpanda rpk cluster health || true)"
if grep -qE 'Healthy:.+true' <<< "${rp_health}"; then
  pass "redpanda cluster healthy"
else
  fail "redpanda cluster unhealthy"
fi
if "${COMPOSE[@]}" run --rm -T --no-deps --entrypoint temporal temporal-namespace \
  operator namespace describe --namespace "${TEMPORAL_NAMESPACE:-payments}" --command-timeout 10s >/dev/null; then
  pass "temporal namespace '${TEMPORAL_NAMESPACE:-payments}'"
else
  fail "temporal namespace missing"
fi
http_ok "temporal-ui"      "http://localhost:${TEMPORAL_UI_PORT:-28233}/"
http_ok "redpanda-console" "http://localhost:${REDPANDA_CONSOLE_PORT:-28088}/"

if [[ "${WITH_OBS}" == true ]]; then
  echo "Observability"
  http_ok "grafana /api/health" "http://localhost:${GRAFANA_PORT:-23001}/api/health" '"database"'
fi

if (( failures > 0 )); then
  echo "Smoke test FAILED (${failures} check(s))"
  exit 1
fi
echo "Smoke test passed"
