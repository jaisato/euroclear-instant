package payments

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
)

const (
	defaultAuditLimit = 25
	maxAuditLimit     = 100
)

// AuditAccountView combines account metadata with its verifiable balance head.
type AuditAccountView struct {
	ID             uuid.UUID          `json:"id"`
	IBAN           string             `json:"iban"`
	BIC            string             `json:"bic"`
	HolderName     string             `json:"holder_name"`
	Kind           ledger.AccountKind `json:"kind"`
	AvailableMinor int64              `json:"available_minor"`
	HeldMinor      int64              `json:"held_minor"`
	LastSeq        int64              `json:"last_seq"`
	UpdatedAt      time.Time          `json:"updated_at"`
}

// AuditPostingView pairs an immutable posting with its parent journal metadata.
type AuditPostingView struct {
	ID          int64         `json:"id"`
	JournalID   uuid.UUID     `json:"journal_id"`
	Reference   string        `json:"reference"`
	Description string        `json:"description"`
	AccountID   uuid.UUID     `json:"account_id"`
	AccountSeq  int64         `json:"account_seq"`
	AmountMinor int64         `json:"amount_minor"`
	Bucket      ledger.Bucket `json:"bucket"`
	CreatedAt   time.Time     `json:"created_at"`
}

// AuditHoldView serialises a liquidity hold for the audit console.
type AuditHoldView struct {
	ID          uuid.UUID         `json:"id"`
	PaymentID   uuid.UUID         `json:"payment_id"`
	AccountID   uuid.UUID         `json:"account_id"`
	AmountMinor int64             `json:"amount_minor"`
	Status      ledger.HoldStatus `json:"status"`
	CreatedAt   time.Time         `json:"created_at"`
	ResolvedAt  *time.Time        `json:"resolved_at,omitempty"`
}

