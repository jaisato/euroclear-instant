#!/bin/sh
# Creates application roles and databases on first start of the PostgreSQL
# volume. Runs as the postgres superuser via docker-entrypoint-initdb.d.
set -eu

psql -v ON_ERROR_STOP=1 \
  --username "$POSTGRES_USER" \
  --dbname postgres \
  -v ledger_pw="$LEDGER_DB_PASSWORD" \
  -v temporal_pw="$TEMPORAL_DB_PASSWORD" <<-'SQL'
	-- Payments ledger (double-entry postings + transactional outbox).
	-- REPLICATION enables Debezium pgoutput logical decoding on public.outbox.
	CREATE ROLE ledger LOGIN REPLICATION PASSWORD :'ledger_pw';
	CREATE DATABASE ledger OWNER ledger;

	-- Temporal persistence and visibility stores.
	CREATE ROLE temporal LOGIN PASSWORD :'temporal_pw';
	CREATE DATABASE temporal OWNER temporal;
	CREATE DATABASE temporal_visibility OWNER temporal;
SQL

echo "init: created databases ledger, temporal, temporal_visibility"
