// Package workflow implements the durable Temporal orchestration for SEPA
// Instant (SCT Inst) credit transfers under Regulation (EU) 2024/886 and
// ADR-0003 / ADR-0004:
//   - Deterministic WorkflowID = "sctinst:" + sha256(debtorBIC + "|" + endToEndID)
//     paired with WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE.
//   - Strict 10-second execution deadline timer racing against receiving-PSP
//     acceptance/rejection.
//   - Zero blind retries on pacs.008 dispatch (MaximumAttempts = 1) and zero
//     fallback to regular SEPA Credit Transfer (SCT).
//   - Uncertain-outcome protocol: transitions to StatusUncertain (keeping the
//     hold active) and runs an exponential-backoff pacs.028 inquiry loop until
//     finality is confirmed, settling or releasing the hold exactly once.
package workflow

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Temporal names and SEPA Instant scheme timing defaults.
const (
	TaskQueue                  = "sepa-instant-payments"
	WorkflowName               = "SCTInstPayment"
	SignalPSPResponse          = "psp-response"
	QueryPaymentStatus         = "payment-status"
	DefaultExecutionDeadline   = 10 * time.Second
	DefaultInquiryMaxAttempts  = 5
	DefaultInquiryInitialDelay = 500 * time.Millisecond
	DefaultInquiryMaxDelay     = 4 * time.Second
	DefaultActivityTimeout     = 5 * time.Second
	DefaultDispatchTimeout     = 9 * time.Second
	StatusACCP                 = "ACCP"
	StatusRJCT                 = "RJCT"
	StatusPending              = "PENDING"
	StatusUncertain            = "UNCERTAIN"
	ReasonTimeoutInquiry       = "TM01"
	ReasonLateAcceptance       = "LATE_ACCP"
	ReasonUncertainExhausted   = "INQUIRY_EXHAUSTED"
)

// ID derives the deterministic Temporal WorkflowID for an SCT Inst transfer
// from (debtorBIC, debtorAccountID, endToEndID), matching PostgreSQL's
// per-debtor-account end_to_end_id uniqueness scope. Combined with
// WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE it prevents duplicate execution
// across API retries and worker restarts without colliding across accounts.
func ID(debtorBIC string, debtorAccountID uuid.UUID, endToEndID string) string {
	canonical := strings.ToUpper(strings.TrimSpace(debtorBIC)) + "|" + debtorAccountID.String() + "|" + strings.TrimSpace(endToEndID)
	sum := sha256.Sum256([]byte(canonical))
	return "sctinst:" + hex.EncodeToString(sum[:])
}

// PaymentInput is the immutable payload passed to SCTInstPayment.
type PaymentInput struct {
	PaymentID           uuid.UUID     `json:"payment_id"`
	UETR                uuid.UUID     `json:"uetr"`
	EndToEndID          string        `json:"end_to_end_id"`
	DebtorAccountID     uuid.UUID     `json:"debtor_account_id"`
	DebtorIBAN          string        `json:"debtor_iban"`
	DebtorBIC           string        `json:"debtor_bic"`
	DebtorName          string        `json:"debtor_name"`
	CreditorIBAN        string        `json:"creditor_iban"`
	CreditorBIC         string        `json:"creditor_bic"`
	CreditorName        string        `json:"creditor_name"`
	AmountMinor         int64         `json:"amount_minor"`
	Currency            string        `json:"currency"`
	RemittanceInfo      string        `json:"remittance_info,omitempty"`
	SettlementAccountID uuid.UUID     `json:"settlement_account_id"`
	TraceParent         string        `json:"trace_parent,omitempty"`
	Deadline            time.Duration `json:"deadline,omitempty"`
	InquiryMaxAttempts  int           `json:"inquiry_max_attempts,omitempty"`
	InquiryInitialDelay time.Duration `json:"inquiry_initial_delay,omitempty"`
}

// PaymentResult is the final durable outcome returned by SCTInstPayment.
type PaymentResult struct {
	PaymentID       uuid.UUID `json:"payment_id"`
	UETR            uuid.UUID `json:"uetr"`
	Status          string    `json:"status"` // "settled", "reverted", "uncertain"
	ReasonCode      string    `json:"reason_code,omitempty"`
	LateAcceptance  bool      `json:"late_acceptance"`
	ReturnRequested bool      `json:"return_requested"`
	InquiryAttempts int       `json:"inquiry_attempts"`
	CompletedAt     time.Time `json:"completed_at"`
}

