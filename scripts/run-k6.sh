#!/usr/bin/env bash
# Runs a k6 load scenario against EuroClear Instant using the pinned grafana/k6
# container image, seeds funded accounts when targeting local Compose, optionally
# exports metrics over OTLP to Grafana LGTM, and verifies double-entry ledger invariants.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ENV_FILE="${ROOT}/deploy/compose/.env"
if [[ -f "${ENV_FILE}" ]]; then
  while IFS='=' read -r key value; do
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

API_BASE_URL="${API_BASE_URL:-http://127.0.0.1:${PAYMENTS_API_PORT:-28080}}"
BANK_SIM_URL="${BANK_SIM_URL:-http://127.0.0.1:${BANK_SIMULATOR_PORT:-28082}}"
VERIFY_LEDGER="${VERIFY_LEDGER:-1}"
RESULTS_DIR="${RESULTS_DIR:-${ROOT}/tests/load/results}"
mkdir -p "${RESULTS_DIR}"
SUMMARY_FILE="k6-${SCENARIO}-summary.json"

if [[ -z "${LOAD_ACCOUNTS_JSON:-}" ]]; then
  echo "Ensuring EU sanctions snapshot is loaded in Redis..."
  docker compose -f "${ROOT}/deploy/compose/compose.yaml" \
    --profile infra --profile apps --profile jobs \
    run --rm --no-deps -e SANCTIONS_FORCE_REFRESH=true sanctions-screener >/dev/null
  echo "Seeding funded debtor pool for k6 (${SCENARIO})..."
  LOAD_ACCOUNTS_JSON="$("${ROOT}/scripts/seed-load-accounts.sh")"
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
  -e "RUN_ID=${RUN_ID:-$(date +%s)}"
)

if [[ "${OTEL_EXPORT:-0}" == "1" || -n "${K6_OTEL_GRPC_EXPORTER_ENDPOINT:-}" ]]; then
  K6_ARGS+=(--out experimental-opentelemetry)
  DOCKER_ENV+=(
    -e "K6_OTEL_GRPC_EXPORTER_ENDPOINT=${K6_OTEL_GRPC_EXPORTER_ENDPOINT:-127.0.0.1:${OTLP_GRPC_PORT:-24317}}"
    -e "K6_OTEL_GRPC_EXPORTER_INSECURE=${K6_OTEL_GRPC_EXPORTER_INSECURE:-true}"
    -e "K6_OTEL_METRIC_PREFIX=${K6_OTEL_METRIC_PREFIX:-k6_}"
  )
fi

echo "Running k6 scenario '${SCENARIO}' against ${API_BASE_URL}..."
docker run --rm --network host \
  -u "$(id -u):$(id -g)" \
  -v "${ROOT}/tests/load:/scripts:ro" \
  -v "${RESULTS_DIR}:/results" \
  "${DOCKER_ENV[@]}" \
  "${K6_IMAGE}" run "${K6_ARGS[@]}" "$@" "${SCRIPT}"

if [[ "${VERIFY_LEDGER}" == "1" ]]; then
  echo "Verifying double-entry ledger invariants and zero duplicate payments..."
  DSN="${DATABASE_URL:-postgres://${POSTGRES_USER:-postgres}:${POSTGRES_ADMIN_PASSWORD:-postgres-local}@127.0.0.1:${POSTGRES_PORT:-25432}/ledger?sslmode=disable}"
  (cd "${ROOT}/services/payments" && go run ./cmd/ledgerctl verify --dsn="${DSN}" --json)

  DUPLICATES="$(docker compose -f "${ROOT}/deploy/compose/compose.yaml" exec -T postgres \
    psql -U "${POSTGRES_USER:-postgres}" -d ledger -tAc "
      SELECT (COUNT(*) - COUNT(DISTINCT uetr))
           + (COUNT(*) - COUNT(DISTINCT (debtor_account_id, end_to_end_id)))
        FROM payments;
    ")"
  if [[ "${DUPLICATES}" != "0" ]]; then
    echo "ERROR: detected ${DUPLICATES} duplicate payment rows!" >&2
    exit 1
  fi
  echo "Duplicate payment check: OK (0 duplicates)"
fi

echo "Summary JSON written to ${RESULTS_DIR}/${SUMMARY_FILE}"
