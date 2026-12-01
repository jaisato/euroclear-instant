#!/usr/bin/env bash
# Reproducible CloudNativePG backup & PITR restore verification for EuroClear Instant.
#
# Spins up an ephemeral CNPG recovery cluster (`euroclear-pg-restore-test`) from Hetzner
# Object Storage backups, verifies PostgreSQL double-entry ledger invariants via
# `ledgerctl verify --json`, checks core table row counts, and tears down the test cluster.
#
# Usage:
#   ./scripts/verify-restore.sh [--dry-run] [--target-time "YYYY-MM-DD HH:MM:SS.00000+00"] [--keep-cluster]

set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd -- "${SCRIPT_DIR}/.." && pwd)"
MANIFEST="${REPO_ROOT}/deploy/platform/cnpg/restore-test-cluster.yaml"
NAMESPACE="${CNPG_NAMESPACE:-data}"
CLUSTER_NAME="euroclear-pg-restore-test"
LOCAL_PORT="${RESTORE_LOCAL_PORT:-15432}"
WAIT_TIMEOUT="${RESTORE_WAIT_TIMEOUT:-600s}"

DRY_RUN=false
KEEP_CLUSTER=false
TARGET_TIME=""
PF_PID=""
PF_LOG=""
TMP_MANIFEST=""
CLUSTER_CREATED=false