// PSPResponseSignal delivers an asynchronous pacs.002 status update (ACCP or
// RJCT) from the receiving PSP to an in-flight SCTInstPayment workflow.
type PSPResponseSignal struct {
	UETR       uuid.UUID `json:"uetr"`
	Status     string    `json:"status"` // "ACCP" or "RJCT"
	ReasonCode string    `json:"reason_code,omitempty"`
}

// Progress is returned by the QueryPaymentStatus query handler.
type Progress struct {
	Status          string `json:"status"`
	Phase           string `json:"phase"`
	InquiryAttempts int    `json:"inquiry_attempts"`
	LastReason      string `json:"last_reason,omitempty"`
}

// Pacs008Dispatch carries the data needed by SendPacs008 to construct and send
// an ISO 20022 pacs.008.001.08 message to the receiving PSP.
type Pacs008Dispatch struct {
	PaymentID      uuid.UUID `json:"payment_id"`
	UETR           uuid.UUID `json:"uetr"`
	EndToEndID     string    `json:"end_to_end_id"`
	DebtorIBAN     string    `json:"debtor_iban"`
	DebtorBIC      string    `json:"debtor_bic"`
	DebtorName     string    `json:"debtor_name"`
	CreditorIBAN   string    `json:"creditor_iban"`
	CreditorBIC    string    `json:"creditor_bic"`
	CreditorName   string    `json:"creditor_name"`
	AmountMinor    int64     `json:"amount_minor"`
	Currency       string    `json:"currency"`
	RemittanceInfo string    `json:"remittance_info,omitempty"`
	TraceParent    string    `json:"trace_parent,omitempty"`
}

// Pacs028Inquiry carries the identifiers for an idempotent pacs.028 status inquiry.
type Pacs028Inquiry struct {
	PaymentID   uuid.UUID `json:"payment_id"`
	UETR        uuid.UUID `json:"uetr"`
	EndToEndID  string    `json:"end_to_end_id"`
	DebtorBIC   string    `json:"debtor_bic"`
	CreditorBIC string    `json:"creditor_bic"`
	Attempt     int       `json:"attempt"`
	TraceParent string    `json:"trace_parent,omitempty"`
}

// Pacs004Return carries the identifiers for an ISO 20022 pacs.004 payment return
// request issued when a late ACCP arrives after the 10 s SCT Inst SLA.
type Pacs004Return struct {
	PaymentID   uuid.UUID `json:"payment_id"`
	UETR        uuid.UUID `json:"uetr"`
	EndToEndID  string    `json:"end_to_end_id"`
	DebtorBIC   string    `json:"debtor_bic"`
	CreditorBIC string    `json:"creditor_bic"`
	AmountMinor int64     `json:"amount_minor"`
	Currency    string    `json:"currency"`
	ReasonCode  string    `json:"reason_code"`
	TraceParent string    `json:"trace_parent,omitempty"`
}

// PSPDispatchResult is returned by SendPacs008 and InquirePacs028.
type PSPDispatchResult struct {
	Outcome    string `json:"outcome"` // ACCP, RJCT, PENDING, UNCERTAIN
	ReasonCode string `json:"reason_code,omitempty"`
}

// SettleInput is the parameter struct for the SettlePayment activity.
type SettleInput struct {
	PaymentID           uuid.UUID `json:"payment_id"`
	SettlementAccountID uuid.UUID `json:"settlement_account_id"`
	Reason              string    `json:"reason,omitempty"`
	TraceParent         string    `json:"trace_parent,omitempty"`
}

// RevertInput is the parameter struct for the RevertPayment activity.
type RevertInput struct {
	PaymentID   uuid.UUID `json:"payment_id"`
	Reason      string    `json:"reason,omitempty"`
	TraceParent string    `json:"trace_parent,omitempty"`
}

// MarkUncertainInput is the parameter struct for the MarkUncertain activity.
type MarkUncertainInput struct {
	PaymentID   uuid.UUID `json:"payment_id"`
	Reason      string    `json:"reason,omitempty"`
	TraceParent string    `json:"trace_parent,omitempty"`
}