// AuditOutboxView serialises an outbox event emitted for Debezium CDC.
type AuditOutboxView struct {
	ID            uuid.UUID `json:"id"`
	AggregateType string    `json:"aggregate_type"`
	AggregateID   string    `json:"aggregate_id"`
	EventType     string    `json:"event_type"`
	TraceParent   string    `json:"trace_parent,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// AuditInvariantsView serialises the accounting invariant check counts.
type AuditInvariantsView struct {
	OK                     bool  `json:"ok"`
	TotalPostingsSum       int64 `json:"total_postings_sum"`
	UnbalancedJournals     int64 `json:"unbalanced_journals"`
	MismatchedAccountHeads int64 `json:"mismatched_account_heads"`
	NegativeAccounts       int64 `json:"negative_accounts"`
	MismatchedActiveHolds  int64 `json:"mismatched_active_holds"`
}

// LedgerAuditView is a single repeatable-read snapshot of ledger state and invariants.
type LedgerAuditView struct {
	CheckedAt  time.Time           `json:"checked_at"`
	Invariants AuditInvariantsView `json:"invariants"`
	Accounts   []AuditAccountView  `json:"accounts"`
	Postings   []AuditPostingView  `json:"postings"`
	Holds      []AuditHoldView     `json:"holds"`
	Outbox     []AuditOutboxView   `json:"outbox"`
	Payments   []Payment           `json:"payments"`
}

// GetLedgerAudit reads accounts, recent postings, holds, outbox events, recent
// payments, and full ledger invariants inside one RepeatableRead read-only tx.
func (s *Service) GetLedgerAudit(ctx context.Context, limit int) (LedgerAuditView, error) {
	if limit <= 0 || limit > maxAuditLimit {
		limit = defaultAuditLimit
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return LedgerAuditView{}, fmt.Errorf("payments: begin audit tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	inv, err := ledger.VerifyInvariantsTx(ctx, tx)
	if err != nil {
		return LedgerAuditView{}, fmt.Errorf("payments: verify invariants: %w", err)
	}

	accounts, err := collectAudit(ctx, tx, "accounts", `
		SELECT a.id, a.iban, a.bic, a.holder_name, a.kind,
		       h.available_minor, h.held_minor, h.last_seq, h.updated_at
		  FROM accounts a
		  JOIN account_heads h ON h.account_id = a.id
		 ORDER BY a.created_at DESC, a.id DESC
		 LIMIT $1
	`, limit, func(row pgx.CollectableRow) (AuditAccountView, error) {
		var a AuditAccountView
		err := row.Scan(&a.ID, &a.IBAN, &a.BIC, &a.HolderName, &a.Kind,
			&a.AvailableMinor, &a.HeldMinor, &a.LastSeq, &a.UpdatedAt)
		return a, err
	})
	if err != nil {
		return LedgerAuditView{}, err
	}

	postings, err := collectAudit(ctx, tx, "postings", `
		SELECT p.id, p.journal_id, j.reference, j.description,
		       p.account_id, p.account_seq, p.amount_minor, p.bucket, p.created_at
		  FROM postings p
		  JOIN journals j ON j.id = p.journal_id
		 ORDER BY p.id DESC
		 LIMIT $1
	`, limit, func(row pgx.CollectableRow) (AuditPostingView, error) {
		var p AuditPostingView
		err := row.Scan(&p.ID, &p.JournalID, &p.Reference, &p.Description,
			&p.AccountID, &p.AccountSeq, &p.AmountMinor, &p.Bucket, &p.CreatedAt)
		return p, err
	})
	if err != nil {
		return LedgerAuditView{}, err
	}

	holds, err := collectAudit(ctx, tx, "holds", `
		SELECT id, payment_id, account_id, amount_minor, status, created_at, resolved_at
		  FROM holds
		 ORDER BY created_at DESC, id DESC
		 LIMIT $1
	`, limit, func(row pgx.CollectableRow) (AuditHoldView, error) {
		var h AuditHoldView
		err := row.Scan(&h.ID, &h.PaymentID, &h.AccountID, &h.AmountMinor,
			&h.Status, &h.CreatedAt, &h.ResolvedAt)
		return h, err
	})
	if err != nil {
		return LedgerAuditView{}, err
	}

	outbox, err := collectAudit(ctx, tx, "outbox", `
		SELECT id, aggregate_type, aggregate_id, event_type, COALESCE(trace_parent, ''), created_at
		  FROM outbox
		 ORDER BY created_at DESC, id DESC
		 LIMIT $1
	`, limit, func(row pgx.CollectableRow) (AuditOutboxView, error) {
		var o AuditOutboxView
		err := row.Scan(&o.ID, &o.AggregateType, &o.AggregateID, &o.EventType,
			&o.TraceParent, &o.CreatedAt)
		return o, err
	})
	if err != nil {
		return LedgerAuditView{}, err
	}

	recentPayments, err := collectAudit(ctx, tx, "payments", `
		SELECT id, end_to_end_id, uetr, debtor_account_id,
		       creditor_iban, creditor_bic, creditor_name,
		       amount_minor, currency, remittance_info, status, hold_id,
		       created_at, updated_at
		  FROM payments
		 ORDER BY created_at DESC, id DESC
		 LIMIT $1
	`, limit, func(row pgx.CollectableRow) (Payment, error) {
		var pay Payment
		err := row.Scan(
			&pay.ID, &pay.EndToEndID, &pay.UETR, &pay.DebtorAccountID,
			&pay.CreditorIBAN, &pay.CreditorBIC, &pay.CreditorName,
			&pay.AmountMinor, &pay.Currency, &pay.RemittanceInfo, &pay.Status, &pay.HoldID,
			&pay.CreatedAt, &pay.UpdatedAt,
		)
		return pay, err
	})
	if err != nil {
		return LedgerAuditView{}, err
	}

	return LedgerAuditView{
		CheckedAt: time.Now().UTC(),
		Invariants: AuditInvariantsView{
			OK:                     inv.OK(),
			TotalPostingsSum:       inv.TotalPostingsSum,
			UnbalancedJournals:     inv.UnbalancedJournals,
			MismatchedAccountHeads: inv.MismatchedAccountHeads,
			NegativeAccounts:       inv.NegativeAccounts,
			MismatchedActiveHolds:  inv.MismatchedActiveHolds,
		},
		Accounts: accounts,
		Postings: postings,
		Holds:    holds,
		Outbox:   outbox,
		Payments: recentPayments,
	}, nil
}

func collectAudit[T any](
	ctx context.Context,
	tx pgx.Tx,
	label, query string,
	limit int,
	scan func(pgx.CollectableRow) (T, error),
) ([]T, error) {
	rows, err := tx.Query(ctx, query, limit)
	if err != nil {
		return nil, fmt.Errorf("payments: list audit %s: %w", label, err)
	}
	items, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, fmt.Errorf("payments: scan audit %s: %w", label, err)
	}
	if items == nil {
		items = make([]T, 0)
	}
	return items, nil
}
