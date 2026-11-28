// Package recon implements the 24/7 SEPA Instant liquidity calculator and
// ledger-vs-receiving-PSP (camt.053) reconciliation engine.
package recon

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// ErrStatementFetch marks upstream camt.053 retrieval failures so HTTP
// handlers can distinguish 502 Bad Gateway from 500 Internal Server Error.
var ErrStatementFetch = errors.New("recon: statement fetch failed")

// Reconciliation run statuses.
const (
	StatusClean       = "clean"
	StatusBreaksFound = "breaks_found"
	StatusFailed      = "failed"
)

// Reconciliation break classifications.
const (
	BreakMissingInBank   = "missing_in_bank"
	BreakMissingInLedger = "missing_in_ledger"
	BreakAmountMismatch  = "amount_mismatch"
	BreakStatusMismatch  = "status_mismatch"
	BreakDuplicateInBank = "duplicate_in_bank"
	BreakMalformedEntry  = "malformed_entry"
)

// LiquidityPosition captures a real-time 24/7 snapshot of customer liquidity,
// active liquidity holds, settlement clearing balance, and ledger invariants.
type LiquidityPosition struct {
	CustomerAvailableMinor int64     `json:"customer_available_minor"`
	CustomerHeldMinor      int64     `json:"customer_held_minor"`
	SettlementNetMinor     int64     `json:"settlement_net_minor"`
	ActiveHoldsCount       int       `json:"active_holds_count"`
	ActiveHoldsMinor       int64     `json:"active_holds_minor"`
	UncertainPaymentsCount int       `json:"uncertain_payments_count"`
	InvariantsOK           bool      `json:"invariants_ok"`
	CheckedAt              time.Time `json:"checked_at"`
}

// Run records one reconciliation execution persisted in reconciliation_runs.
type Run struct {
	ID                      uuid.UUID `json:"id"`
	StartedAt               time.Time `json:"started_at"`
	CompletedAt             time.Time `json:"completed_at"`
	Status                  string    `json:"status"`
	LedgerSettledCount      int       `json:"ledger_settled_count"`
	LedgerSettledMinor      int64     `json:"ledger_settled_minor"`
	BankSettledCount        int       `json:"bank_settled_count"`
	BankSettledMinor        int64     `json:"bank_settled_minor"`
	BreakCount              int       `json:"break_count"`
	InvariantsOK            bool      `json:"invariants_ok"`
	LiquidityAvailableMinor int64     `json:"liquidity_available_minor"`
	LiquidityHeldMinor      int64     `json:"liquidity_held_minor"`
	ActiveHoldsCount        int       `json:"active_holds_count"`
	ErrorMessage            string    `json:"error_message,omitempty"`
}

// Break records one ledger-vs-bank discrepancy persisted in reconciliation_breaks.
type Break struct {
	ID                uuid.UUID      `json:"id"`
	RunID             uuid.UUID      `json:"run_id"`
	UETR              uuid.UUID      `json:"uetr"`
	EndToEndID        string         `json:"end_to_end_id"`
	BreakType         string         `json:"break_type"`
	LedgerAmountMinor *int64         `json:"ledger_amount_minor,omitempty"`
	BankAmountMinor   *int64         `json:"bank_amount_minor,omitempty"`
	LedgerStatus      string         `json:"ledger_status,omitempty"`
	Details           map[string]any `json:"details"`
	CreatedAt         time.Time      `json:"created_at"`
}

// Report is the JSON response returned by GET /v1/reconciliation/report and
// POST /v1/reconciliation/run.
type Report struct {
	LatestRun  *Run              `json:"latest_run"`
	Breaks     []Break           `json:"breaks"`
	Liquidity  LiquidityPosition `json:"liquidity"`
	RecentRuns []Run             `json:"recent_runs"`
}
