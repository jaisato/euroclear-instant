#!/usr/bin/env bash
# Runs the EuroClear Instant chaos & accounting invariants suite:
#   1. Seeds funded debtor pool & ensures EU sanctions snapshot is loaded.
#   2. Drives N concurrent SEPA Instant transfers (default 10,000) with simultaneous
#      duplicate-idempotency retry storms, bank-simulator fault waves, optional
#      Toxiproxy latency injection, and mid-flight payments-worker SIGKILL restarts.
#   3. Drains in-flight Temporal workflows and verifies:
#      - ledgerctl verify --json (0 EUR drift, 0 unbalanced journals, 0 negative accounts, 0 hold mismatches)
#      - 0 duplicate payments (UETR and (debtor_account_id, end_to_end_id))
#      - 24/7 reconciliation invariants_ok == true
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ENV_FILE="${ROOT}/deploy/compose/.env"
if [[ -f "${ENV_FILE}" ]]; then
  while IFS='=' read -r key value || [[ -n "${key}" ]]; do
    [[ -z "${key}" || "${key}" == \#* ]] && continue
    [[ "${key}" =~ ^[A-Za-z_][A-Za-z0-9_]*$ ]] || continue
    value="${value%$'\r'}"
    if [[ -z "${!key+x}" ]]; then
      export "${key}=${value}"
    fi
  done < "${ENV_FILE}"
fi

is_local_url() {
  [[ "$1" =~ ^https?://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?(/|$) ]]
}

COMPOSE=(docker compose -f "${ROOT}/deploy/compose/compose.yaml")
API_BASE_URL="${API_BASE_URL:-http://127.0.0.1:${PAYMENTS_API_PORT:-28080}}"
BANK_SIM_URL="${BANK_SIM_URL:-http://127.0.0.1:${BANK_SIMULATOR_PORT:-28082}}"
RECON_URL="${RECON_URL:-http://127.0.0.1:${RECON_PORT:-28086}}"
TOXIPROXY_URL="${TOXIPROXY_URL:-http://127.0.0.1:${TOXIPROXY_PORT:-28474}}"

N="${N:-10000}"
CONCURRENCY="${CONCURRENCY:-64}"
DUPLICATE_RATIO="${DUPLICATE_RATIO:-0.25}"
WORKER_KILLS="${WORKER_KILLS:-2}"
KILL_INTERVAL_SECS="${KILL_INTERVAL_SECS:-4}"
DRAIN_TIMEOUT_SECS="${DRAIN_TIMEOUT_SECS:-180}"
USE_TOXIPROXY="${USE_TOXIPROXY:-1}"
K8S_NAMESPACE="${K8S_NAMESPACE:-}"

if ! is_local_url "${API_BASE_URL}" || ! is_local_url "${BANK_SIM_URL}"; then
  if [[ "${ALLOW_REMOTE_TARGET:-0}" != "1" ]]; then
    echo "ERROR: refusing to run chaos suite against non-local target (${API_BASE_URL}) without ALLOW_REMOTE_TARGET=1" >&2
    exit 2
  fi
  if [[ -z "${LOAD_ACCOUNTS_JSON:-}" ]]; then
    echo "ERROR: LOAD_ACCOUNTS_JSON must be explicitly provided for non-local targets" >&2
    exit 2
  fi
  IS_LOCAL=false
else
  IS_LOCAL=true
fi

RESULTS_DIR="${RESULTS_DIR:-${ROOT}/tests/chaos/results}"
mkdir -p "${RESULTS_DIR}"
RESULTS_DIR="$(cd "${RESULTS_DIR}" && pwd)"
REPORT_JSON="${RESULTS_DIR}/chaos-report.json"

KILLER_PID=""
# shellcheck disable=SC2317
cleanup() {
  if [[ -n "${KILLER_PID}" ]] && kill -0 "${KILLER_PID}" 2>/dev/null; then
    kill "${KILLER_PID}" 2>/dev/null || true
    wait "${KILLER_PID}" 2>/dev/null || true
  fi
  curl -fsS --max-time 5 -X PUT \
    -H 'Content-Type: application/json' \
    -d '{"mode":"accept"}' \
    "${BANK_SIM_URL%/}/admin/faults" >/dev/null 2>&1 || true
  if [[ "${IS_LOCAL}" == true ]]; then
    curl -fsS --max-time 3 -X DELETE \
      "${TOXIPROXY_URL%/}/proxies/vop-service/toxics/chaos_vop_latency" >/dev/null 2>&1 || true
    "${COMPOSE[@]}" --profile infra --profile apps up -d --no-deps payments-worker >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT INT TERM

if [[ "${IS_LOCAL}" == true && -z "${LOAD_ACCOUNTS_JSON:-}" ]]; then
  echo "Ensuring EU sanctions snapshot is loaded in Redis..."
  "${COMPOSE[@]}" --profile infra --profile apps --profile jobs \
    run --rm --no-deps -e SANCTIONS_FORCE_REFRESH=true sanctions-screener >/dev/null
  echo "Seeding funded debtor pool for chaos suite..."
  LOAD_ACCOUNTS_JSON="$("${ROOT}/scripts/seed-load-accounts.sh")"
fi

EFFECTIVE_TOXIPROXY_URL=""
if [[ "${IS_LOCAL}" == true && "${USE_TOXIPROXY}" == "1" ]]; then
  echo "Starting Toxiproxy chaos profile..."
  "${COMPOSE[@]}" --profile chaos up -d toxiproxy >/dev/null
  for _ in $(seq 1 20); do
    if curl -fsS --max-time 2 "${TOXIPROXY_URL%/}/version" >/dev/null 2>&1; then
      EFFECTIVE_TOXIPROXY_URL="${TOXIPROXY_URL}"
      break
    fi
    sleep 0.5
  done
fi

# Start mid-flight worker killer in the background (SIGKILL + immediate restart).
if [[ "${WORKER_KILLS}" -gt 0 ]]; then
  (
    for i in $(seq 1 "${WORKER_KILLS}"); do
      sleep "${KILL_INTERVAL_SECS}"
      if [[ -n "${K8S_NAMESPACE}" ]]; then
        echo "[chaos-killer] Kill ${i}/${WORKER_KILLS}: deleting payments-worker pod in namespace ${K8S_NAMESPACE}"
        kubectl delete pod -n "${K8S_NAMESPACE}" -l app.kubernetes.io/name=payments-worker --grace-period=0 --force >/dev/null 2>&1 || true
      elif [[ "${IS_LOCAL}" == true ]]; then
        echo "[chaos-killer] Kill ${i}/${WORKER_KILLS}: SIGKILL payments-worker and restart"
        "${COMPOSE[@]}" --profile infra --profile apps kill -s SIGKILL payments-worker >/dev/null 2>&1 || true
        sleep 1
        "${COMPOSE[@]}" --profile infra --profile apps up -d --no-deps --wait --wait-timeout 60 payments-worker >/dev/null 2>&1 || true
      fi
    done
  ) &
  KILLER_PID=$!
fi

echo "Running chaos driver: N=${N} transfers, concurrency=${CONCURRENCY}, duplicate_ratio=${DUPLICATE_RATIO}, worker_kills=${WORKER_KILLS}..."
driver_rc=0
(
  cd "${ROOT}/tests/chaos"
  LOAD_ACCOUNTS_JSON="${LOAD_ACCOUNTS_JSON}" go run . \
    --api-url="${API_BASE_URL}" \
    --bank-sim-url="${BANK_SIM_URL}" \
    --toxiproxy-url="${EFFECTIVE_TOXIPROXY_URL}" \
    --transfers="${N}" \
    --concurrency="${CONCURRENCY}" \
    --duplicate-ratio="${DUPLICATE_RATIO}" \
    --run-id="$(date +%s)$$" \
    --out-json="${REPORT_JSON}"
) || driver_rc=$?

if [[ -n "${KILLER_PID}" ]]; then
  wait "${KILLER_PID}" || true
  KILLER_PID=""
fi

# Restore normal bank-simulator acceptance and ensure payments-worker is healthy before draining.
curl -fsS --max-time 5 -X PUT \
  -H 'Content-Type: application/json' \
  -d '{"mode":"accept"}' \
  "${BANK_SIM_URL%/}/admin/faults" >/dev/null 2>&1 || true
if [[ "${IS_LOCAL}" == true ]]; then
  "${COMPOSE[@]}" --profile infra --profile apps up -d --no-deps --wait --wait-timeout 60 payments-worker >/dev/null
fi

verify_rc=0
if [[ "${IS_LOCAL}" == true || -n "${DATABASE_URL:-}" ]]; then
  if [[ -n "${DATABASE_URL:-}" ]]; then
    VERIFY_DSN="${DATABASE_URL}"
  else
    VERIFY_DSN="postgres://ledger:${LEDGER_DB_PASSWORD:-ledger-local}@127.0.0.1:${POSTGRES_PORT:-25432}/ledger?sslmode=disable"
  fi

  query_db() {
    if [[ -n "${DATABASE_URL:-}" ]]; then
      if ! command -v psql >/dev/null 2>&1; then
        echo "ERROR: DATABASE_URL is set but 'psql' is not installed" >&2
        return 1
      fi
      psql "${DATABASE_URL}" -tAc "$1"
    else
      "${COMPOSE[@]}" exec -T postgres psql -U "${POSTGRES_USER:-postgres}" -d ledger -tAc "$1"
    fi
  }

  echo "Waiting up to ${DRAIN_TIMEOUT_SECS}s for in-flight payments to reach terminal status..."
  drain_deadline=$(( $(date +%s) + DRAIN_TIMEOUT_SECS ))
  inflight="1"
  while [[ "$(date +%s)" -lt "${drain_deadline}" ]]; do
    inflight="$(query_db "SELECT COUNT(*) FROM payments WHERE status IN ('reserved','uncertain');")"
    if [[ "${inflight}" == "0" ]]; then
      break
    fi
    sleep 2
  done
  echo "In-flight payments remaining after drain window: ${inflight}"
  query_db "SELECT status, COUNT(*) FROM payments GROUP BY status ORDER BY status;"

  echo "Verifying double-entry ledger invariants (ledgerctl verify --json)..."
  (cd "${ROOT}/services/payments" && DATABASE_URL="${VERIFY_DSN}" go run ./cmd/ledgerctl verify --json) || verify_rc=$?

  DUPLICATES="$(query_db "
    SELECT (COUNT(*) - COUNT(DISTINCT uetr))
         + (COUNT(*) - COUNT(DISTINCT (debtor_account_id, end_to_end_id)))
      FROM payments;
  ")"
  if [[ "${DUPLICATES}" != "0" ]]; then
    echo "ERROR: detected ${DUPLICATES} duplicate payment rows!" >&2
    verify_rc=1
  else
    echo "Duplicate payment check: OK (0 duplicates)"
  fi

  DUP_HOLDS="$(query_db "
    SELECT COUNT(*) FROM (SELECT payment_id FROM holds GROUP BY payment_id HAVING COUNT(*) > 1) t;
  ")"
  if [[ "${DUP_HOLDS}" != "0" ]]; then
    echo "ERROR: detected ${DUP_HOLDS} duplicate hold rows!" >&2
    verify_rc=1
  else
    echo "Duplicate hold check: OK (0 duplicate holds)"
  fi
fi

if [[ "${IS_LOCAL}" == true ]]; then
  echo "Triggering 24/7 reconciliation invariant check..."
  recon_resp="$(curl -fsS --max-time 15 -X POST "${RECON_URL%/}/v1/reconciliation/run" || true)"
  if [[ "${recon_resp}" == *'"invariants_ok":true'* ]]; then
    echo "Reconciliation invariants_ok: true"
  else
    echo "ERROR: reconciliation invariant check failed (${recon_resp:0:200})" >&2
    verify_rc=1
  fi
fi

echo "Chaos report JSON written to ${REPORT_JSON}"

if [[ "${verify_rc}" -ne 0 ]]; then
  exit "${verify_rc}"
fi
exit "${driver_rc}"
