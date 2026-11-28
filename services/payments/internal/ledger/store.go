package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultMaxRetries = 12
	baseRetryDelay    = 5 * time.Millisecond

	pgErrUniqueViolation        = "23505"
	pgErrCheckViolation         = "23514"
	pgErrSerializationFailure   = "40001"
	pgErrDeadlockDetected       = "40P01"
	constraintAccountSeq        = "postings_account_id_account_seq_key"
	constraintAccountsIBAN      = "accounts_iban_key"
	constraintJournalsReference = "journals_reference_key"
	constraintHoldsPaymentID    = "holds_payment_id_key"
	constraintLiquidity         = "chk_account_heads_liquidity"
)

// Store persists accounts, double-entry journals, liquidity holds and
// transactional outbox events in PostgreSQL.
type Store struct {
	pool       *pgxpool.Pool
	maxRetries int
}

// Option configures a Store.
type Option func(*Store)

// WithMaxRetries sets the upper bound on optimistic-concurrency retries.
func WithMaxRetries(n int) Option {
	return func(s *Store) {
		if n > 0 {
			s.maxRetries = n
		}
	}
}

// NewStore builds a Store backed by pool.
func NewStore(pool *pgxpool.Pool, opts ...Option) *Store {
	s := &Store{pool: pool, maxRetries: defaultMaxRetries}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// CreateAccount inserts an account and its initial zero balance head atomically.
func (s *Store) CreateAccount(ctx context.Context, p CreateAccountParams) (Account, error) {
	iban := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(p.IBAN), " ", ""))
	bic := strings.ToUpper(strings.TrimSpace(p.BIC))
	holder := strings.TrimSpace(p.HolderName)
	if iban == "" || bic == "" || holder == "" || !p.Kind.Valid() {
		return Account{}, fmt.Errorf("%w: iban, bic, holder_name and valid kind are required", ErrInvalidInput)
	}
	id := p.ID
	if id == uuid.Nil {
		id = uuid.New()
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return Account{}, fmt.Errorf("ledger: begin create account: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var acc Account
	err = tx.QueryRow(ctx, `
		INSERT INTO accounts (id, iban, bic, holder_name, currency, kind, allow_negative)
		VALUES ($1, $2, $3, $4, 'EUR', $5, $6)
		RETURNING id, iban, bic, holder_name, currency, kind, allow_negative, created_at
	`, id, iban, bic, holder, p.Kind, p.AllowNegative).Scan(
		&acc.ID, &acc.IBAN, &acc.BIC, &acc.HolderName, &acc.Currency,
		&acc.Kind, &acc.AllowNegative, &acc.CreatedAt,
	)
	if err != nil {
		return Account{}, mapWriteError("insert account", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO account_heads (account_id, last_seq, available_minor, held_minor, allow_negative)
		VALUES ($1, 0, 0, 0, $2)
	`, acc.ID, acc.AllowNegative); err != nil {
		return Account{}, fmt.Errorf("ledger: insert account head: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Account{}, fmt.Errorf("ledger: commit create account: %w", err)
	}
	return acc, nil
}

// GetAccount loads an account and its current balance head by ID.
func (s *Store) GetAccount(ctx context.Context, id uuid.UUID) (Account, AccountHead, error) {
	return s.getAccountWhere(ctx, "a.id = $1", id)
}

// GetAccountByIBAN loads an account and its current balance head by IBAN.
func (s *Store) GetAccountByIBAN(ctx context.Context, iban string) (Account, AccountHead, error) {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(iban), " ", ""))
	return s.getAccountWhere(ctx, "a.iban = $1", norm)
}

func (s *Store) getAccountWhere(ctx context.Context, where string, arg any) (Account, AccountHead, error) {
	var acc Account
	var head AccountHead
	err := s.pool.QueryRow(ctx, `
		SELECT a.id, a.iban, a.bic, a.holder_name, a.currency, a.kind, a.allow_negative, a.created_at,
		       h.account_id, h.last_seq, h.available_minor, h.held_minor, h.allow_negative, h.updated_at
		  FROM accounts a
		  JOIN account_heads h ON h.account_id = a.id
		 WHERE `+where, arg).Scan(
		&acc.ID, &acc.IBAN, &acc.BIC, &acc.HolderName, &acc.Currency, &acc.Kind, &acc.AllowNegative, &acc.CreatedAt,
		&head.AccountID, &head.LastSeq, &head.AvailableMinor, &head.HeldMinor, &head.AllowNegative, &head.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Account{}, AccountHead{}, ErrAccountNotFound
	}
	if err != nil {
		return Account{}, AccountHead{}, fmt.Errorf("ledger: get account: %w", err)
	}
	return acc, head, nil
}

// PostJournal validates and commits a balanced double-entry journal along with
// any outbox events in a single ACID transaction, retrying bounded optimistic
// concurrency conflicts on account_heads.
func (s *Store) PostJournal(ctx context.Context, in JournalInput) (Journal, error) {
	if err := validateJournalInput(in); err != nil {
		return Journal{}, err
	}

	var result Journal
	err := s.withRetry(ctx, func(ctx context.Context, tx pgx.Tx) error {
		j, err := postJournalTx(ctx, tx, in)
		if err != nil {
			return err
		}
		result = j
		return nil
	})
	if err != nil {
		return Journal{}, err
	}
	return result, nil
}

// RunInTx executes fn inside an ACID PostgreSQL transaction with automatic
// bounded retries on optimistic concurrency conflicts, serialization failures
// and deadlocks. Callers that combine ledger writes with domain tables (e.g.
// payments + idempotency completion) use RunInTx with CreateHoldTx.
func (s *Store) RunInTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return s.withRetry(ctx, fn)
}

// CreateHold reserves funds on the debtor's account by moving AmountMinor from
// the available bucket into the held bucket, recording the hold and emitting a
// FundsReserved outbox event atomically.
func (s *Store) CreateHold(ctx context.Context, p CreateHoldParams) (Hold, error) {
	var hold Hold
	err := s.withRetry(ctx, func(ctx context.Context, tx pgx.Tx) error {
		h, err := CreateHoldTx(ctx, tx, p)
		if err != nil {
			return err
		}
		hold = h
		return nil
	})
	if err != nil {
		return Hold{}, err
	}
	return hold, nil
}

// CreateHoldTx performs CreateHold inside an existing transaction started by RunInTx.
func CreateHoldTx(ctx context.Context, tx pgx.Tx, p CreateHoldParams) (Hold, error) {
	if p.PaymentID == uuid.Nil || p.AccountID == uuid.Nil || p.AmountMinor <= 0 {
		return Hold{}, fmt.Errorf("%w: payment_id, account_id and positive amount_minor are required", ErrInvalidInput)
	}
	if len(p.Payload) > 0 && !json.Valid(p.Payload) {
		return Hold{}, fmt.Errorf("%w: payload must be valid JSON", ErrInvalidInput)
	}
	desc := strings.TrimSpace(p.Description)
	if desc == "" {
		desc = "SEPA Instant liquidity reservation"
	}

	journal, err := postJournalTx(ctx, tx, JournalInput{
		Reference:   "hold:" + p.PaymentID.String(),
		Description: desc,
		Postings: []PostingInput{
			{AccountID: p.AccountID, AmountMinor: -p.AmountMinor, Bucket: BucketAvailable},
			{AccountID: p.AccountID, AmountMinor: p.AmountMinor, Bucket: BucketHeld},
		},
		Outbox: []OutboxEvent{{
			AggregateType: "payment",
			AggregateID:   p.PaymentID.String(),
			EventType:     "FundsReserved",
			Payload:       defaultJSON(p.Payload),
			TraceParent:   p.TraceParent,
		}},
	})
	if err != nil {
		if errors.Is(err, ErrDuplicateReference) {
			return Hold{}, fmt.Errorf("%w: %s", ErrDuplicateHold, p.PaymentID)
		}
		return Hold{}, err
	}

	var hold Hold
	holdID := uuid.New()
	err = tx.QueryRow(ctx, `
		INSERT INTO holds (id, payment_id, account_id, amount_minor, status, hold_journal_id)
		VALUES ($1, $2, $3, $4, 'active', $5)
		RETURNING id, payment_id, account_id, amount_minor, status, hold_journal_id, resolution_journal_id, created_at, resolved_at
	`, holdID, p.PaymentID, p.AccountID, p.AmountMinor, journal.ID).Scan(
		&hold.ID, &hold.PaymentID, &hold.AccountID, &hold.AmountMinor,
		&hold.Status, &hold.HoldJournalID, &hold.ResolutionJournalID,
		&hold.CreatedAt, &hold.ResolvedAt,
	)
	if err != nil {
		return Hold{}, mapWriteError("insert hold", err)
	}
	return hold, nil
}

// SettleHold finalises an active hold by debiting the debtor's held bucket and
// crediting the creditor's available bucket, emitting PaymentSettled atomically.
func (s *Store) SettleHold(ctx context.Context, p SettleHoldParams) (Hold, error) {
	if err := validateSettleHoldParams(p); err != nil {
		return Hold{}, err
	}
	var resolved Hold
	err := s.withRetry(ctx, func(ctx context.Context, tx pgx.Tx) error {
		h, err := SettleHoldTx(ctx, tx, p)
		if err != nil {
			return err
		}
		resolved = h
		return nil
	})
	if err != nil {
		return Hold{}, err
	}
	return resolved, nil
}

// SettleHoldTx is the transaction-scoped variant of SettleHold for callers
// that update domain tables (e.g. payments.status) in the same ACID transaction.
func SettleHoldTx(ctx context.Context, tx pgx.Tx, p SettleHoldParams) (Hold, error) {
	if err := validateSettleHoldParams(p); err != nil {
		return Hold{}, err
	}
	desc := strings.TrimSpace(p.Description)
	if desc == "" {
		desc = "SEPA Instant settlement"
	}
	return resolveHoldTx(ctx, tx, p.PaymentID, HoldStatusSettled, p.CreditorAccountID, "settle:", desc, "PaymentSettled", p.TraceParent, p.Payload)
}

func validateSettleHoldParams(p SettleHoldParams) error {
	if p.PaymentID == uuid.Nil || p.CreditorAccountID == uuid.Nil {
		return fmt.Errorf("%w: payment_id and creditor_account_id are required", ErrInvalidInput)
	}
	if len(p.Payload) > 0 && !json.Valid(p.Payload) {
		return fmt.Errorf("%w: payload must be valid JSON", ErrInvalidInput)
	}
	return nil
}

// ReleaseHold compensates an active hold (timeout or rejection) by moving funds
// back from held to available on the debtor account and emitting PaymentReverted.
func (s *Store) ReleaseHold(ctx context.Context, p ReleaseHoldParams) (Hold, error) {
	if err := validateReleaseHoldParams(p); err != nil {
		return Hold{}, err
	}
	var resolved Hold
	err := s.withRetry(ctx, func(ctx context.Context, tx pgx.Tx) error {
		h, err := ReleaseHoldTx(ctx, tx, p)
		if err != nil {
			return err
		}
		resolved = h
		return nil
	})
	if err != nil {
		return Hold{}, err
	}
	return resolved, nil
}

// ReleaseHoldTx is the transaction-scoped variant of ReleaseHold for callers
// that update domain tables (e.g. payments.status) in the same ACID transaction.
func ReleaseHoldTx(ctx context.Context, tx pgx.Tx, p ReleaseHoldParams) (Hold, error) {
	if err := validateReleaseHoldParams(p); err != nil {
		return Hold{}, err
	}
	desc := strings.TrimSpace(p.Description)
	if desc == "" {
		desc = "SEPA Instant hold release"
	}
	return resolveHoldTx(ctx, tx, p.PaymentID, HoldStatusReleased, uuid.Nil, "release:", desc, "PaymentReverted", p.TraceParent, p.Payload)
}

func validateReleaseHoldParams(p ReleaseHoldParams) error {
	if p.PaymentID == uuid.Nil {
		return fmt.Errorf("%w: payment_id is required", ErrInvalidInput)
	}
	if len(p.Payload) > 0 && !json.Valid(p.Payload) {
		return fmt.Errorf("%w: payload must be valid JSON", ErrInvalidInput)
	}
	return nil
}

func resolveHoldTx(
	ctx context.Context,
	tx pgx.Tx,
	paymentID uuid.UUID,
	targetStatus HoldStatus,
	creditorAccountID uuid.UUID,
	refPrefix, desc, eventType, traceParent string,
	payload json.RawMessage,
) (Hold, error) {
	var h Hold
	// Lock order is always holds -> sorted account_heads, which cannot
	// deadlock with PostJournal or CreateHold.
	err := tx.QueryRow(ctx, `
		SELECT id, payment_id, account_id, amount_minor, status, hold_journal_id, resolution_journal_id, created_at, resolved_at
		  FROM holds
		 WHERE payment_id = $1
		   FOR UPDATE
	`, paymentID).Scan(
		&h.ID, &h.PaymentID, &h.AccountID, &h.AmountMinor,
		&h.Status, &h.HoldJournalID, &h.ResolutionJournalID,
		&h.CreatedAt, &h.ResolvedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, fmt.Errorf("%w: %s", ErrHoldNotFound, paymentID)
	}
	if err != nil {
		return Hold{}, fmt.Errorf("ledger: load hold: %w", err)
	}
	if h.Status != HoldStatusActive {
		return Hold{}, fmt.Errorf("%w: status=%s", ErrHoldAlreadyResolved, h.Status)
	}

	creditAccount := creditorAccountID
	if targetStatus == HoldStatusReleased {
		creditAccount = h.AccountID
	}

	journal, err := postJournalTx(ctx, tx, JournalInput{
		Reference:   refPrefix + paymentID.String(),
		Description: desc,
		Postings: []PostingInput{
			{AccountID: h.AccountID, AmountMinor: -h.AmountMinor, Bucket: BucketHeld},
			{AccountID: creditAccount, AmountMinor: h.AmountMinor, Bucket: BucketAvailable},
		},
		Outbox: []OutboxEvent{{
			AggregateType: "payment",
			AggregateID:   paymentID.String(),
			EventType:     eventType,
			Payload:       defaultJSON(payload),
			TraceParent:   traceParent,
		}},
	})
	if err != nil {
		return Hold{}, err
	}

	var resolved Hold
	err = tx.QueryRow(ctx, `
		UPDATE holds
		   SET status = $2, resolution_journal_id = $3, resolved_at = now()
		 WHERE id = $1 AND status = 'active'
		RETURNING id, payment_id, account_id, amount_minor, status, hold_journal_id, resolution_journal_id, created_at, resolved_at
	`, h.ID, targetStatus, journal.ID).Scan(
		&resolved.ID, &resolved.PaymentID, &resolved.AccountID, &resolved.AmountMinor,
		&resolved.Status, &resolved.HoldJournalID, &resolved.ResolutionJournalID,
		&resolved.CreatedAt, &resolved.ResolvedAt,
	)
	if err != nil {
		return Hold{}, fmt.Errorf("ledger: update hold: %w", err)
	}
	return resolved, nil
}

// GetHold loads the hold associated with paymentID.
func (s *Store) GetHold(ctx context.Context, paymentID uuid.UUID) (Hold, error) {
	var h Hold
	err := s.pool.QueryRow(ctx, `
		SELECT id, payment_id, account_id, amount_minor, status, hold_journal_id, resolution_journal_id, created_at, resolved_at
		  FROM holds
		 WHERE payment_id = $1
	`, paymentID).Scan(
		&h.ID, &h.PaymentID, &h.AccountID, &h.AmountMinor,
		&h.Status, &h.HoldJournalID, &h.ResolutionJournalID,
		&h.CreatedAt, &h.ResolvedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Hold{}, fmt.Errorf("%w: %s", ErrHoldNotFound, paymentID)
	}
	if err != nil {
		return Hold{}, fmt.Errorf("ledger: get hold: %w", err)
	}
	return h, nil
}

// ListPostings returns the most recent postings for accountID (newest first).
func (s *Store) ListPostings(ctx context.Context, accountID uuid.UUID, limit, offset int) ([]Posting, error) {
	limit = clampLimit(limit)
	if offset < 0 {
		offset = 0
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id, journal_id, account_id, account_seq, amount_minor, bucket, created_at
		  FROM postings
		 WHERE account_id = $1
		 ORDER BY account_seq DESC
		 LIMIT $2 OFFSET $3
	`, accountID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("ledger: list postings: %w", err)
	}
	defer rows.Close()

	out := make([]Posting, 0)
	for rows.Next() {
		var p Posting
		if err := rows.Scan(&p.ID, &p.JournalID, &p.AccountID, &p.AccountSeq, &p.AmountMinor, &p.Bucket, &p.CreatedAt); err != nil {
			return nil, fmt.Errorf("ledger: scan posting: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListOutbox returns the oldest outbox events up to limit.
func (s *Store) ListOutbox(ctx context.Context, limit int) ([]OutboxEvent, error) {
	limit = clampLimit(limit)
	rows, err := s.pool.Query(ctx, `
		SELECT id, aggregate_type, aggregate_id, event_type, payload, COALESCE(trace_parent, ''), created_at
		  FROM outbox
		 ORDER BY created_at ASC, id ASC
		 LIMIT $1
	`, limit)
	if err != nil {
		return nil, fmt.Errorf("ledger: list outbox: %w", err)
	}
	defer rows.Close()

	out := make([]OutboxEvent, 0)
	for rows.Next() {
		var e OutboxEvent
		if err := rows.Scan(&e.ID, &e.AggregateType, &e.AggregateID, &e.EventType, &e.Payload, &e.TraceParent, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("ledger: scan outbox: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// VerifyInvariants audits the entire ledger in a single repeatable-read
// snapshot: global zero sum, per-journal balance, account_heads vs postings,
// liquidity constraints and active holds vs held_minor.
func (s *Store) VerifyInvariants(ctx context.Context) (InvariantReport, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return InvariantReport{}, fmt.Errorf("ledger: begin verify: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	return VerifyInvariantsTx(ctx, tx)
}

// VerifyInvariantsTx runs the ledger invariant audit inside an existing
// transaction (e.g. a caller-owned REPEATABLE READ snapshot).
func VerifyInvariantsTx(ctx context.Context, tx pgx.Tx) (InvariantReport, error) {
	var r InvariantReport
	if err := tx.QueryRow(ctx, `
		SELECT
			(SELECT COALESCE(SUM(amount_minor), 0) FROM postings),
			(SELECT COUNT(*) FROM (
				SELECT j.id
				  FROM journals j
				  LEFT JOIN postings p ON p.journal_id = j.id
				 GROUP BY j.id
				HAVING COUNT(p.id) < 2 OR COALESCE(SUM(p.amount_minor), 0) <> 0
			) bad),
			(SELECT COUNT(*)
			   FROM account_heads h
			   LEFT JOIN (
				SELECT account_id,
				       COUNT(*) AS cnt,
				       COALESCE(MAX(account_seq), 0) AS max_seq,
				       COALESCE(SUM(amount_minor) FILTER (WHERE bucket = 'available'), 0) AS avail,
				       COALESCE(SUM(amount_minor) FILTER (WHERE bucket = 'held'), 0) AS held
				  FROM postings
				 GROUP BY account_id
			   ) p ON p.account_id = h.account_id
			  WHERE h.last_seq <> COALESCE(p.max_seq, 0)
			     OR h.last_seq <> COALESCE(p.cnt, 0)
			     OR h.available_minor <> COALESCE(p.avail, 0)
			     OR h.held_minor <> COALESCE(p.held, 0)),
			(SELECT COUNT(*)
			   FROM account_heads
			  WHERE (NOT allow_negative AND available_minor < 0) OR held_minor < 0),
			(SELECT COUNT(*)
			   FROM account_heads h
			   LEFT JOIN (
				SELECT account_id, COALESCE(SUM(amount_minor), 0) AS active_sum
				  FROM holds
				 WHERE status = 'active'
				 GROUP BY account_id
			   ) ah ON ah.account_id = h.account_id
			  WHERE h.held_minor <> COALESCE(ah.active_sum, 0))
	`).Scan(
		&r.TotalPostingsSum,
		&r.UnbalancedJournals,
		&r.MismatchedAccountHeads,
		&r.NegativeAccounts,
		&r.MismatchedActiveHolds,
	); err != nil {
		return InvariantReport{}, fmt.Errorf("ledger: verify invariants: %w", err)
	}
	return r, nil
}

// ------------------------------------------------------------------ internals

var errRetryableConflict = errors.New("retryable optimistic concurrency conflict")

func (s *Store) withRetry(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return retryLoop(ctx, s.maxRetries, baseRetryDelay, func(ctx context.Context) error {
		return s.runOnce(ctx, fn)
	})
}

func retryLoop(ctx context.Context, maxRetries int, baseDelay time.Duration, fn func(context.Context) error) error {
	for attempt := range maxRetries {
		err := fn(ctx)
		if err == nil {
			return nil
		}
		if !isRetryable(err) {
			return err
		}
		if attempt == maxRetries-1 {
			break
		}
		maxWait := baseDelay * time.Duration(attempt+1)
		// Full jitter in [maxWait/2, maxWait] to break lockstep retries on hot accounts.
		jitter := maxWait/2 + time.Duration(rand.Int64N(int64(maxWait/2)+1)) //nolint:gosec // backoff jitter is not security-sensitive
		timer := time.NewTimer(jitter)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ErrConcurrencyConflict
}

func (s *Store) runOnce(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("ledger: begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return mapWriteError("commit tx", err)
	}
	return nil
}

func validateJournalInput(in JournalInput) error {
	if strings.TrimSpace(in.Reference) == "" {
		return fmt.Errorf("%w: reference is required", ErrInvalidInput)
	}
	if len(in.Postings) < 2 {
		return fmt.Errorf("%w: a journal needs at least 2 postings", ErrInvalidInput)
	}
	var sum int64
	for _, p := range in.Postings {
		if p.AccountID == uuid.Nil || p.AmountMinor == 0 || !p.Bucket.Valid() {
			return fmt.Errorf("%w: posting requires account_id, non-zero amount_minor and valid bucket", ErrInvalidInput)
		}
		var ok bool
		sum, ok = checkedAdd(sum, p.AmountMinor)
		if !ok {
			return fmt.Errorf("%w: journal sum overflows int64", ErrInvalidInput)
		}
	}
	if sum != 0 {
		return fmt.Errorf("%w: sum=%d", ErrUnbalancedJournal, sum)
	}
	for _, ev := range in.Outbox {
		if strings.TrimSpace(ev.AggregateType) == "" || strings.TrimSpace(ev.AggregateID) == "" || strings.TrimSpace(ev.EventType) == "" {
			return fmt.Errorf("%w: outbox event requires aggregate_type, aggregate_id and event_type", ErrInvalidInput)
		}
		if len(ev.Payload) > 0 && !json.Valid(ev.Payload) {
			return fmt.Errorf("%w: outbox payload must be valid JSON", ErrInvalidInput)
		}
	}
	return nil
}

func checkedAdd(a, b int64) (int64, bool) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, false
	}
	return a + b, true
}

func clampLimit(limit int) int {
	switch {
	case limit <= 0:
		return 50
	case limit > 500:
		return 500
	default:
		return limit
	}
}

type accountDelta struct {
	head     AccountHead
	newSeq   int64
	newAvail int64
	newHeld  int64
}

func postJournalTx(ctx context.Context, tx pgx.Tx, in JournalInput) (Journal, error) {
	// Collect distinct account IDs in deterministic sorted order to prevent deadlocks.
	accountIDs := uniqueSortedAccountIDs(in.Postings)

	heads, err := loadAccountHeadsTx(ctx, tx, accountIDs)
	if err != nil {
		return Journal{}, err
	}
	if len(heads) != len(accountIDs) {
		return Journal{}, ErrAccountNotFound
	}

	// Compute monotonic account_seq and projected balances per account.
	deltas := make(map[uuid.UUID]*accountDelta, len(accountIDs))
	for _, id := range accountIDs {
		h := heads[id]
		deltas[id] = &accountDelta{
			head:     h,
			newSeq:   h.LastSeq,
			newAvail: h.AvailableMinor,
			newHeld:  h.HeldMinor,
		}
	}

	seqs := make([]int64, len(in.Postings))
	for i, p := range in.Postings {
		d := deltas[p.AccountID]
		d.newSeq++
		seqs[i] = d.newSeq
		var ok bool
		if p.Bucket == BucketAvailable {
			d.newAvail, ok = checkedAdd(d.newAvail, p.AmountMinor)
		} else {
			d.newHeld, ok = checkedAdd(d.newHeld, p.AmountMinor)
		}
		if !ok {
			return Journal{}, fmt.Errorf("%w: balance overflows int64", ErrInvalidInput)
		}
	}

	for _, id := range accountIDs {
		d := deltas[id]
		if !d.head.AllowNegative && d.newAvail < 0 {
			return Journal{}, fmt.Errorf("%w: account=%s available=%d", ErrInsufficientFunds, id, d.head.AvailableMinor)
		}
		if d.newHeld < 0 {
			return Journal{}, fmt.Errorf("%w: account=%s held=%d", ErrInsufficientFunds, id, d.head.HeldMinor)
		}
	}

	// Claim the next account_seq on account_heads first (sorted by account_id
	// to prevent deadlocks). Under contention the losing transaction gets 0 rows
	// affected before writing any journal/posting rows, avoiding wasted WAL.
	for _, id := range accountIDs {
		d := deltas[id]
		tag, err := tx.Exec(ctx, `
			UPDATE account_heads
			   SET last_seq = $2, available_minor = $3, held_minor = $4, updated_at = now()
			 WHERE account_id = $1 AND last_seq = $5
		`, id, d.newSeq, d.newAvail, d.newHeld, d.head.LastSeq)
		if err != nil {
			return Journal{}, mapWriteError("update account head", err)
		}
		if tag.RowsAffected() != 1 {
			return Journal{}, errRetryableConflict
		}
	}

	journalID := uuid.New()
	var j Journal
	err = tx.QueryRow(ctx, `
		INSERT INTO journals (id, reference, description)
		VALUES ($1, $2, $3)
		RETURNING id, reference, description, created_at
	`, journalID, strings.TrimSpace(in.Reference), strings.TrimSpace(in.Description)).Scan(
		&j.ID, &j.Reference, &j.Description, &j.CreatedAt,
	)
	if err != nil {
		return Journal{}, mapWriteError("insert journal", err)
	}

	j.Postings = make([]Posting, 0, len(in.Postings))
	for i, p := range in.Postings {
		var row Posting
		err := tx.QueryRow(ctx, `
			INSERT INTO postings (journal_id, account_id, account_seq, amount_minor, bucket)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING id, journal_id, account_id, account_seq, amount_minor, bucket, created_at
		`, j.ID, p.AccountID, seqs[i], p.AmountMinor, p.Bucket).Scan(
			&row.ID, &row.JournalID, &row.AccountID, &row.AccountSeq,
			&row.AmountMinor, &row.Bucket, &row.CreatedAt,
		)
		if err != nil {
			return Journal{}, mapWriteError("insert posting", err)
		}
		j.Postings = append(j.Postings, row)
	}

	for _, ev := range in.Outbox {
		if err := insertOutboxTx(ctx, tx, ev); err != nil {
			return Journal{}, err
		}
	}
	return j, nil
}

func loadAccountHeadsTx(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) (map[uuid.UUID]AccountHead, error) {
	rows, err := tx.Query(ctx, `
		SELECT account_id, last_seq, available_minor, held_minor, allow_negative, updated_at
		  FROM account_heads
		 WHERE account_id = ANY($1)
	`, ids)
	if err != nil {
		return nil, fmt.Errorf("ledger: load account heads: %w", err)
	}
	defer rows.Close()

	heads := make(map[uuid.UUID]AccountHead, len(ids))
	for rows.Next() {
		var h AccountHead
		if err := rows.Scan(&h.AccountID, &h.LastSeq, &h.AvailableMinor, &h.HeldMinor, &h.AllowNegative, &h.UpdatedAt); err != nil {
			return nil, fmt.Errorf("ledger: scan account head: %w", err)
		}
		heads[h.AccountID] = h
	}
	return heads, rows.Err()
}

// InsertOutboxTx inserts an outbox event within an existing PostgreSQL transaction.
func InsertOutboxTx(ctx context.Context, tx pgx.Tx, ev OutboxEvent) error {
	if strings.TrimSpace(ev.AggregateType) == "" || strings.TrimSpace(ev.AggregateID) == "" || strings.TrimSpace(ev.EventType) == "" {
		return fmt.Errorf("%w: outbox aggregate_type, aggregate_id and event_type are required", ErrInvalidInput)
	}
	if len(ev.Payload) > 0 && !json.Valid(ev.Payload) {
		return fmt.Errorf("%w: outbox payload must be valid JSON", ErrInvalidInput)
	}
	return insertOutboxTx(ctx, tx, ev)
}

func insertOutboxTx(ctx context.Context, tx pgx.Tx, ev OutboxEvent) error {
	id := ev.ID
	if id == uuid.Nil {
		id = uuid.New()
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO outbox (id, aggregate_type, aggregate_id, event_type, payload, trace_parent)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''))
	`, id, ev.AggregateType, ev.AggregateID, ev.EventType, defaultJSON(ev.Payload), ev.TraceParent)
	if err != nil {
		return fmt.Errorf("ledger: insert outbox: %w", err)
	}
	return nil
}

func uniqueSortedAccountIDs(postings []PostingInput) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(postings))
	for _, p := range postings {
		ids = append(ids, p.AccountID)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(ids)
}

func defaultJSON(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("{}")
	}
	return raw
}

func isRetryable(err error) bool {
	return errors.Is(err, errRetryableConflict) || isRetryablePG(err)
}

func isRetryablePG(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == pgErrSerializationFailure || pgErr.Code == pgErrDeadlockDetected
}

func mapWriteError(op string, err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == pgErrSerializationFailure || pgErr.Code == pgErrDeadlockDetected:
			return errRetryableConflict
		case pgErr.Code == pgErrUniqueViolation && pgErr.ConstraintName == constraintAccountSeq:
			return errRetryableConflict
		case pgErr.Code == pgErrUniqueViolation && pgErr.ConstraintName == constraintAccountsIBAN:
			return fmt.Errorf("%w: %s", ErrDuplicateIBAN, pgErr.Detail)
		case pgErr.Code == pgErrUniqueViolation && pgErr.ConstraintName == constraintJournalsReference:
			return fmt.Errorf("%w: %s", ErrDuplicateReference, pgErr.Detail)
		case pgErr.Code == pgErrUniqueViolation && pgErr.ConstraintName == constraintHoldsPaymentID:
			return fmt.Errorf("%w: %s", ErrDuplicateHold, pgErr.Detail)
		case pgErr.Code == pgErrCheckViolation && pgErr.ConstraintName == constraintLiquidity:
			return fmt.Errorf("%w: %s", ErrInsufficientFunds, pgErr.Detail)
		}
	}
	return fmt.Errorf("ledger: %s: %w", op, err)
}
