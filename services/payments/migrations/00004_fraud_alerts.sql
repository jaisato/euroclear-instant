-- +goose Up
-- +goose StatementBegin
CREATE TABLE fraud_alerts (
    id                UUID        PRIMARY KEY,
    event_id          UUID        NOT NULL,
    payment_id        UUID        NOT NULL,
    debtor_account_id UUID        NOT NULL,
    creditor_iban     TEXT        NOT NULL CHECK (length(trim(creditor_iban)) > 0),
    rule_code         TEXT        NOT NULL CHECK (length(trim(rule_code)) > 0),
    severity          TEXT        NOT NULL CHECK (severity IN ('medium', 'high', 'critical')),
    amount_minor      BIGINT      NOT NULL CHECK (amount_minor > 0),
    window_count      BIGINT      NOT NULL CHECK (window_count >= 0),
    window_sum_minor  BIGINT      NOT NULL CHECK (window_sum_minor >= 0),
    details           JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (event_id, rule_code)
);

CREATE INDEX idx_fraud_alerts_created_at ON fraud_alerts (created_at DESC, id DESC);
CREATE INDEX idx_fraud_alerts_debtor_created ON fraud_alerts (debtor_account_id, created_at DESC);
CREATE INDEX idx_fraud_alerts_payment_id ON fraud_alerts (payment_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS fraud_alerts;
-- +goose StatementEnd
