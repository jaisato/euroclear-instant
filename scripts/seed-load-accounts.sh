#!/usr/bin/env bash
# Seeds an idempotent pool of 20 high-liquidity customer accounts + the
# settlement omnibus via zero-sum double-entry journals for k6 load and chaos tests.
# Prints a JSON array of customer account UUIDs to stdout (or writes to --out FILE).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
COMPOSE_FILE="${ROOT}/deploy/compose/compose.yaml"
OUT_FILE=""
TARGET_BALANCE_MINOR="${SEED_TARGET_BALANCE_MINOR:-10000000000}" # EUR 100,000,000.00 per account

while [[ $# -gt 0 ]]; do
  case "$1" in
    --out)
      OUT_FILE="${2:?--out requires a path}"
      shift 2
      ;;
    --balance-minor)
      TARGET_BALANCE_MINOR="${2:?--balance-minor requires an integer}"
      shift 2
      ;;
    *)
      echo "usage: $0 [--out FILE] [--balance-minor INT]" >&2
      exit 2
      ;;
  esac
done

if ! [[ "${TARGET_BALANCE_MINOR}" =~ ^[1-9][0-9]*$ ]]; then
  echo "seed-load-accounts: TARGET_BALANCE_MINOR must be a positive integer" >&2
  exit 2
fi

run_psql() {
  if [[ -n "${DATABASE_URL:-}" ]]; then
    if ! command -v psql >/dev/null 2>&1; then
      echo "seed-load-accounts: DATABASE_URL is set but 'psql' is not installed" >&2
      exit 1
    fi
    psql "${DATABASE_URL}" -v ON_ERROR_STOP=1 -v target_balance="${TARGET_BALANCE_MINOR}" "$@"
  else
    docker compose -f "${COMPOSE_FILE}" exec -T postgres \
      psql -U "${POSTGRES_USER:-postgres}" -d ledger -v ON_ERROR_STOP=1 -v target_balance="${TARGET_BALANCE_MINOR}" "$@"
  fi
}

run_psql -q >/dev/null <<'EOSQL'
BEGIN;

SELECT set_config('seed.target_balance', :'target_balance', true);

-- 1. Ensure the SEPA Instant settlement omnibus exists (allow_negative = TRUE).
INSERT INTO accounts (id, iban, bic, holder_name, currency, kind, allow_negative)
VALUES (
  '00000000-0000-4000-8000-000000000001'::uuid,
  'ES9121000418450200051332',
  'CAIXESBBXXX',
  'EuroClear Instant Settlement Omnibus',
  'EUR',
  'settlement',
  TRUE
)
ON CONFLICT DO NOTHING;

INSERT INTO account_heads (account_id, last_seq, available_minor, held_minor, allow_negative)
SELECT id, 0, 0, 0, allow_negative
  FROM accounts
 WHERE kind = 'settlement'
ON CONFLICT (account_id) DO NOTHING;

-- 2. Ensure 20 deterministic customer accounts with valid ISO 13616 ES IBANs exist.
CREATE TEMP TABLE _seed_customers (
  ord         INT  NOT NULL,
  id          UUID NOT NULL,
  iban        TEXT NOT NULL,
  holder_name TEXT NOT NULL
) ON COMMIT DROP;

INSERT INTO _seed_customers (ord, id, iban, holder_name) VALUES
  ( 1, '10000000-0000-4000-8000-000000000001'::uuid, 'ES9221000418450200000001', 'Load Debtor 01'),
  ( 2, '10000000-0000-4000-8000-000000000002'::uuid, 'ES6521000418450200000002', 'Load Debtor 02'),
  ( 3, '10000000-0000-4000-8000-000000000003'::uuid, 'ES3821000418450200000003', 'Load Debtor 03'),
  ( 4, '10000000-0000-4000-8000-000000000004'::uuid, 'ES1121000418450200000004', 'Load Debtor 04'),
  ( 5, '10000000-0000-4000-8000-000000000005'::uuid, 'ES8121000418450200000005', 'Load Debtor 05'),
  ( 6, '10000000-0000-4000-8000-000000000006'::uuid, 'ES5421000418450200000006', 'Load Debtor 06'),
  ( 7, '10000000-0000-4000-8000-000000000007'::uuid, 'ES2721000418450200000007', 'Load Debtor 07'),
  ( 8, '10000000-0000-4000-8000-000000000008'::uuid, 'ES9721000418450200000008', 'Load Debtor 08'),
  ( 9, '10000000-0000-4000-8000-000000000009'::uuid, 'ES7021000418450200000009', 'Load Debtor 09'),
  (10, '10000000-0000-4000-8000-000000000010'::uuid, 'ES4321000418450200000010', 'Load Debtor 10'),
  (11, '10000000-0000-4000-8000-000000000011'::uuid, 'ES1621000418450200000011', 'Load Debtor 11'),
  (12, '10000000-0000-4000-8000-000000000012'::uuid, 'ES8621000418450200000012', 'Load Debtor 12'),
  (13, '10000000-0000-4000-8000-000000000013'::uuid, 'ES5921000418450200000013', 'Load Debtor 13'),
  (14, '10000000-0000-4000-8000-000000000014'::uuid, 'ES3221000418450200000014', 'Load Debtor 14'),
  (15, '10000000-0000-4000-8000-000000000015'::uuid, 'ES0521000418450200000015', 'Load Debtor 15'),
  (16, '10000000-0000-4000-8000-000000000016'::uuid, 'ES7521000418450200000016', 'Load Debtor 16'),
  (17, '10000000-0000-4000-8000-000000000017'::uuid, 'ES4821000418450200000017', 'Load Debtor 17'),
  (18, '10000000-0000-4000-8000-000000000018'::uuid, 'ES2121000418450200000018', 'Load Debtor 18'),
  (19, '10000000-0000-4000-8000-000000000019'::uuid, 'ES9121000418450200000019', 'Load Debtor 19'),
  (20, '10000000-0000-4000-8000-000000000020'::uuid, 'ES6421000418450200000020', 'Load Debtor 20');

