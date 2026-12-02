// Package payments orchestrates payment initiation, SCT Inst validation,
// idempotency enforcement and atomic liquidity reservation in the ledger.
package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
	"github.com/jaisato/euroclear-instant/services/payments/internal/sanctions"
)

// Sentinel errors returned by Service.
var (
	ErrValidation           = errors.New("payments: validation error")
	ErrPaymentNotFound      = errors.New("payments: payment not found")
	ErrInvalidTransition    = errors.New("payments: invalid status transition")
	ErrSanctionsBlocked     = errors.New("payments: blocked by EU sanctions pre-screening")
	ErrSanctionsUnavailable = errors.New("payments: sanctions directory unavailable")
)

// Status represents the lifecycle state of a SEPA Instant payment.
type Status string

// Payment lifecycle states.
const (
	StatusReserved  Status = "reserved"
	StatusSettled   Status = "settled"
	StatusReverted  Status = "reverted"
	StatusUncertain Status = "uncertain"
)

// CreateRequest is the JSON body accepted by POST /v1/payments.
type CreateRequest struct {
	DebtorAccountID uuid.UUID `json:"debtor_account_id"`
	CreditorIBAN    string    `json:"creditor_iban"`
	CreditorBIC     string    `json:"creditor_bic"`
	CreditorName    string    `json:"creditor_name"`
	AmountMinor     int64     `json:"amount_minor"`
	Currency        string    `json:"currency"`
	EndToEndID      string    `json:"end_to_end_id"`
	RemittanceInfo  string    `json:"remittance_info,omitempty"`
}

