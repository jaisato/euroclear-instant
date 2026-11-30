-- +goose Up
-- Indexes supporting global newest-first audit queries in GET /v1/audit/ledger.
CREATE INDEX IF NOT EXISTS idx_accounts_created_at_id ON accounts (created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_holds_created_at_id ON holds (created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_payments_created_at_id ON payments (created_at DESC, id DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_payments_created_at_id;
DROP INDEX IF EXISTS idx_holds_created_at_id;
DROP INDEX IF EXISTS idx_accounts_created_at_id;
