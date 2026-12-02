#!/usr/bin/env bash
# Runs a k6 load scenario against EuroClear Instant using the pinned grafana/k6
# container image, seeds funded accounts when targeting local Compose, optionally
# exports metrics over OTLP to Grafana LGTM, and verifies double-entry ledger invariants.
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

K6_IMAGE="grafana/k6:1.0.0@sha256:f21270290d702cbf0a7d6ba5d7ed100b63bcb233b558b885ed787547b3488279"
SCENARIO="${1:-sustained}"
shift || true

case "${SCENARIO}" in
  sustained)
    SCRIPT="/scripts/sustained.js"
    ;;
  bank-timeout)
    SCRIPT="/scripts/bank-timeout.js"
    ;;
  *)
    echo "usage: $0 <sustained|bank-timeout> [extra k6 args...]" >&2
    exit 2
    ;;
esac

is_local_url() {
  [[ "$1" =~ ^https?://(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?(/|$) ]]
}

is_local_hostport() {
  [[ "$1" =~ ^(127\.0\.0\.1|localhost|\[::1\])(:[0-9]+)?$ ]]
}

API_BASE_URL="${API_BASE_URL:-http://127.0.0.1:${PAYMENTS_API_PORT:-28080}}"
BANK_SIM_URL="${BANK_SIM_URL:-http://127.0.0.1:${BANK_SIMULATOR_PORT:-28082}}"

IS_LOCAL=true
if ! is_local_url "${API_BASE_URL}"; then
  IS_LOCAL=false
fi
if [[ "${SCENARIO}" == "bank-timeout" ]] && ! is_local_url "${BANK_SIM_URL}"; then
  IS_LOCAL=false
fi

if [[ "${IS_LOCAL}" == false ]]; then
  if [[ "${ALLOW_REMOTE_TARGET:-0}" != "1" ]]; then
    echo "ERROR: refusing to run k6 against non-local target (${API_BASE_URL}) without ALLOW_REMOTE_TARGET=1" >&2
    exit 2
  fi
  if [[ -z "${LOAD_ACCOUNTS_JSON:-}" ]]; then
    echo "ERROR: LOAD_ACCOUNTS_JSON must be explicitly provided for non-local targets (automatic Compose seeding is disabled)" >&2
    exit 2
  fi
  VERIFY_LEDGER="${VERIFY_LEDGER:-0}"
else
  VERIFY_LEDGER="${VERIFY_LEDGER:-1}"
fi

RESULTS_DIR="${RESULTS_DIR:-${ROOT}/tests/load/results}"
mkdir -p "${RESULTS_DIR}"
RESULTS_DIR="$(cd "${RESULTS_DIR}" && pwd)"
SUMMARY_FILE="k6-${SCENARIO}-summary.json"

# shellcheck disable=SC2317
cleanup() {
  if [[ "${SCENARIO}" == "bank-timeout" ]]; then
    curl -fsS --max-time 5 -X PUT \
      -H 'Content-Type: application/json' \
      -d '{"mode":"accept"}' \
      "${BANK_SIM_URL%/}/admin/faults" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT INT TERM

if [[ "${IS_LOCAL}" == true && -z "${LOAD_ACCOUNTS_JSON:-}" ]]; then
  echo "Seeding funded debtor pool for k6 (${SCENARIO})..."
  LOAD_ACCOUNTS_JSON="$(DATABASE_URL="" "${ROOT}/scripts/seed-load-accounts.sh")"
  echo "Screening seeded accounts against EU sanctions list into Redis..."
  docker compose -f "${ROOT}/deploy/compose/compose.yaml" \
    --profile infra --profile apps --profile jobs \
    run --rm --no-deps -e SANCTIONS_FORCE_REFRESH=true sanctions-screener >/dev/null
fi

K6_ARGS=()
DOCKER_ENV=(
  -e "API_BASE_URL=${API_BASE_URL}"
  -e "BANK_SIM_URL=${BANK_SIM_URL}"
  -e "LOAD_ACCOUNTS_JSON=${LOAD_ACCOUNTS_JSON}"
  -e "SUMMARY_JSON_PATH=/results/${SUMMARY_FILE}"
  -e "SMOKE=${SMOKE:-0}"
  -e "TPS=${TPS:-}"
  -e "DURATION=${DURATION:-}"
  -e "PRE_ALLOCATED_VUS=${PRE_ALLOCATED_VUS:-}"
  -e "MAX_VUS=${MAX_VUS:-}"
  -e "P999_TARGET_MS=${P999_TARGET_MS:-250}"
  -e "CHECK_VOP=${CHECK_VOP:-true}"
  -e "POLL_SAMPLE_RATE=${POLL_SAMPLE_RATE:-}"
  -e "TIMEOUT_ITERATIONS=${TIMEOUT_ITERATIONS:-10}"
  -e "TIMEOUT_VUS=${TIMEOUT_VUS:-5}"
  -e "RUN_ID=${RUN_ID:-$(date +%s)$$}"
)

if [[ "${OTEL_EXPORT:-0}" == "1" || -n "${K6_OTEL_GRPC_EXPORTER_ENDPOINT:-}" ]]; then
  OTEL_ENDPOINT="${K6_OTEL_GRPC_EXPORTER_ENDPOINT:-127.0.0.1:${OTLP_GRPC_PORT:-24317}}"
  if [[ -z "${K6_OTEL_GRPC_EXPORTER_INSECURE:-}" ]]; then
    if is_local_hostport "${OTEL_ENDPOINT}"; then
      OTEL_INSECURE="true"
    else
      OTEL_INSECURE="false"
    fi
  else
    OTEL_INSECURE="${K6_OTEL_GRPC_EXPORTER_INSECURE}"
  fi
  K6_ARGS+=(--out experimental-opentelemetry)
  DOCKER_ENV+=(
    -e "K6_OTEL_GRPC_EXPORTER_ENDPOINT=${OTEL_ENDPOINT}"
    -e "K6_OTEL_GRPC_EXPORTER_INSECURE=${OTEL_INSECURE}"
    -e "K6_OTEL_METRIC_PREFIX=${K6_OTEL_METRIC_PREFIX:-k6_}"
  )
fi

echo "Running k6 scenario '${SCENARIO}' against ${API_BASE_URL}..."
k6_rc=0
docker run --rm --network host \
  -u "$(id -u):$(id -g)" \
  -v "${ROOT}/tests/load:/scripts:ro" \
  -v "${RESULTS_DIR}:/results" \
  "${DOCKER_ENV[@]}" \
  "${K6_IMAGE}" run "${K6_ARGS[@]}" "$@" "${SCRIPT}" || k6_rc=$?

verify_rc=0
if [[ "${VERIFY_LEDGER}" == "1" ]]; then
  echo "Verifying double-entry ledger invariants and zero duplicate payments..."
  if [[ -n "${DATABASE_URL:-}" ]]; then
    VERIFY_DSN="${DATABASE_URL}"
  elif [[ "${IS_LOCAL}" == true ]]; then
    VERIFY_DSN="postgres://ledger:${LEDGER_DB_PASSWORD:-ledger-local}@127.0.0.1:${POSTGRES_PORT:-25432}/ledger?sslmode=disable"
  else
    echo "ERROR: VERIFY_LEDGER=1 on a remote target requires DATABASE_URL to be set" >&2
    exit 2
  fi

  (cd "${ROOT}/services/payments" && DATABASE_URL="${VERIFY_DSN}" go run ./cmd/ledgerctl verify --json) || verify_rc=$?

  DUP_SQL="SELECT (COUNT(*) - COUNT(DISTINCT uetr)) + (COUNT(*) - COUNT(DISTINCT (debtor_account_id, end_to_end_id))) FROM payments;"
  if [[ -n "${DATABASE_URL:-}" ]]; then
    if ! command -v psql >/dev/null 2>&1; then
      echo "ERROR: DATABASE_URL is set but 'psql' is not installed for duplicate payment verification" >&2
      verify_rc=1
      DUPLICATES="error"
    else
      DUPLICATES="$(psql "${DATABASE_URL}" -tAc "${DUP_SQL}")"
    fi
  else
    DUPLICATES="$(docker compose -f "${ROOT}/deploy/compose/compose.yaml" exec -T postgres \
      psql -U "${POSTGRES_USER:-postgres}" -d ledger -tAc "${DUP_SQL}")"
  fi

  if [[ "${DUPLICATES}" != "0" ]]; then
    echo "ERROR: detected ${DUPLICATES} duplicate payment rows!" >&2
    verify_rc=1
  else
    echo "Duplicate payment check: OK (0 duplicates)"
  fi
fi

echo "Summary JSON written to ${RESULTS_DIR}/${SUMMARY_FILE}"

if [[ "${verify_rc}" -ne 0 ]]; then
  exit "${verify_rc}"
fi
exit "${k6_rc}"