// Payment is the canonical representation returned by POST/GET /v1/payments.
type Payment struct {
	ID              uuid.UUID `json:"id"`
	EndToEndID      string    `json:"end_to_end_id"`
	UETR            uuid.UUID `json:"uetr"`
	DebtorAccountID uuid.UUID `json:"debtor_account_id"`
	CreditorIBAN    string    `json:"creditor_iban"`
	CreditorBIC     string    `json:"creditor_bic"`
	CreditorName    string    `json:"creditor_name"`
	AmountMinor     int64     `json:"amount_minor"`
	Currency        string    `json:"currency"`
	RemittanceInfo  string    `json:"remittance_info,omitempty"`
	Status          Status    `json:"status"`
	HoldID          uuid.UUID `json:"hold_id"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// AccountLedgerView is returned by GET /v1/accounts/{id}/ledger.
type AccountLedgerView struct {
	Account  AccountView  `json:"account"`
	Balance  BalanceView  `json:"balance"`
	Postings []PostingDTO `json:"postings"`
}

// AccountView serialises account metadata.
type AccountView struct {
	ID            uuid.UUID          `json:"id"`
	IBAN          string             `json:"iban"`
	BIC           string             `json:"bic"`
	HolderName    string             `json:"holder_name"`
	Currency      string             `json:"currency"`
	Kind          ledger.AccountKind `json:"kind"`
	AllowNegative bool               `json:"allow_negative"`
	CreatedAt     time.Time          `json:"created_at"`
}

// BalanceView serialises the verifiable account head.
type BalanceView struct {
	LastSeq        int64     `json:"last_seq"`
	AvailableMinor int64     `json:"available_minor"`
	HeldMinor      int64     `json:"held_minor"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// PostingDTO serialises an immutable ledger posting.
type PostingDTO struct {
	ID          int64         `json:"id"`
	JournalID   uuid.UUID     `json:"journal_id"`
	AccountSeq  int64         `json:"account_seq"`
	AmountMinor int64         `json:"amount_minor"`
	Bucket      ledger.Bucket `json:"bucket"`
	CreatedAt   time.Time     `json:"created_at"`
}

// InitiateResult carries the raw JSON response, replay metadata, and the
// newly created payment + debtor snapshot (populated on non-replay creation).
type InitiateResult struct {
	StatusCode int
	Body       json.RawMessage
	Replay     bool
	Payment    *Payment
	Debtor     *ledger.Account
}

// Service coordinates payment validation, idempotency, sanctions checks and ledger holds.
type Service struct {
	pool      *pgxpool.Pool
	ledger    *ledger.Store
	idem      *idempotency.Store
	rules     iso20022.Rules
	sanctions sanctions.Checker
}

// NewService constructs a Service backed by pool.
func NewService(pool *pgxpool.Pool, ledgerStore *ledger.Store, idemStore *idempotency.Store, rules iso20022.Rules) *Service {
	return &Service{
		pool:   pool,
		ledger: ledgerStore,
		idem:   idemStore,
		rules:  rules,
	}
}

// WithSanctions attaches an optional pre-screened sanctions directory checker
// invoked on debtor and creditor IBANs before liquidity is reserved.
func (s *Service) WithSanctions(checker sanctions.Checker) *Service {
	s.sanctions = checker
	return s
}

// CreateAccount validates IBAN/BIC and creates a EUR ledger account.
func (s *Service) CreateAccount(ctx context.Context, p ledger.CreateAccountParams) (ledger.Account, error) {
	if err := iso20022.ValidateIBAN(p.IBAN); err != nil {
		return ledger.Account{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if err := iso20022.ValidateBIC(p.BIC); err != nil {
		return ledger.Account{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if strings.TrimSpace(p.HolderName) == "" || utf8.RuneCountInString(p.HolderName) > 140 {
		return ledger.Account{}, fmt.Errorf("%w: holder_name must be 1..140 characters", ErrValidation)
	}
	p.IBAN = iso20022.NormalizeIBAN(p.IBAN)
	p.BIC = strings.ToUpper(strings.TrimSpace(p.BIC))
	return s.ledger.CreateAccount(ctx, p)
}

// Initiate validates a SEPA Instant payment request, enforces idempotency on
// (Idempotency-Key, EndToEndId), reserves funds on the debtor account and
// records the payment + outbox event + idempotency completion atomically.
func (s *Service) Initiate(ctx context.Context, idempotencyKey, traceParent string, req CreateRequest) (InitiateResult, error) {
	key := strings.TrimSpace(idempotencyKey)
	if key == "" || len(key) > 128 {
		return InitiateResult{}, fmt.Errorf("%w: Idempotency-Key header (1..128 chars) is required", ErrValidation)
	}

	norm, err := s.normalizeAndValidate(req)
	if err != nil {
		return InitiateResult{}, err
	}

	// Verify debtor exists and is not paying itself before claiming idempotency.
	debtor, _, err := s.ledger.GetAccount(ctx, norm.DebtorAccountID)
	if err != nil {
		return InitiateResult{}, err
	}
	if debtor.IBAN == norm.CreditorIBAN {
		return InitiateResult{}, fmt.Errorf("%w: debtor and creditor IBAN must differ", ErrValidation)
	}

	if err := s.checkSanctions(ctx, debtor.IBAN, norm.CreditorIBAN); err != nil {
		return InitiateResult{}, err
	}

	canonical, err := json.Marshal(norm)
	if err != nil {
		return InitiateResult{}, fmt.Errorf("payments: hash request: %w", err)
	}
	scope := "payment:" + norm.DebtorAccountID.String()
	claim, err := s.idem.Claim(ctx, idempotency.ClaimParams{
		Scope:       scope,
		Key:         key,
		EndToEndID:  norm.EndToEndID,
		RequestHash: idempotency.HashRequest(canonical),
	})
	if err != nil {
		return InitiateResult{}, err
	}
	if claim.Replay {
		return InitiateResult{
			StatusCode: claim.StatusCode,
			Body:       claim.ResponseBody,
			Replay:     true,
		}, nil
	}

	var (
		respBody   json.RawMessage
		createdPay Payment
	)
	err = s.ledger.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		paymentID := uuid.New()
		uetr := uuid.New()

		eventPayload, err := json.Marshal(map[string]any{
			"payment_id":        paymentID,
			"uetr":              uetr,
			"end_to_end_id":     norm.EndToEndID,
			"debtor_account_id": norm.DebtorAccountID,
			"creditor_iban":     norm.CreditorIBAN,
			"creditor_bic":      norm.CreditorBIC,
			"amount_minor":      norm.AmountMinor,
			"currency":          iso20022.CurrencyEUR,
		})
		if err != nil {
			return fmt.Errorf("payments: marshal event: %w", err)
		}

		hold, err := ledger.CreateHoldTx(ctx, tx, ledger.CreateHoldParams{
			PaymentID:   paymentID,
			AccountID:   norm.DebtorAccountID,
			AmountMinor: norm.AmountMinor,
			Description: "SEPA Instant hold " + norm.EndToEndID,
			TraceParent: traceParent,
			Payload:     eventPayload,
		})
		if err != nil {
			return err
		}

		var pay Payment
		err = tx.QueryRow(ctx, `
			INSERT INTO payments (
				id, end_to_end_id, uetr, debtor_account_id,
				creditor_iban, creditor_bic, creditor_name,
				amount_minor, currency, remittance_info, status, hold_id
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'EUR', $9, 'reserved', $10)
			RETURNING id, end_to_end_id, uetr, debtor_account_id,
			          creditor_iban, creditor_bic, creditor_name,
			          amount_minor, currency, remittance_info, status, hold_id,
			          created_at, updated_at
		`, paymentID, norm.EndToEndID, uetr, norm.DebtorAccountID,
			norm.CreditorIBAN, norm.CreditorBIC, norm.CreditorName,
			norm.AmountMinor, norm.RemittanceInfo, hold.ID).Scan(
			&pay.ID, &pay.EndToEndID, &pay.UETR, &pay.DebtorAccountID,
			&pay.CreditorIBAN, &pay.CreditorBIC, &pay.CreditorName,
			&pay.AmountMinor, &pay.Currency, &pay.RemittanceInfo, &pay.Status, &pay.HoldID,
			&pay.CreatedAt, &pay.UpdatedAt,
		)
		if err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "payments_debtor_account_id_end_to_end_id_key" {
				return fmt.Errorf("%w: %s", idempotency.ErrDuplicateEndToEndID, norm.EndToEndID)
			}
			return fmt.Errorf("payments: insert payment: %w", err)
		}

		body, err := json.Marshal(pay)
		if err != nil {
			return fmt.Errorf("payments: marshal response: %w", err)
		}
		if err := idempotency.CompleteTx(ctx, tx, scope, key, 201, body, &pay.ID); err != nil {
			return err
		}
		respBody = body
		createdPay = pay
		return nil
	})
	if err != nil {
		// Release the incomplete idempotency reservation so a corrected retry can proceed.
		_ = s.idem.Abort(context.WithoutCancel(ctx), scope, key)
		return InitiateResult{}, err
	}

	debtorCopy := debtor
	return InitiateResult{
		StatusCode: 201,
		Body:       respBody,
		Replay:     false,
		Payment:    &createdPay,
		Debtor:     &debtorCopy,
	}, nil
}

// EnsureSettlementAccount returns the ID of the SEPA Instant omnibus settlement
// account (creating a default allow-negative settlement account when absent).
func (s *Service) EnsureSettlementAccount(ctx context.Context) (uuid.UUID, error) {
	lookup := func() (uuid.UUID, error) {
		var id uuid.UUID
		err := s.pool.QueryRow(ctx, `
			SELECT id FROM accounts WHERE kind = 'settlement' ORDER BY created_at ASC LIMIT 1
		`).Scan(&id)
		return id, err
	}
	id, err := lookup()
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("payments: lookup settlement account: %w", err)
	}
	acc, err := s.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN:          "ES9121000418450200051332",
		BIC:           "CAIXESBBXXX",
		HolderName:    "EuroClear Instant Settlement Omnibus",
		Kind:          ledger.AccountKindSettlement,
		AllowNegative: true,
	})
	if err != nil {
		if errors.Is(err, ledger.ErrDuplicateIBAN) {
			if existingID, lookupErr := lookup(); lookupErr == nil {
				return existingID, nil
			}
		}
		return uuid.Nil, fmt.Errorf("payments: create settlement account: %w", err)
	}
	return acc.ID, nil
}

