// Package banksim implements an ISO 20022 receiving-PSP bank simulator with a
// deterministic seeded fault-injection engine and runtime control API.
package banksim

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
)

// Supported fault injection modes.
const (
	ModeAccept       = "accept"
	ModeReject       = "reject"
	ModeDelay        = "delay"
	ModeTimeout12s   = "timeout_12s"
	ModeDrop         = "drop"
	ModeDuplicateAck = "duplicate_ack"
	ModePartition    = "partition"
)

// Default simulator policy limits.
const (
	DefaultRejectCode     = "AC04"
	DefaultTimeoutLatency = 12_000 // ms (>10 s SEPA Instant SLA)
	MaxLatencyMS          = 60_000
	DefaultSeed           = int64(42)
)

// ErrInvalidPolicy is returned when a caller configures an invalid fault policy.
var ErrInvalidPolicy = errors.New("banksim: invalid fault policy")

var reasonCodeRe = regexp.MustCompile(`^[A-Z0-9]{4}$`)

// FaultRule controls how the simulator responds to an incoming pacs.008.
// FailureRate of 0 (omitted) applies the fault deterministically (100%) when
// Mode != ModeAccept; values in (0, 1] apply probabilistically using the
// simulator's seeded PRNG.
type FaultRule struct {
	Mode        string  `json:"mode"`
	LatencyMS   int     `json:"latency_ms,omitempty"`
	RejectCode  string  `json:"reject_code,omitempty"`
	FailureRate float64 `json:"failure_rate,omitempty"`
}

// FaultPolicy configures global and optional per-creditor-BIC fault rules.
type FaultPolicy struct {
	FaultRule
	Seed  int64                `json:"seed,omitempty"`
	ByBIC map[string]FaultRule `json:"by_bic,omitempty"`
}

// DefaultPolicy returns a clean accept-all policy with deterministic seed.
func DefaultPolicy() FaultPolicy {
	return FaultPolicy{
		FaultRule: FaultRule{
			Mode:       ModeAccept,
			RejectCode: DefaultRejectCode,
		},
		Seed: DefaultSeed,
	}
}

// Validate normalises and verifies a FaultPolicy.
func (p *FaultPolicy) Validate() error {
	if err := validateRule(&p.FaultRule); err != nil {
		return err
	}
	if len(p.ByBIC) > 0 {
		norm := make(map[string]FaultRule, len(p.ByBIC))
		for bic, rule := range p.ByBIC {
			key := strings.ToUpper(strings.TrimSpace(bic))
			if err := iso20022.ValidateBIC(key); err != nil {
				return fmt.Errorf("%w: invalid BIC override %q", ErrInvalidPolicy, bic)
			}
			r := rule
			if err := validateRule(&r); err != nil {
				return fmt.Errorf("by_bic[%s]: %w", key, err)
			}
			norm[key] = r
		}
		p.ByBIC = norm
	}
	return nil
}

func validateRule(r *FaultRule) error {
	r.Mode = strings.ToLower(strings.TrimSpace(r.Mode))
	if r.Mode == "" {
		r.Mode = ModeAccept
	}
	switch r.Mode {
	case ModeAccept, ModeReject, ModeDelay, ModeTimeout12s, ModeDrop, ModeDuplicateAck, ModePartition:
	default:
		return fmt.Errorf("%w: unknown mode %q", ErrInvalidPolicy, r.Mode)
	}
	if r.LatencyMS < 0 || r.LatencyMS > MaxLatencyMS {
		return fmt.Errorf("%w: latency_ms must be between 0 and %d", ErrInvalidPolicy, MaxLatencyMS)
	}
	if math.IsNaN(r.FailureRate) || math.IsInf(r.FailureRate, 0) || r.FailureRate < 0 || r.FailureRate > 1 {
		return fmt.Errorf("%w: failure_rate must be between 0 and 1", ErrInvalidPolicy)
	}
	r.RejectCode = strings.ToUpper(strings.TrimSpace(r.RejectCode))
	if r.RejectCode == "" {
		r.RejectCode = DefaultRejectCode
	}
	if !reasonCodeRe.MatchString(r.RejectCode) {
		return fmt.Errorf("%w: reject_code %q must be 4 uppercase alphanumerics", ErrInvalidPolicy, r.RejectCode)
	}
	return nil
}

// TransferRecord is the simulator's durable view of a processed SCT Inst
// transfer, indexed by UETR for idempotency and pacs.028 inquiries.
type TransferRecord struct {
	UETR            string    `json:"uetr"`
	EndToEndID      string    `json:"end_to_end_id"`
	TxID            string    `json:"tx_id"`
	DebtorIBAN      string    `json:"debtor_iban"`
	DebtorBIC       string    `json:"debtor_bic"`
	CreditorIBAN    string    `json:"creditor_iban"`
	CreditorBIC     string    `json:"creditor_bic"`
	AmountMinor     int64     `json:"amount_minor"`
	Currency        string    `json:"currency"`
	Status          string    `json:"status"` // ACCP or RJCT
	ReasonCode      string    `json:"reason_code,omitempty"`
	SettledAt       time.Time `json:"settled_at"`
	DeliveryCount   int       `json:"delivery_count"`
	ReturnRequested bool      `json:"return_requested"`
	RecallRequested bool      `json:"recall_requested"`
}

// StatementEntry represents one settled credit transfer in camt.053 format
// consumed by the 24/7 reconciliation engine.
type StatementEntry struct {
	UETR         string    `json:"uetr"`
	EndToEndID   string    `json:"end_to_end_id"`
	DebtorIBAN   string    `json:"debtor_iban"`
	CreditorIBAN string    `json:"creditor_iban"`
	CreditorBIC  string    `json:"creditor_bic"`
	AmountMinor  int64     `json:"amount_minor"`
	Currency     string    `json:"currency"`
	SettledAt    time.Time `json:"settled_at"`
}

// Camt053Statement is the settlement statement returned by GET /iso20022/camt053.
type Camt053Statement struct {
	GeneratedAt time.Time        `json:"generated_at"`
	EntryCount  int              `json:"entry_count"`
	TotalMinor  int64            `json:"total_minor"`
	Currency    string           `json:"currency"`
	Entries     []StatementEntry `json:"entries"`
}
