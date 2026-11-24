// Package ledger implements the immutable double-entry accounting ledger,
// liquidity holds and transactional outbox on PostgreSQL.
package ledger

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

// Sentinel errors returned by Store operations.
var (
	ErrInvalidInput        = errors.New("ledger: invalid input")
	ErrUnbalancedJournal   = errors.New("ledger: journal entries do not sum to zero")
	ErrAccountNotFound     = errors.New("ledger: account not found")
	ErrDuplicateIBAN       = errors.New("ledger: duplicate IBAN")
	ErrDuplicateReference  = errors.New("ledger: duplicate journal reference")
	ErrInsufficientFunds   = errors.New("ledger: insufficient available funds")
	ErrConcurrencyConflict = errors.New("ledger: optimistic concurrency conflict")
	ErrHoldNotFound        = errors.New("ledger: hold not found")
	ErrHoldAlreadyResolved = errors.New("ledger: hold already resolved")
	ErrDuplicateHold       = errors.New("ledger: hold already exists for payment")
)

// AccountKind classifies an account in the chart of accounts.
type AccountKind string

// Supported account kinds.
const (
	AccountKindCustomer   AccountKind = "customer"
	AccountKindSettlement AccountKind = "settlement"
	AccountKindSuspense   AccountKind = "suspense"
)

// Valid reports whether k is a recognised account kind.
func (k AccountKind) Valid() bool {
	return k == AccountKindCustomer || k == AccountKindSettlement || k == AccountKindSuspense
}

// Bucket identifies whether funds are freely spendable or held for an in-flight payment.
type Bucket string

// Supported posting buckets.
const (
	BucketAvailable Bucket = "available"
	BucketHeld      Bucket = "held"
)

// Valid reports whether b is a recognised bucket.
func (b Bucket) Valid() bool {
	return b == BucketAvailable || b == BucketHeld
}

// HoldStatus tracks the lifecycle of a liquidity reservation.
type HoldStatus string

// Supported hold statuses.
const (
	HoldStatusActive   HoldStatus = "active"
	HoldStatusSettled  HoldStatus = "settled"
	HoldStatusReleased HoldStatus = "released"
)

// Account is a ledger account denominated in EUR.
type Account struct {
	ID            uuid.UUID
	IBAN          string
	BIC           string
	HolderName    string
	Currency      string
	Kind          AccountKind
	AllowNegative bool
	CreatedAt     time.Time
}

// AccountHead is the verifiable balance cache for an Account, updated with
// optimistic concurrency in the same transaction as its postings.
type AccountHead struct {
	AccountID      uuid.UUID
	LastSeq        int64
	AvailableMinor int64
	HeldMinor      int64
	AllowNegative  bool
	UpdatedAt      time.Time
}

// Journal groups two or more postings that sum to zero.
type Journal struct {
	ID          uuid.UUID
	Reference   string
	Description string
	CreatedAt   time.Time
	Postings    []Posting
}

// Posting is a single immutable debit (AmountMinor < 0) or credit (AmountMinor > 0).
type Posting struct {
	ID          int64
	JournalID   uuid.UUID
	AccountID   uuid.UUID
	AccountSeq  int64
	AmountMinor int64
	Bucket      Bucket
	CreatedAt   time.Time
}

// Hold represents funds reserved on a debtor account while a payment executes.
type Hold struct {
	ID                  uuid.UUID
	PaymentID           uuid.UUID
	AccountID           uuid.UUID
	AmountMinor         int64
	Status              HoldStatus
	HoldJournalID       uuid.UUID
	ResolutionJournalID *uuid.UUID
	CreatedAt           time.Time
	ResolvedAt          *time.Time
}

// OutboxEvent is persisted atomically alongside ledger postings for CDC publication.
type OutboxEvent struct {
	ID            uuid.UUID
	AggregateType string
	AggregateID   string
	EventType     string
	Payload       json.RawMessage
	TraceParent   string
	CreatedAt     time.Time
}

// CreateAccountParams configures a new ledger account.
type CreateAccountParams struct {
	ID            uuid.UUID
	IBAN          string
	BIC           string
	HolderName    string
	Kind          AccountKind
	AllowNegative bool
}

// PostingInput describes one leg of a journal to be committed.
type PostingInput struct {
	AccountID   uuid.UUID
	AmountMinor int64
	Bucket      Bucket
}

// JournalInput describes a balanced journal and any domain events to emit in
// the same ACID transaction.
type JournalInput struct {
	Reference   string
	Description string
	Postings    []PostingInput
	Outbox      []OutboxEvent
}

// CreateHoldParams reserves funds on AccountID for PaymentID.
type CreateHoldParams struct {
	PaymentID   uuid.UUID
	AccountID   uuid.UUID
	AmountMinor int64
	Description string
	TraceParent string
	Payload     json.RawMessage
}

// SettleHoldParams settles an active hold into CreditorAccountID.
type SettleHoldParams struct {
	PaymentID         uuid.UUID
	CreditorAccountID uuid.UUID
	Description       string
	TraceParent       string
	Payload           json.RawMessage
}

// ReleaseHoldParams releases an active hold back to the debtor's available bucket.
type ReleaseHoldParams struct {
	PaymentID   uuid.UUID
	Description string
	TraceParent string
	Payload     json.RawMessage
}

// InvariantReport summarises a full consistency audit of the ledger.
type InvariantReport struct {
	TotalPostingsSum       int64
	UnbalancedJournals     int64
	MismatchedAccountHeads int64
	NegativeAccounts       int64
	MismatchedActiveHolds  int64
}

// OK reports whether every accounting invariant holds with zero drift.
func (r InvariantReport) OK() bool {
	return r.TotalPostingsSum == 0 &&
		r.UnbalancedJournals == 0 &&
		r.MismatchedAccountHeads == 0 &&
		r.NegativeAccounts == 0 &&
		r.MismatchedActiveHolds == 0
}