// GetPayment loads a single payment by ID.
func (s *Service) GetPayment(ctx context.Context, id uuid.UUID) (Payment, error) {
	var pay Payment
	err := s.pool.QueryRow(ctx, `
		SELECT id, end_to_end_id, uetr, debtor_account_id,
		       creditor_iban, creditor_bic, creditor_name,
		       amount_minor, currency, remittance_info, status, hold_id,
		       created_at, updated_at
		  FROM payments
		 WHERE id = $1
	`, id).Scan(
		&pay.ID, &pay.EndToEndID, &pay.UETR, &pay.DebtorAccountID,
		&pay.CreditorIBAN, &pay.CreditorBIC, &pay.CreditorName,
		&pay.AmountMinor, &pay.Currency, &pay.RemittanceInfo, &pay.Status, &pay.HoldID,
		&pay.CreatedAt, &pay.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, ErrPaymentNotFound
	}
	if err != nil {
		return Payment{}, fmt.Errorf("payments: get payment: %w", err)
	}
	return pay, nil
}

// SettlePayment atomically settles the active ledger hold into settlementAccountID
// and marks the payment StatusSettled. Calling SettlePayment on an already-settled
// payment is idempotent; settling a reverted payment returns ErrInvalidTransition.
func (s *Service) SettlePayment(ctx context.Context, paymentID, settlementAccountID uuid.UUID, reason, traceParent string) (Payment, error) {
	if paymentID == uuid.Nil || settlementAccountID == uuid.Nil {
		return Payment{}, fmt.Errorf("%w: payment_id and settlement_account_id are required", ErrValidation)
	}
	var (
		updated      Payment
		transitioned bool
	)
	err := s.ledger.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		pay, err := lockPaymentTx(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		switch pay.Status {
		case StatusSettled:
			updated = pay
			return nil
		case StatusReserved, StatusUncertain:
			// Allowed transitions to settled.
		default:
			return fmt.Errorf("%w: cannot settle payment %s in status %s", ErrInvalidTransition, paymentID, pay.Status)
		}

		payload, err := json.Marshal(map[string]any{
			"payment_id":            pay.ID,
			"uetr":                  pay.UETR,
			"end_to_end_id":         pay.EndToEndID,
			"debtor_account_id":     pay.DebtorAccountID,
			"settlement_account_id": settlementAccountID,
			"creditor_iban":         pay.CreditorIBAN,
			"amount_minor":          pay.AmountMinor,
			"currency":              pay.Currency,
			"reason":                reason,
		})
		if err != nil {
			return fmt.Errorf("payments: marshal settled event: %w", err)
		}

		if _, err := ledger.SettleHoldTx(ctx, tx, ledger.SettleHoldParams{
			PaymentID:         paymentID,
			CreditorAccountID: settlementAccountID,
			Description:       "SEPA Instant settle " + pay.EndToEndID,
			TraceParent:       traceParent,
			Payload:           payload,
		}); err != nil {
			return err
		}

		updated, err = updatePaymentStatusTx(ctx, tx, paymentID, StatusSettled)
		if err == nil {
			transitioned = true
		}
		return err
	})
	if err != nil {
		return Payment{}, err
	}
	if transitioned {
		telemetry.RecordPaymentOutcome(ctx, string(updated.Status), time.Since(updated.CreatedAt))
	}
	return updated, nil
}

