-- +goose Up
-- +goose StatementBegin
CREATE TABLE reconciliation_runs (
    id                        UUID        PRIMARY KEY,
    started_at                TIMESTAMPTZ NOT NULL,
    completed_at              TIMESTAMPTZ NOT NULL,
    status                    TEXT        NOT NULL CHECK (status IN ('clean', 'breaks_found', 'failed')),
    ledger_settled_count      INTEGER     NOT NULL DEFAULT 0 CHECK (ledger_settled_count >= 0),
    ledger_settled_minor      BIGINT      NOT NULL DEFAULT 0 CHECK (ledger_settled_minor >= 0),
    bank_settled_count        INTEGER     NOT NULL DEFAULT 0 CHECK (bank_settled_count >= 0),
    bank_settled_minor        BIGINT      NOT NULL DEFAULT 0 CHECK (bank_settled_minor >= 0),
    break_count               INTEGER     NOT NULL DEFAULT 0 CHECK (break_count >= 0),
    invariants_ok             BOOLEAN     NOT NULL DEFAULT true,
    liquidity_available_minor BIGINT      NOT NULL DEFAULT 0,
    liquidity_held_minor      BIGINT      NOT NULL DEFAULT 0 CHECK (liquidity_held_minor >= 0),
    active_holds_count        INTEGER     NOT NULL DEFAULT 0 CHECK (active_holds_count >= 0),
    error_message             TEXT        NOT NULL DEFAULT '',
    CHECK (completed_at >= started_at)
);

CREATE INDEX idx_reconciliation_runs_completed ON reconciliation_runs (completed_at DESC, id DESC);

CREATE TABLE reconciliation_breaks (
    id                  UUID        PRIMARY KEY,
    run_id              UUID        NOT NULL REFERENCES reconciliation_runs(id) ON DELETE CASCADE,
    uetr                UUID        NOT NULL,
    end_to_end_id       TEXT        NOT NULL DEFAULT '',
    break_type          TEXT        NOT NULL CHECK (break_type IN (
        'missing_in_bank',
        'missing_in_ledger',
        'amount_mismatch',
        'status_mismatch',
        'duplicate_in_bank',
        'malformed_entry'
    )),
    ledger_amount_minor BIGINT,
    bank_amount_minor   BIGINT,
    ledger_status       TEXT        NOT NULL DEFAULT '',
    details             JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_reconciliation_breaks_run ON reconciliation_breaks (run_id, uetr, break_type, id);
CREATE INDEX idx_reconciliation_breaks_uetr ON reconciliation_breaks (uetr);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS reconciliation_breaks;
DROP TABLE IF EXISTS reconciliation_runs;
-- +goose StatementEnd
