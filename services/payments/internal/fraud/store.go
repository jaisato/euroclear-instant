package fraud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store persists and queries fraud alerts in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore builds a PostgreSQL-backed fraud alert Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// SaveAlerts inserts all alerts atomically in a single PostgreSQL transaction
// using a batch with ON CONFLICT (event_id, rule_code) DO NOTHING.
func (s *Store) SaveAlerts(ctx context.Context, alerts []Alert) error {
	if s == nil || s.pool == nil {
		return errors.New("fraud store: pool is nil")
	}
	if len(alerts) == 0 {
		return nil
	}

	var batch pgx.Batch
	for _, a := range alerts {
		details := a.Details
		if details == nil {
			details = map[string]any{}
		}
		rawDetails, err := json.Marshal(details)
		if err != nil {
			return fmt.Errorf("fraud store: marshal details: %w", err)
		}
		batch.Queue(`
			INSERT INTO fraud_alerts (
				id, event_id, payment_id, debtor_account_id, creditor_iban,
				rule_code, severity, amount_minor, window_count, window_sum_minor, details, created_at
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (event_id, rule_code) DO NOTHING
		`, a.ID, a.EventID, a.PaymentID, a.DebtorAccountID, a.CreditorIBAN,
			a.RuleCode, a.Severity, a.AmountMinor, a.WindowCount, a.WindowSumMinor, rawDetails, a.CreatedAt)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("fraud store: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	br := tx.SendBatch(ctx, &batch)
	for i := range alerts {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return fmt.Errorf("fraud store: insert alert %s: %w", alerts[i].RuleCode, err)
		}
	}
	if err := br.Close(); err != nil {
		return fmt.Errorf("fraud store: close batch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("fraud store: commit alerts: %w", err)
	}
	return nil
}

// ListRecent returns up to limit most recent fraud alerts (newest first).
func (s *Store) ListRecent(ctx context.Context, limit int) ([]Alert, error) {
	if s == nil || s.pool == nil {
		return nil, errors.New("fraud store: pool is nil")
	}
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, event_id, payment_id, debtor_account_id, creditor_iban,
		       rule_code, severity, amount_minor, window_count, window_sum_minor,
		       details, created_at
		  FROM fraud_alerts
		 ORDER BY created_at DESC, id DESC
		 LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("fraud store: list alerts: %w", err)
	}
	defer rows.Close()

	out := make([]Alert, 0)
	for rows.Next() {
		var a Alert
		var rawDetails []byte
		if err := rows.Scan(
			&a.ID, &a.EventID, &a.PaymentID, &a.DebtorAccountID, &a.CreditorIBAN,
			&a.RuleCode, &a.Severity, &a.AmountMinor, &a.WindowCount, &a.WindowSumMinor,
			&rawDetails, &a.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("fraud store: scan alert: %w", err)
		}
		if len(rawDetails) > 0 {
			if err := json.Unmarshal(rawDetails, &a.Details); err != nil {
				return nil, fmt.Errorf("fraud store: decode details: %w", err)
			}
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