// RevertPayment atomically releases the active ledger hold back to debtor available
// liquidity and marks the payment StatusReverted. Idempotent when already reverted;
// returns ErrInvalidTransition if the payment is already irrevocably settled.
func (s *Service) RevertPayment(ctx context.Context, paymentID uuid.UUID, reason, traceParent string) (Payment, error) {
	if paymentID == uuid.Nil {
		return Payment{}, fmt.Errorf("%w: payment_id is required", ErrValidation)
	}
	var (
		updated      Payment
		transitioned bool
	)
	err := s.ledger.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		pay, err := lockPaymentTx(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		switch pay.Status {
		case StatusReverted:
			updated = pay
			return nil
		case StatusReserved, StatusUncertain:
			// Allowed transitions to reverted.
		default:
			return fmt.Errorf("%w: cannot revert payment %s in status %s", ErrInvalidTransition, paymentID, pay.Status)
		}

		payload, err := json.Marshal(map[string]any{
			"payment_id":        pay.ID,
			"uetr":              pay.UETR,
			"end_to_end_id":     pay.EndToEndID,
			"debtor_account_id": pay.DebtorAccountID,
			"amount_minor":      pay.AmountMinor,
			"currency":          pay.Currency,
			"reason":            reason,
		})
		if err != nil {
			return fmt.Errorf("payments: marshal reverted event: %w", err)
		}

		if _, err := ledger.ReleaseHoldTx(ctx, tx, ledger.ReleaseHoldParams{
			PaymentID:   paymentID,
			Description: "SEPA Instant revert " + pay.EndToEndID,
			TraceParent: traceParent,
			Payload:     payload,
		}); err != nil {
			return err
		}

		updated, err = updatePaymentStatusTx(ctx, tx, paymentID, StatusReverted)
		if err == nil {
			transitioned = true
		}
		return err
	})
	if err != nil {
		return Payment{}, err
	}
	if transitioned {
		telemetry.RecordPaymentOutcome(ctx, string(updated.Status), time.Since(updated.CreatedAt))
	}
	return updated, nil
}

