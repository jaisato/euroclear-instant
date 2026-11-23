#!/bin/sh
# Idempotently creates/upgrades the Temporal SQL schemas (replaces the
# deprecated temporalio/auto-setup image).
set -eu

SCHEMA_DIR=/etc/temporal/schema/postgresql/v12

sql() {
  db="$1"
  shift
  temporal-sql-tool --plugin "${DB}" --ep "${POSTGRES_SEEDS}" -p "${DB_PORT}" \
    -u "${POSTGRES_USER}" --pw "${POSTGRES_PWD}" --db "${db}" "$@"
}

for target in "temporal:temporal" "temporal_visibility:visibility"; do
  db="${target%%:*}"
  dir="${target##*:}"
  echo "temporal-schema: ${db}"
  sql "${db}" setup-schema -v 0.0
  sql "${db}" update-schema -d "${SCHEMA_DIR}/${dir}/versioned"
done

echo "temporal-schema: done"
