#!/usr/bin/env bash
# Runs the EuroClear Instant chaos & accounting invariants suite:
#   1. Validates all numeric inputs and guards against accidental non-local mutations.
#   2. Seeds funded debtor pool & ensures EU sanctions snapshot is loaded.
#   3. Optionally routes payments-api hot-path traffic through Toxiproxy (compose.chaos.yaml).
#   4. Drives N concurrent SEPA Instant transfers (default 10,000) with simultaneous
#      duplicate-idempotency retry storms, bank-simulator fault waves, and mid-flight
#      payments-worker SIGKILL restarts.
#   5. Drains in-flight Temporal workflows and verifies:
#      - ledgerctl verify --json (0 EUR drift, 0 unbalanced journals, 0 negative accounts, 0 hold mismatches)
#      - 0 duplicate payments, 0 duplicate holds, 0 stuck idempotency keys, 0 payment/hold mismatches
#      - 24/7 reconciliation latest_run.invariants_ok == true (and break_count == 0 when drained)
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

require_nonneg_int() {
  local name="$1" val="$2"
  if ! [[ "${val}" =~ ^[0-9]+$ ]]; then
    echo "ERROR: ${name} must be a non-negative integer (got '${val}')" >&2
    exit 2
  fi
}

require_pos_int() {
  local name="$1" val="$2"
  if ! [[ "${val}" =~ ^[1-9][0-9]*$ ]]; then
    echo "ERROR: ${name} must be a positive integer (got '${val}')" >&2
    exit 2
  fi
}