usage() {
  cat <<'EOF'
Usage: verify-restore.sh [OPTIONS]

Options:
  --dry-run                  Validate manifest & print restore steps without touching Kubernetes
  --target-time TIMESTAMP    Optional PITR targetTime with timezone (e.g. "2026-12-01 02:05:00.00000+00")
  --keep-cluster             Do not delete the ephemeral restore cluster on exit (for debugging)
  -h, --help                 Show this help message
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      DRY_RUN=true
      shift
      ;;
    --keep-cluster)
      KEEP_CLUSTER=true
      shift
      ;;
    --target-time)
      if [[ $# -lt 2 ]]; then
        echo "error: --target-time requires a timestamp argument" >&2
        exit 1
      fi
      TARGET_TIME="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if [[ ! -f "$MANIFEST" ]]; then
  echo "error: restore manifest not found at $MANIFEST" >&2
  exit 1
fi

if [[ -n "$TARGET_TIME" ]] && [[ ! "$TARGET_TIME" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}[T\ ][0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?(Z|[+-][0-9]{2}(:?[0-9]{2})?)$ ]]; then
  echo "error: --target-time must include an explicit timezone (e.g. \"2026-12-01 02:05:00.00000+00\" or RFC3339 Z; got: $TARGET_TIME)" >&2
  exit 1
fi

if [[ "$DRY_RUN" == "true" ]]; then
  echo "[dry-run] Manifest present: $MANIFEST"
  echo "[dry-run] Target namespace: $NAMESPACE"
  echo "[dry-run] Ephemeral cluster: $CLUSTER_NAME"
  if [[ -n "$TARGET_TIME" ]]; then
    echo "[dry-run] PITR targetTime: $TARGET_TIME"
  else
    echo "[dry-run] PITR targetTime: latest available WAL"
  fi
  echo "[dry-run] Planned steps:"
  echo "  1. Verify no pre-existing ${CLUSTER_NAME} cluster and local port ${LOCAL_PORT} is free"
  echo "  2. Apply ephemeral CNPG recovery cluster from $MANIFEST"
  echo "  3. Wait up to $WAIT_TIMEOUT for cluster $CLUSTER_NAME to reach Ready"
  echo "  4. Port-forward svc/${CLUSTER_NAME}-rw 127.0.0.1:${LOCAL_PORT} -> 5432"
  echo "  5. Run ledgerctl verify --json against restored ledger database"
  echo "  6. Verify row counts in accounts, journals, postings, and payments"
  echo "  7. Delete ephemeral cluster $CLUSTER_NAME (unless --keep-cluster)"
  exit 0
fi

for cmd in kubectl jq go; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "error: required command '$cmd' not found in PATH" >&2
    exit 1
  fi
done

if kubectl get cluster "$CLUSTER_NAME" -n "$NAMESPACE" >/dev/null 2>&1; then
  echo "error: cluster ${CLUSTER_NAME} already exists in namespace ${NAMESPACE}; delete it before running verify-restore.sh" >&2
  exit 1
fi

if bash -c "</dev/tcp/127.0.0.1/${LOCAL_PORT}" 2>/dev/null; then
  echo "error: 127.0.0.1:${LOCAL_PORT} is already in use; set RESTORE_LOCAL_PORT to a free port" >&2
  exit 1
fi

cleanup() {
  if [[ -n "$PF_PID" ]]; then
    kill "$PF_PID" 2>/dev/null || true
    wait "$PF_PID" 2>/dev/null || true
  fi
  if [[ -n "$PF_LOG" ]] && [[ -f "$PF_LOG" ]]; then
    rm -f "$PF_LOG"
  fi
  if [[ -n "$TMP_MANIFEST" ]] && [[ -f "$TMP_MANIFEST" ]]; then
    rm -f "$TMP_MANIFEST"
  fi
  if [[ "$CLUSTER_CREATED" == "true" ]]; then
    if [[ "$KEEP_CLUSTER" != "true" ]]; then
      echo "Cleaning up ephemeral cluster ${CLUSTER_NAME} in namespace ${NAMESPACE}..."
      kubectl delete cluster "$CLUSTER_NAME" -n "$NAMESPACE" --ignore-not-found=true >/dev/null || true
    else
      echo "Keeping ephemeral cluster ${CLUSTER_NAME} (--keep-cluster set)."
    fi
  fi
}
trap cleanup EXIT

echo "Starting CNPG restore verification in namespace ${NAMESPACE}..."
if [[ -n "$TARGET_TIME" ]]; then
  TMP_MANIFEST="$(mktemp)"
  awk -v ts="$TARGET_TIME" '
    BEGIN { matched = 0 }
    { print }
    /^[[:space:]]+source:[[:space:]]+euroclear-pg-backup$/ {
      matched = 1
      print "      recoveryTarget:"
      print "        targetTime: \"" ts "\""
    }
    END { if (!matched) exit 2 }
  ' "$MANIFEST" > "$TMP_MANIFEST"
  kubectl apply -f "$TMP_MANIFEST"
else
  kubectl apply -f "$MANIFEST"
fi
CLUSTER_CREATED=true

echo "Waiting up to ${WAIT_TIMEOUT} for ${CLUSTER_NAME} to become Ready..."
kubectl wait --for=condition=Ready "cluster/${CLUSTER_NAME}" -n "$NAMESPACE" --timeout="$WAIT_TIMEOUT"

echo "Reading database credentials from secret euroclear-pg-app..."
PG_PASSWORD="$(kubectl get secret euroclear-pg-app -n "$NAMESPACE" -o jsonpath='{.data.password}' | base64 -d)"
if [[ -z "$PG_PASSWORD" ]]; then
  echo "error: euroclear-pg-app secret password is empty" >&2
  exit 1
fi
PG_PASSWORD_ENC="$(printf '%s' "$PG_PASSWORD" | jq -sRr @uri)"

echo "Opening port-forward to svc/${CLUSTER_NAME}-rw on 127.0.0.1:${LOCAL_PORT}..."
PF_LOG="$(mktemp)"
kubectl port-forward "svc/${CLUSTER_NAME}-rw" -n "$NAMESPACE" "${LOCAL_PORT}:5432" >"$PF_LOG" 2>&1 &
PF_PID=$!

pf_ready=false
for _ in $(seq 1 30); do
  if ! kill -0 "$PF_PID" 2>/dev/null; then
    echo "error: kubectl port-forward exited prematurely:" >&2
    cat "$PF_LOG" >&2 || true
    exit 1
  fi
  if bash -c "</dev/tcp/127.0.0.1/${LOCAL_PORT}" 2>/dev/null; then
    pf_ready=true
    break
  fi
  sleep 1
done

if [[ "$pf_ready" != "true" ]]; then
  echo "error: timed out waiting for kubectl port-forward on 127.0.0.1:${LOCAL_PORT}:" >&2
  cat "$PF_LOG" >&2 || true
  exit 1
fi

RESTORE_DSN="postgres://ledger:${PG_PASSWORD_ENC}@127.0.0.1:${LOCAL_PORT}/ledger?sslmode=require"

echo "Running double-entry accounting invariant verification (ledgerctl verify --json)..."
VERIFY_RC=0
REPORT="$(cd "${REPO_ROOT}/services/payments" && DATABASE_URL="$RESTORE_DSN" go run ./cmd/ledgerctl verify --json)" || VERIFY_RC=$?
if [[ -n "$REPORT" ]]; then
  printf '%s\n' "$REPORT" | jq .
fi

if [[ "$VERIFY_RC" -ne 0 ]] || ! printf '%s' "$REPORT" | jq -e '.ok == true and .total_postings_sum == 0 and .unbalanced_journals == 0 and .negative_accounts == 0 and .mismatched_account_heads == 0 and .mismatched_active_holds == 0' >/dev/null; then
  echo "FAIL: restored ledger failed double-entry invariant verification (exit=${VERIFY_RC})!" >&2
  if [[ "$VERIFY_RC" -ne 0 ]]; then
    exit "$VERIFY_RC"
  fi
  exit 2
fi

echo "Checking core ledger table counts inside restored pod..."
kubectl exec "${CLUSTER_NAME}-1" -n "$NAMESPACE" -c postgres -- \
  psql -U postgres -d ledger -tAc \
  "SELECT 'accounts=' || count(*) FROM accounts UNION ALL SELECT 'journals=' || count(*) FROM journals UNION ALL SELECT 'postings=' || count(*) FROM postings UNION ALL SELECT 'payments=' || count(*) FROM payments;"

echo "PASS: CNPG backup restore and accounting invariants verified cleanly."
