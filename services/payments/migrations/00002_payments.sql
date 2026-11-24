-- +goose Up
-- +goose StatementBegin

CREATE TYPE payment_status AS ENUM ('reserved', 'settled', 'reverted', 'uncertain');

CREATE TABLE payments (
    id                UUID           PRIMARY KEY,
    end_to_end_id     TEXT           NOT NULL,
    uetr              UUID           NOT NULL UNIQUE,
    debtor_account_id UUID           NOT NULL REFERENCES accounts(id),
    creditor_iban     TEXT           NOT NULL,
    creditor_bic      TEXT           NOT NULL,
    creditor_name     TEXT           NOT NULL,
    amount_minor      BIGINT         NOT NULL CHECK (amount_minor > 0),
    currency          CHAR(3)        NOT NULL DEFAULT 'EUR' CHECK (currency = 'EUR'),
    remittance_info   TEXT           NOT NULL DEFAULT '',
    status            payment_status NOT NULL DEFAULT 'reserved',
    hold_id           UUID           NOT NULL UNIQUE REFERENCES holds(id),
    created_at        TIMESTAMPTZ    NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ    NOT NULL DEFAULT now(),
    UNIQUE (debtor_account_id, end_to_end_id)
);

CREATE INDEX idx_payments_debtor_created ON payments (debtor_account_id, created_at DESC);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS payments;
DROP TYPE IF EXISTS payment_status;
-- +goose StatementEnd