is_local_url() {
  [[ "$1" =~ ^https?://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?(/|$) ]]
}

is_local_dsn() {
  [[ "$1" =~ ^postgres(ql)?://([^/@]+@)?(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?/ ]]
}

COMPOSE_BASE=(docker compose -f "${ROOT}/deploy/compose/compose.yaml")
COMPOSE_CHAOS=(docker compose -f "${ROOT}/deploy/compose/compose.yaml" -f "${ROOT}/deploy/compose/compose.chaos.yaml")
API_BASE_URL="${API_BASE_URL:-http://127.0.0.1:${PAYMENTS_API_PORT:-28080}}"
BANK_SIM_URL="${BANK_SIM_URL:-http://127.0.0.1:${BANK_SIMULATOR_PORT:-28082}}"
RECON_URL="${RECON_URL:-http://127.0.0.1:${RECON_PORT:-28086}}"
TOXIPROXY_URL="${TOXIPROXY_URL:-http://127.0.0.1:${TOXIPROXY_PORT:-28474}}"

N="${N:-10000}"
CONCURRENCY="${CONCURRENCY:-64}"
DUPLICATE_RATIO="${DUPLICATE_RATIO:-0.25}"
WORKER_KILLS="${WORKER_KILLS:-2}"
KILL_INTERVAL_SECS="${KILL_INTERVAL_SECS:-4}"
DRAIN_TIMEOUT_SECS="${DRAIN_TIMEOUT_SECS:-240}"
REQUIRE_FULL_DRAIN="${REQUIRE_FULL_DRAIN:-1}"
USE_TOXIPROXY="${USE_TOXIPROXY:-1}"
K8S_NAMESPACE="${K8S_NAMESPACE:-}"
K8S_CONTEXT="${K8S_CONTEXT:-}"
K8S_RELEASE="${K8S_RELEASE:-}"

require_pos_int "N" "${N}"
require_pos_int "CONCURRENCY" "${CONCURRENCY}"
require_nonneg_int "WORKER_KILLS" "${WORKER_KILLS}"
require_pos_int "KILL_INTERVAL_SECS" "${KILL_INTERVAL_SECS}"
require_nonneg_int "DRAIN_TIMEOUT_SECS" "${DRAIN_TIMEOUT_SECS}"
require_nonneg_int "REQUIRE_FULL_DRAIN" "${REQUIRE_FULL_DRAIN}"
require_nonneg_int "USE_TOXIPROXY" "${USE_TOXIPROXY}"
if ! [[ "${DUPLICATE_RATIO}" =~ ^(0(\.[0-9]+)?|1(\.0+)?)$ ]]; then
  echo "ERROR: DUPLICATE_RATIO must be a number in [0, 1] (got '${DUPLICATE_RATIO}')" >&2
  exit 2
fi

NONLOCAL_REASONS=()
is_local_url "${API_BASE_URL}" || NONLOCAL_REASONS+=("API_BASE_URL=${API_BASE_URL}")
is_local_url "${BANK_SIM_URL}" || NONLOCAL_REASONS+=("BANK_SIM_URL=${BANK_SIM_URL}")
is_local_url "${RECON_URL}" || NONLOCAL_REASONS+=("RECON_URL=${RECON_URL}")
if [[ "${USE_TOXIPROXY}" == "1" ]] && ! is_local_url "${TOXIPROXY_URL}"; then
  NONLOCAL_REASONS+=("TOXIPROXY_URL=${TOXIPROXY_URL}")
fi
if [[ -n "${DATABASE_URL:-}" ]] && ! is_local_dsn "${DATABASE_URL}"; then
  NONLOCAL_REASONS+=("DATABASE_URL=<non-local>")
fi
if [[ -n "${K8S_NAMESPACE}" ]]; then
  NONLOCAL_REASONS+=("K8S_NAMESPACE=${K8S_NAMESPACE}")
fi

if [[ "${#NONLOCAL_REASONS[@]}" -gt 0 ]]; then
  if [[ "${ALLOW_REMOTE_TARGET:-0}" != "1" ]]; then
    echo "ERROR: refusing to run chaos suite against non-local target (${NONLOCAL_REASONS[*]}) without ALLOW_REMOTE_TARGET=1" >&2
    exit 2
  fi
  if [[ -z "${LOAD_ACCOUNTS_JSON:-}" ]]; then
    echo "ERROR: LOAD_ACCOUNTS_JSON must be explicitly provided for non-local targets" >&2
    exit 2
  fi
  if [[ -n "${K8S_NAMESPACE}" ]]; then
    if [[ -z "${K8S_CONTEXT}" ]]; then
      echo "ERROR: K8S_CONTEXT must be explicitly set when K8S_NAMESPACE is set" >&2
      exit 2
    fi
    if ! command -v kubectl >/dev/null 2>&1; then
      echo "ERROR: K8S_NAMESPACE is set but 'kubectl' is not installed" >&2
      exit 1
    fi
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
TOXIPROXY_ROUTED=false

stop_killer() {
  if [[ -n "${KILLER_PID}" ]] && kill -0 "${KILLER_PID}" 2>/dev/null; then
    kill -TERM "${KILLER_PID}" 2>/dev/null || true
    wait "${KILLER_PID}" 2>/dev/null || true
  fi
  KILLER_PID=""
}

# shellcheck disable=SC2317
cleanup() {
  stop_killer
  curl -fsS --max-time 5 -X PUT \
    -H 'Content-Type: application/json' \
    -d '{"mode":"accept"}' \
    "${BANK_SIM_URL%/}/admin/faults" >/dev/null 2>&1 || true
  if [[ "${IS_LOCAL}" == true ]]; then
    curl -fsS --max-time 3 -X DELETE \
      "${TOXIPROXY_URL%/}/proxies/redis/toxics/chaos_redis_latency" >/dev/null 2>&1 || true
    if [[ "${TOXIPROXY_ROUTED}" == true ]]; then
      "${COMPOSE_BASE[@]}" --profile infra --profile apps up -d --no-deps --wait --wait-timeout 60 payments-api >/dev/null 2>&1 || true
    fi
    "${COMPOSE_BASE[@]}" --profile infra --profile apps up -d --no-deps payments-worker >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ "${IS_LOCAL}" == true && -z "${LOAD_ACCOUNTS_JSON:-}" ]]; then
  echo "Seeding funded debtor pool for chaos suite..."
  LOAD_ACCOUNTS_JSON="$(DATABASE_URL="" "${ROOT}/scripts/seed-load-accounts.sh")"
  echo "Screening seeded accounts against EU sanctions list into Redis..."
  "${COMPOSE_BASE[@]}" --profile infra --profile apps --profile jobs \
    run --rm --no-deps -e SANCTIONS_FORCE_REFRESH=true sanctions-screener >/dev/null
fi

EFFECTIVE_TOXIPROXY_URL=""
if [[ "${IS_LOCAL}" == true && "${USE_TOXIPROXY}" == "1" ]]; then
  echo "Starting Toxiproxy and routing payments-api hot-path (Redis/VoP) through Toxiproxy..."
  "${COMPOSE_CHAOS[@]}" --profile chaos up -d toxiproxy >/dev/null
  for ((i = 1; i <= 20; i++)); do
    if curl -fsS --max-time 2 "${TOXIPROXY_URL%/}/version" >/dev/null 2>&1; then
      EFFECTIVE_TOXIPROXY_URL="${TOXIPROXY_URL}"
      break
    fi
    sleep 0.5
  done
  if [[ -z "${EFFECTIVE_TOXIPROXY_URL}" ]]; then
    echo "ERROR: Toxiproxy failed to become ready at ${TOXIPROXY_URL}" >&2
    exit 1
  fi
  "${COMPOSE_CHAOS[@]}" --profile infra --profile apps --profile chaos \
    up -d --no-deps --wait --wait-timeout 60 payments-api >/dev/null
  TOXIPROXY_ROUTED=true
fi

# Start mid-flight worker killer in the background (SIGKILL + immediate restart).
if [[ "${WORKER_KILLS}" -gt 0 ]]; then
  (
    trap 'kill $(jobs -p) 2>/dev/null || true; exit 0' TERM INT
    for ((i = 1; i <= WORKER_KILLS; i++)); do
      sleep "${KILL_INTERVAL_SECS}" &
      wait $! || exit 0
      if [[ -n "${K8S_NAMESPACE}" ]]; then
        selector="app.kubernetes.io/name=payments-worker"
        if [[ -n "${K8S_RELEASE}" ]]; then
          selector="${selector},app.kubernetes.io/instance=${K8S_RELEASE}"
        fi
        pod="$(kubectl --context="${K8S_CONTEXT}" -n "${K8S_NAMESPACE}" get pods -l "${selector}" -o name 2>&1 | head -n 1 || true)"
        if [[ -n "${pod}" && "${pod}" == pod/* ]]; then
          echo "[chaos-killer] Kill ${i}/${WORKER_KILLS}: deleting ${pod} in ${K8S_CONTEXT}/${K8S_NAMESPACE}"
          if ! kubectl --context="${K8S_CONTEXT}" -n "${K8S_NAMESPACE}" delete --grace-period=1 --wait=false "${pod}"; then
            echo "[chaos-killer] WARN: kubectl delete failed for ${pod}" >&2
          fi
        else
          echo "[chaos-killer] WARN: no matching payments-worker pod found (${pod})" >&2
        fi
      elif [[ "${IS_LOCAL}" == true ]]; then
        echo "[chaos-killer] Kill ${i}/${WORKER_KILLS}: SIGKILL payments-worker and restart"
        if ! "${COMPOSE_BASE[@]}" --profile infra --profile apps kill -s SIGKILL payments-worker >/dev/null; then
          echo "[chaos-killer] WARN: SIGKILL payments-worker failed" >&2
        fi
        sleep 1 &
        wait $! || exit 0
        if ! "${COMPOSE_BASE[@]}" --profile infra --profile apps up -d --no-deps --wait --wait-timeout 60 payments-worker >/dev/null; then
          echo "[chaos-killer] WARN: restart payments-worker failed" >&2
        fi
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
    --toxiproxy-proxy="redis" \
    --transfers="${N}" \
    --concurrency="${CONCURRENCY}" \
    --duplicate-ratio="${DUPLICATE_RATIO}" \
    --run-id="$(date +%s)$$" \
    --out-json="${REPORT_JSON}"
) || driver_rc=$?

if [[ "${driver_rc}" -ne 0 ]]; then
  stop_killer
elif [[ -n "${KILLER_PID}" ]]; then
  wait "${KILLER_PID}" || true
  KILLER_PID=""
fi

# Restore normal bank-simulator acceptance and ensure payments-worker is healthy before draining.
curl -fsS --max-time 5 -X PUT \
  -H 'Content-Type: application/json' \
  -d '{"mode":"accept"}' \
  "${BANK_SIM_URL%/}/admin/faults" >/dev/null 2>&1 || true
if [[ "${IS_LOCAL}" == true ]]; then
  "${COMPOSE_BASE[@]}" --profile infra --profile apps up -d --no-deps --wait --wait-timeout 60 payments-worker >/dev/null
fi

verify_rc=0
inflight="unknown"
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
      psql "${DATABASE_URL}" -X -v ON_ERROR_STOP=1 -tAc "$1"
    else
      "${COMPOSE_BASE[@]}" exec -T -e "PGPASSWORD=${LEDGER_DB_PASSWORD:-ledger-local}" postgres \
        psql -X -v ON_ERROR_STOP=1 -U ledger -d ledger -tAc "$1"
    fi
  }

  echo "Waiting up to ${DRAIN_TIMEOUT_SECS}s for in-flight payments to reach terminal status..."
  drain_deadline=$(( $(date +%s) + DRAIN_TIMEOUT_SECS ))
  inflight="$(query_db "SELECT COUNT(*) FROM payments WHERE status IN ('reserved','uncertain');" || echo "err")"
  while [[ "${inflight}" != "0" && "$(date +%s)" -lt "${drain_deadline}" ]]; do
    sleep 2
    inflight="$(query_db "SELECT COUNT(*) FROM payments WHERE status IN ('reserved','uncertain');" || echo "err")"
  done
  echo "In-flight payments remaining after drain window: ${inflight}"
  query_db "SELECT status, COUNT(*) FROM payments GROUP BY status ORDER BY status;" || verify_rc=1

  if [[ "${REQUIRE_FULL_DRAIN}" == "1" && "${inflight}" != "0" ]]; then
    echo "ERROR: ${inflight} payments did not drain to terminal status within ${DRAIN_TIMEOUT_SECS}s" >&2
    verify_rc=1
  fi

  echo "Verifying double-entry ledger invariants (ledgerctl verify --json)..."
  (cd "${ROOT}/services/payments" && DATABASE_URL="${VERIFY_DSN}" go run ./cmd/ledgerctl verify --json) || verify_rc=$?

  check_zero_sql() {
    local label="$1" sql="$2" val=""
    if ! val="$(query_db "${sql}")"; then
      echo "ERROR: ${label} query failed" >&2
      verify_rc=1
      return
    fi
    if [[ "${val}" != "0" ]]; then
      echo "ERROR: ${label} failed (got ${val}, expected 0)" >&2
      verify_rc=1
    else
      echo "${label}: OK (0)"
    fi
  }

  check_zero_sql "Duplicate payment check" "
    SELECT (COUNT(*) - COUNT(DISTINCT uetr))
         + (COUNT(*) - COUNT(DISTINCT (debtor_account_id, end_to_end_id)))
      FROM payments;
  "
  check_zero_sql "Duplicate hold check" "
    SELECT COUNT(*) FROM (SELECT payment_id FROM holds GROUP BY payment_id HAVING COUNT(*) > 1) t;
  "
  check_zero_sql "Stuck idempotency keys check" "
    SELECT COUNT(*) FROM idempotency_keys WHERE status_code IS NULL;
  "
  check_zero_sql "Payment-to-hold status consistency check" "
    SELECT COUNT(*)
      FROM payments p
      JOIN holds h ON h.payment_id = p.id
     WHERE (p.status = 'settled'  AND h.status <> 'settled')
        OR (p.status = 'reverted' AND h.status <> 'released')
        OR (p.status IN ('reserved', 'uncertain') AND h.status <> 'active');
  "

  total_payments="$(query_db "SELECT COUNT(*) FROM payments;" || echo "0")"
  if [[ ! "${total_payments}" =~ ^[0-9]+$ || "${total_payments}" -lt "${N}" ]]; then
    echo "ERROR: expected at least ${N} payments in ledger, got ${total_payments}" >&2
    verify_rc=1
  else
    echo "Total payments in ledger: ${total_payments} (>= ${N})"
  fi
fi

if [[ "${IS_LOCAL}" == true ]]; then
  echo "Triggering 24/7 reconciliation invariant check..."
  recon_resp="$(curl -fsS --max-time 60 -X POST "${RECON_URL%/}/v1/reconciliation/run" || true)"
  if [[ -z "${recon_resp}" ]]; then
    echo "ERROR: reconciliation endpoint returned empty response" >&2
    verify_rc=1
  elif command -v jq >/dev/null 2>&1; then
    jq -c '.latest_run | {status, break_count, invariants_ok}' <<< "${recon_resp}" || true
    if ! jq -e '.latest_run.invariants_ok == true and .latest_run.status != "failed"' <<< "${recon_resp}" >/dev/null; then
      echo "ERROR: reconciliation latest_run invariants failed" >&2
      verify_rc=1
    elif [[ "${inflight}" == "0" ]] && ! jq -e '.latest_run.break_count == 0 and .latest_run.status == "clean"' <<< "${recon_resp}" >/dev/null; then
      echo "ERROR: drained reconciliation reported breaks" >&2
      verify_rc=1
    else
      echo "Reconciliation check: OK"
    fi
  else
    echo "ERROR: 'jq' is required to validate reconciliation JSON safely" >&2
    verify_rc=1
  fi
fi

echo "Chaos report JSON written to ${REPORT_JSON}"

if [[ "${verify_rc}" -ne 0 ]]; then
  exit "${verify_rc}"
fi
exit "${driver_rc}"
