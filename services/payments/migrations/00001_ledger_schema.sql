-- +goose Up
-- +goose StatementBegin

-- Double-entry immutable ledger + Transactional Outbox + Idempotency store.
-- All monetary amounts are signed 64-bit integers in EUR minor units (euro cents):
--   negative = debit, positive = credit.
-- Every journal must sum to zero across its postings (enforced by a deferred
-- constraint trigger at COMMIT).

CREATE TYPE account_kind AS ENUM ('customer', 'settlement', 'suspense');
CREATE TYPE posting_bucket AS ENUM ('available', 'held');
CREATE TYPE hold_status AS ENUM ('active', 'settled', 'released');

CREATE TABLE accounts (
    id             UUID         PRIMARY KEY,
    iban           TEXT         NOT NULL UNIQUE,
    bic            TEXT         NOT NULL,
    holder_name    TEXT         NOT NULL,
    currency       CHAR(3)      NOT NULL DEFAULT 'EUR' CHECK (currency = 'EUR'),
    kind           account_kind NOT NULL,
    allow_negative BOOLEAN      NOT NULL DEFAULT FALSE,
    created_at     TIMESTAMPTZ  NOT NULL DEFAULT now()
);

-- Verifiable per-account balance head updated in the same transaction as postings
-- using optimistic concurrency (WHERE account_id = $1 AND last_seq = $2).
CREATE TABLE account_heads (
    account_id      UUID        PRIMARY KEY REFERENCES accounts(id),
    last_seq        BIGINT      NOT NULL DEFAULT 0 CHECK (last_seq >= 0),
    available_minor BIGINT      NOT NULL DEFAULT 0,
    held_minor      BIGINT      NOT NULL DEFAULT 0 CHECK (held_minor >= 0),
    allow_negative  BOOLEAN     NOT NULL DEFAULT FALSE,
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT chk_account_heads_liquidity CHECK (allow_negative OR available_minor >= 0)
);

CREATE TABLE journals (
    id          UUID        PRIMARY KEY,
    reference   TEXT        NOT NULL UNIQUE,
    description TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Append-only ledger lines. Updates and deletes are forbidden by trigger.
CREATE TABLE postings (
    id           BIGINT         GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    journal_id   UUID           NOT NULL REFERENCES journals(id),
    account_id   UUID           NOT NULL REFERENCES accounts(id),
    account_seq  BIGINT         NOT NULL CHECK (account_seq > 0),
    amount_minor BIGINT         NOT NULL CHECK (amount_minor <> 0),
    bucket       posting_bucket NOT NULL,
    created_at   TIMESTAMPTZ    NOT NULL DEFAULT now(),
    UNIQUE (account_id, account_seq)
);

CREATE INDEX idx_postings_journal_id ON postings (journal_id);
CREATE INDEX idx_postings_account_id_created ON postings (account_id, created_at DESC, id DESC);

-- Prevent mutation of committed ledger entries.
CREATE FUNCTION prevent_ledger_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'ledger table % is append-only: % is forbidden', TG_TABLE_NAME, TG_OP
        USING ERRCODE = 'restrict_violation';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_journals_immutable
    BEFORE UPDATE OR DELETE ON journals
    FOR EACH ROW EXECUTE FUNCTION prevent_ledger_mutation();

CREATE TRIGGER trg_postings_immutable
    BEFORE UPDATE OR DELETE ON postings
    FOR EACH ROW EXECUTE FUNCTION prevent_ledger_mutation();

-- Deferred invariant: at COMMIT every touched journal must have >= 2 postings
-- and the sum of its amount_minor values must equal zero.
CREATE FUNCTION verify_journal_balanced() RETURNS TRIGGER AS $$
DECLARE
    v_sum   BIGINT;
    v_count BIGINT;
BEGIN
    SELECT COALESCE(SUM(amount_minor), 0), COUNT(*)
      INTO v_sum, v_count
      FROM postings
     WHERE journal_id = NEW.journal_id;

    IF v_count < 2 THEN
        RAISE EXCEPTION 'journal % must contain at least 2 postings (got %)', NEW.journal_id, v_count
            USING ERRCODE = 'check_violation';
    END IF;

    IF v_sum <> 0 THEN
        RAISE EXCEPTION 'journal % is unbalanced: sum(amount_minor) = %', NEW.journal_id, v_sum
            USING ERRCODE = 'check_violation';
    END IF;

    RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE CONSTRAINT TRIGGER trg_postings_zero_sum
    AFTER INSERT ON postings
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION verify_journal_balanced();

-- Liquidity reservations created prior to settlement and either settled or released.
CREATE TABLE holds (
    id                    UUID        PRIMARY KEY,
    payment_id            UUID        NOT NULL UNIQUE,
    account_id            UUID        NOT NULL REFERENCES accounts(id),
    amount_minor          BIGINT      NOT NULL CHECK (amount_minor > 0),
    status                hold_status NOT NULL DEFAULT 'active',
    hold_journal_id       UUID        NOT NULL REFERENCES journals(id),
    resolution_journal_id UUID        REFERENCES journals(id),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at           TIMESTAMPTZ,
    CONSTRAINT chk_holds_resolution CHECK (
        (status = 'active' AND resolution_journal_id IS NULL AND resolved_at IS NULL)
        OR (status IN ('settled', 'released') AND resolution_journal_id IS NOT NULL AND resolved_at IS NOT NULL)
    )
);

CREATE INDEX idx_holds_account_active ON holds (account_id) WHERE status = 'active';

-- Transactional Outbox consumed via PostgreSQL logical replication (Debezium Outbox Event Router).
CREATE TABLE outbox (
    id             UUID        PRIMARY KEY,
    aggregate_type TEXT        NOT NULL,
    aggregate_id   TEXT        NOT NULL,
    event_type     TEXT        NOT NULL,
    payload        JSONB       NOT NULL,
    trace_parent   TEXT,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_outbox_created_at ON outbox (created_at);

-- Idempotency store keyed by (scope, key) and EndToEndId to block duplicate payments.
CREATE TABLE idempotency_keys (
    scope         TEXT        NOT NULL,
    key           TEXT        NOT NULL,
    end_to_end_id TEXT        NOT NULL UNIQUE,
    request_hash  TEXT        NOT NULL,
    status_code   INTEGER,
    response_body JSONB,
    payment_id    UUID,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (scope, key)
);

CREATE INDEX idx_idempotency_keys_expires_at ON idempotency_keys (expires_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS outbox;
DROP TABLE IF EXISTS holds;
DROP TRIGGER IF EXISTS trg_postings_zero_sum ON postings;
DROP FUNCTION IF EXISTS verify_journal_balanced();
DROP TRIGGER IF EXISTS trg_postings_immutable ON postings;
DROP TRIGGER IF EXISTS trg_journals_immutable ON journals;
DROP FUNCTION IF EXISTS prevent_ledger_mutation();
DROP TABLE IF EXISTS postings;
DROP TABLE IF EXISTS journals;
DROP TABLE IF EXISTS account_heads;
DROP TABLE IF EXISTS accounts;
DROP TYPE IF EXISTS hold_status;
DROP TYPE IF EXISTS posting_bucket;
DROP TYPE IF EXISTS account_kind;
-- +goose StatementEnd
