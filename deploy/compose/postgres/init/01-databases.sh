#!/bin/sh
# Creates application roles and databases on first start of the PostgreSQL
# volume. Runs as the postgres superuser via docker-entrypoint-initdb.d.
set -eu

psql -v ON_ERROR_STOP=1 --username "$POSTGRES_USER" --dbname postgres <<-SQL
	-- Payments ledger (double-entry postings + transactional outbox).
	CREATE ROLE ledger LOGIN PASSWORD '${LEDGER_DB_PASSWORD}';
	CREATE DATABASE ledger OWNER ledger;

	-- Temporal persistence and visibility stores.
	CREATE ROLE temporal LOGIN PASSWORD '${TEMPORAL_DB_PASSWORD}';
	CREATE DATABASE temporal OWNER temporal;
	CREATE DATABASE temporal_visibility OWNER temporal;
SQL

echo "init: created databases ledger, temporal, temporal_visibility"