// MarkUncertain records StatusUncertain and emits PaymentUncertain while
// keeping the debtor liquidity hold active pending pacs.028 inquiry resolution.
// Idempotent when already uncertain; rejects downgrading settled/reverted payments.
func (s *Service) MarkUncertain(ctx context.Context, paymentID uuid.UUID, reason, traceParent string) (Payment, error) {
	if paymentID == uuid.Nil {
		return Payment{}, fmt.Errorf("%w: payment_id is required", ErrValidation)
	}
	var (
		updated      Payment
		transitioned bool
	)
	err := s.ledger.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		pay, err := lockPaymentTx(ctx, tx, paymentID)
		if err != nil {
			return err
		}
		switch pay.Status {
		case StatusUncertain:
			updated = pay
			return nil
		case StatusReserved:
			// Allowed transition to uncertain.
		default:
			return fmt.Errorf("%w: cannot mark payment %s in status %s uncertain", ErrInvalidTransition, paymentID, pay.Status)
		}

		payload, err := json.Marshal(map[string]any{
			"payment_id":        pay.ID,
			"uetr":              pay.UETR,
			"end_to_end_id":     pay.EndToEndID,
			"debtor_account_id": pay.DebtorAccountID,
			"amount_minor":      pay.AmountMinor,
			"currency":          pay.Currency,
			"reason":            reason,
		})
		if err != nil {
			return fmt.Errorf("payments: marshal uncertain event: %w", err)
		}

		if err := ledger.InsertOutboxTx(ctx, tx, ledger.OutboxEvent{
			AggregateType: "payment",
			AggregateID:   pay.ID.String(),
			EventType:     "PaymentUncertain",
			Payload:       payload,
			TraceParent:   traceParent,
		}); err != nil {
			return err
		}

		updated, err = updatePaymentStatusTx(ctx, tx, paymentID, StatusUncertain)
		if err == nil {
			transitioned = true
		}
		return err
	})
	if err != nil {
		return Payment{}, err
	}
	if transitioned {
		telemetry.RecordPaymentOutcome(ctx, string(updated.Status), -1)
	}
	return updated, nil
}

func lockPaymentTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Payment, error) {
	var pay Payment
	err := tx.QueryRow(ctx, `
		SELECT id, end_to_end_id, uetr, debtor_account_id,
		       creditor_iban, creditor_bic, creditor_name,
		       amount_minor, currency, remittance_info, status, hold_id,
		       created_at, updated_at
		  FROM payments
		 WHERE id = $1
		   FOR UPDATE
	`, id).Scan(
		&pay.ID, &pay.EndToEndID, &pay.UETR, &pay.DebtorAccountID,
		&pay.CreditorIBAN, &pay.CreditorBIC, &pay.CreditorName,
		&pay.AmountMinor, &pay.Currency, &pay.RemittanceInfo, &pay.Status, &pay.HoldID,
		&pay.CreatedAt, &pay.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Payment{}, ErrPaymentNotFound
	}
	if err != nil {
		return Payment{}, fmt.Errorf("payments: lock payment: %w", err)
	}
	return pay, nil
}

func updatePaymentStatusTx(ctx context.Context, tx pgx.Tx, id uuid.UUID, status Status) (Payment, error) {
	var pay Payment
	err := tx.QueryRow(ctx, `
		UPDATE payments
		   SET status = $2, updated_at = now()
		 WHERE id = $1
		RETURNING id, end_to_end_id, uetr, debtor_account_id,
		          creditor_iban, creditor_bic, creditor_name,
		          amount_minor, currency, remittance_info, status, hold_id,
		          created_at, updated_at
	`, id, status).Scan(
		&pay.ID, &pay.EndToEndID, &pay.UETR, &pay.DebtorAccountID,
		&pay.CreditorIBAN, &pay.CreditorBIC, &pay.CreditorName,
		&pay.AmountMinor, &pay.Currency, &pay.RemittanceInfo, &pay.Status, &pay.HoldID,
		&pay.CreatedAt, &pay.UpdatedAt,
	)
	if err != nil {
		return Payment{}, fmt.Errorf("payments: update payment status: %w", err)
	}
	return pay, nil
}

// GetAccountLedger returns the account, its current head balance and paginated postings.
func (s *Service) GetAccountLedger(ctx context.Context, accountID uuid.UUID, limit, offset int) (AccountLedgerView, error) {
	acc, head, err := s.ledger.GetAccount(ctx, accountID)
	if err != nil {
		return AccountLedgerView{}, err
	}
	postings, err := s.ledger.ListPostings(ctx, accountID, limit, offset)
	if err != nil {
		return AccountLedgerView{}, err
	}
	dtos := make([]PostingDTO, len(postings))
	for i, p := range postings {
		dtos[i] = PostingDTO{
			ID:          p.ID,
			JournalID:   p.JournalID,
			AccountSeq:  p.AccountSeq,
			AmountMinor: p.AmountMinor,
			Bucket:      p.Bucket,
			CreatedAt:   p.CreatedAt,
		}
	}
	return AccountLedgerView{
		Account: AccountView{
			ID:            acc.ID,
			IBAN:          acc.IBAN,
			BIC:           acc.BIC,
			HolderName:    acc.HolderName,
			Currency:      acc.Currency,
			Kind:          acc.Kind,
			AllowNegative: acc.AllowNegative,
			CreatedAt:     acc.CreatedAt,
		},
		Balance: BalanceView{
			LastSeq:        head.LastSeq,
			AvailableMinor: head.AvailableMinor,
			HeldMinor:      head.HeldMinor,
			UpdatedAt:      head.UpdatedAt,
		},
		Postings: dtos,
	}, nil
}

