-- +goose Up
-- +goose StatementBegin

-- Daily + intraday EU Consolidated Financial Sanctions pre-screening runs and
-- append-only audit trail (Regulation (EU) 2024/886 Art. 5d).
CREATE TYPE sanctions_decision AS ENUM ('clear', 'review', 'blocked');
CREATE TYPE sanctions_run_status AS ENUM ('running', 'completed', 'skipped', 'failed');

CREATE TABLE sanctions_runs (
    id                UUID                 PRIMARY KEY,
    source_uri        TEXT                 NOT NULL,
    source_etag       TEXT                 NOT NULL DEFAULT '',
    source_sha256     TEXT                 NOT NULL CHECK (source_sha256 ~ '^[0-9a-f]{64}$'),
    entries_count     INTEGER              NOT NULL DEFAULT 0 CHECK (entries_count >= 0),
    accounts_screened INTEGER              NOT NULL DEFAULT 0 CHECK (accounts_screened >= 0),
    hits_count        INTEGER              NOT NULL DEFAULT 0 CHECK (hits_count >= 0),
    status            sanctions_run_status NOT NULL,
    started_at        TIMESTAMPTZ          NOT NULL DEFAULT now(),
    completed_at      TIMESTAMPTZ
);

CREATE INDEX idx_sanctions_runs_started ON sanctions_runs (started_at DESC);

-- Append-only per-account screening audit trail (protected by prevent_ledger_mutation).
CREATE TABLE sanctions_audit (
    id               BIGINT             GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id           UUID               NOT NULL REFERENCES sanctions_runs(id),
    account_id       UUID               NOT NULL REFERENCES accounts(id),
    iban_hash        TEXT               NOT NULL CHECK (iban_hash ~ '^[0-9a-f]{64}$'),
    decision         sanctions_decision NOT NULL,
    matched_entry_id TEXT               NOT NULL DEFAULT '',
    matched_name     TEXT               NOT NULL DEFAULT '',
    score            DOUBLE PRECISION   NOT NULL DEFAULT 0 CHECK (score >= 0 AND score <= 1),
    screened_at      TIMESTAMPTZ        NOT NULL DEFAULT now(),
    UNIQUE (run_id, account_id)
);

CREATE INDEX idx_sanctions_audit_iban_hash_screened
    ON sanctions_audit (iban_hash, screened_at DESC);

CREATE TRIGGER trg_sanctions_audit_immutable
    BEFORE UPDATE OR DELETE ON sanctions_audit
    FOR EACH ROW EXECUTE FUNCTION prevent_ledger_mutation();

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS sanctions_audit;
DROP TABLE IF EXISTS sanctions_runs;
DROP TYPE IF EXISTS sanctions_run_status;
DROP TYPE IF EXISTS sanctions_decision;
-- +goose StatementEnd