INSERT INTO accounts (id, iban, bic, holder_name, currency, kind, allow_negative)
SELECT id, iban, 'CAIXESBBXXX', holder_name, 'EUR', 'customer', FALSE
  FROM _seed_customers
ON CONFLICT DO NOTHING;

INSERT INTO account_heads (account_id, last_seq, available_minor, held_minor, allow_negative)
SELECT a.id, 0, 0, 0, a.allow_negative
  FROM accounts a
  JOIN _seed_customers sc ON sc.iban = a.iban
ON CONFLICT (account_id) DO NOTHING;

-- 3. Top up any customer account below target_balance via balanced double-entry journals.
-- Acquire all 21 account_heads row locks ONCE upfront in global ascending account_id order
-- to match ledger.postJournalTx and prevent cross-iteration AB-BA deadlocks.
DO $$
DECLARE
  v_target      BIGINT := current_setting('seed.target_balance')::BIGINT;
  v_omnibus_id  UUID;
  v_omnibus_seq BIGINT;
  v_rec         RECORD;
  v_delta       BIGINT;
  v_journal_id  UUID;
  v_cust_seq    BIGINT;
BEGIN
  SELECT id INTO v_omnibus_id
    FROM accounts
   WHERE kind = 'settlement'
   ORDER BY created_at ASC
   LIMIT 1;

  IF v_omnibus_id IS NULL THEN
    RAISE EXCEPTION 'seed-load-accounts: settlement omnibus account not found';
  END IF;

  PERFORM 1
    FROM account_heads
   WHERE account_id = v_omnibus_id
      OR account_id IN (
           SELECT a.id FROM accounts a JOIN _seed_customers sc ON sc.iban = a.iban
         )
   ORDER BY account_id ASC
     FOR UPDATE;

  FOR v_rec IN
    SELECT a.id AS account_id, a.iban
      FROM accounts a
      JOIN _seed_customers sc ON sc.iban = a.iban
     ORDER BY sc.ord ASC
  LOOP
    SELECT GREATEST(0, v_target - available_minor), last_seq
      INTO v_delta, v_cust_seq
      FROM account_heads
     WHERE account_id = v_rec.account_id;

    IF v_delta > 0 THEN
      SELECT last_seq INTO v_omnibus_seq
        FROM account_heads
       WHERE account_id = v_omnibus_id;

      v_journal_id := gen_random_uuid();
      INSERT INTO journals (id, reference, description)
      VALUES (
        v_journal_id,
        'seed-fund-' || v_rec.iban || '-' || v_journal_id::text,
        'Load test liquidity funding for ' || v_rec.iban
      );

      UPDATE account_heads
         SET last_seq = last_seq + 1,
             available_minor = available_minor - v_delta,
             updated_at = now()
       WHERE account_id = v_omnibus_id;

      UPDATE account_heads
         SET last_seq = last_seq + 1,
             available_minor = available_minor + v_delta,
             updated_at = now()
       WHERE account_id = v_rec.account_id;

      INSERT INTO postings (journal_id, account_id, account_seq, amount_minor, bucket)
      VALUES
        (v_journal_id, v_omnibus_id, v_omnibus_seq + 1, -v_delta, 'available'),
        (v_journal_id, v_rec.account_id, v_cust_seq + 1, v_delta, 'available');
    END IF;
  END LOOP;
END $$;

COMMIT;
EOSQL

ACCOUNTS_JSON="$(run_psql -tAc "
SELECT json_agg(a.id ORDER BY a.id)::text
  FROM accounts a
 WHERE a.iban IN (
   'ES9221000418450200000001','ES6521000418450200000002','ES3821000418450200000003','ES1121000418450200000004',
   'ES8121000418450200000005','ES5421000418450200000006','ES2721000418450200000007','ES9721000418450200000008',
   'ES7021000418450200000009','ES4321000418450200000010','ES1621000418450200000011','ES8621000418450200000012',
   'ES5921000418450200000013','ES3221000418450200000014','ES0521000418450200000015','ES7521000418450200000016',
   'ES4821000418450200000017','ES2121000418450200000018','ES9121000418450200000019','ES6421000418450200000020'
 );
")"

if [[ -z "${ACCOUNTS_JSON}" || "${ACCOUNTS_JSON}" == "null" ]]; then
  echo "seed-load-accounts: failed to fetch seeded accounts" >&2
  exit 1
fi

if [[ -n "${OUT_FILE}" ]]; then
  printf '%s\n' "${ACCOUNTS_JSON}" > "${OUT_FILE}"
else
  printf '%s\n' "${ACCOUNTS_JSON}"
fi