func (s *Service) normalizeAndValidate(req CreateRequest) (CreateRequest, error) {
	if req.DebtorAccountID == uuid.Nil {
		return CreateRequest{}, fmt.Errorf("%w: debtor_account_id is required", ErrValidation)
	}
	norm := CreateRequest{
		DebtorAccountID: req.DebtorAccountID,
		CreditorIBAN:    iso20022.NormalizeIBAN(req.CreditorIBAN),
		CreditorBIC:     strings.ToUpper(strings.TrimSpace(req.CreditorBIC)),
		CreditorName:    strings.TrimSpace(req.CreditorName),
		AmountMinor:     req.AmountMinor,
		Currency:        strings.ToUpper(strings.TrimSpace(req.Currency)),
		EndToEndID:      strings.TrimSpace(req.EndToEndID),
		RemittanceInfo:  strings.TrimSpace(req.RemittanceInfo),
	}
	if norm.Currency == "" {
		norm.Currency = iso20022.CurrencyEUR
	}
	if norm.Currency != iso20022.CurrencyEUR {
		return CreateRequest{}, fmt.Errorf("%w: only EUR is supported by SEPA Instant", ErrValidation)
	}
	minAmt := s.rules.MinAmountMinor
	if minAmt <= 0 {
		minAmt = 1
	}
	if norm.AmountMinor < minAmt {
		return CreateRequest{}, fmt.Errorf("%w: amount_minor must be >= %d", ErrValidation, minAmt)
	}
	if s.rules.MaxAmountMinor > 0 && norm.AmountMinor > s.rules.MaxAmountMinor {
		return CreateRequest{}, fmt.Errorf("%w: amount_minor exceeds scheme limit (%d)", ErrValidation, s.rules.MaxAmountMinor)
	}
	if err := iso20022.ValidateIBAN(norm.CreditorIBAN); err != nil {
		return CreateRequest{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if err := iso20022.ValidateBIC(norm.CreditorBIC); err != nil {
		return CreateRequest{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if norm.CreditorName == "" || utf8.RuneCountInString(norm.CreditorName) > 140 {
		return CreateRequest{}, fmt.Errorf("%w: creditor_name must be 1..140 characters", ErrValidation)
	}
	if err := iso20022.ValidateEndToEndID(norm.EndToEndID); err != nil {
		return CreateRequest{}, fmt.Errorf("%w: %w", ErrValidation, err)
	}
	if utf8.RuneCountInString(norm.RemittanceInfo) > 140 {
		return CreateRequest{}, fmt.Errorf("%w: remittance_info exceeds 140 characters", ErrValidation)
	}
	return norm, nil
}

func (s *Service) checkSanctions(ctx context.Context, debtorIBAN, creditorIBAN string) error {
	if s.sanctions == nil {
		return nil
	}
	// Debtor is always an internal ledger customer: under Regulation (EU)
	// 2024/886 Art. 5d it must be present in the pre-screened directory (fail
	// closed if newly onboarded or if Redis keys expired/flushed).
	debtorRes, err := s.sanctions.CheckIBAN(ctx, debtorIBAN)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", ErrSanctionsUnavailable, err)
	}
	if !debtorRes.Hit {
		return fmt.Errorf("%w: debtor account not pre-screened", ErrSanctionsUnavailable)
	}
	if debtorRes.Decision == sanctions.DecisionBlocked {
		return fmt.Errorf("%w: %s", ErrSanctionsBlocked, debtorRes.MatchedEntryID)
	}

	// External creditor IBANs may not be in our customer portfolio (Hit=false -> CLEAR).
	credRes, err := s.sanctions.CheckIBAN(ctx, creditorIBAN)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %w", ErrSanctionsUnavailable, err)
	}
	if credRes.Decision == sanctions.DecisionBlocked {
		return fmt.Errorf("%w: %s", ErrSanctionsBlocked, credRes.MatchedEntryID)
	}
	return nil
}
