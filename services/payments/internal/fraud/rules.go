// Package fraud implements real-time SEPA Instant fraud detection over
// payments.events.v1 using atomic Redis Lua sliding-window velocity checks,
// idempotent PostgreSQL alert persistence, and fraud.alerts.v1 publishing.
package fraud

import (
	"time"

	"github.com/google/uuid"
)

// Fraud rule codes and severities.
const (
	RuleVelocityCount     = "VELOCITY_COUNT"
	RuleVelocityAmount    = "VELOCITY_AMOUNT"
	RuleHighValueTransfer = "HIGH_VALUE_TRANSFER"

	SeverityMedium   = "medium"
	SeverityHigh     = "high"
	SeverityCritical = "critical"
)

// Default thresholds for sliding-window fraud evaluation.
const (
	DefaultWindowDuration          = 10 * time.Minute
	DefaultMaxTxPerWindow          = 5
	DefaultMaxAmountPerWindowMinor = int64(1_000_000) // 10,000.00 EUR
	DefaultHighValueThresholdMinor = int64(500_000)   // 5,000.00 EUR
	DefaultDedupTTL                = 24 * time.Hour
)

// Rules configures sliding-window velocity and amount thresholds.
type Rules struct {
	WindowDuration          time.Duration
	MaxTxPerWindow          int64
	MaxAmountPerWindowMinor int64
	HighValueThresholdMinor int64
	DedupTTL                time.Duration
}

// DefaultRules returns the standard fraud detection thresholds.
func DefaultRules() Rules {
	return Rules{
		WindowDuration:          DefaultWindowDuration,
		MaxTxPerWindow:          DefaultMaxTxPerWindow,
		MaxAmountPerWindowMinor: DefaultMaxAmountPerWindowMinor,
		HighValueThresholdMinor: DefaultHighValueThresholdMinor,
		DedupTTL:                DefaultDedupTTL,
	}
}

func (r Rules) withDefaults() Rules {
	d := DefaultRules()
	if r.WindowDuration <= 0 {
		r.WindowDuration = d.WindowDuration
	}
	if r.MaxTxPerWindow <= 0 {
		r.MaxTxPerWindow = d.MaxTxPerWindow
	}
	if r.MaxAmountPerWindowMinor <= 0 {
		r.MaxAmountPerWindowMinor = d.MaxAmountPerWindowMinor
	}
	if r.HighValueThresholdMinor <= 0 {
		r.HighValueThresholdMinor = d.HighValueThresholdMinor
	}
	if r.DedupTTL <= 0 {
		r.DedupTTL = d.DedupTTL
	}
	if r.DedupTTL < r.WindowDuration {
		r.DedupTTL = r.WindowDuration
	}
	return r
}

// Alert represents a single fraud rule breach persisted to fraud_alerts and
// published to fraud.alerts.v1.
type Alert struct {
	ID              uuid.UUID      `json:"id"`
	EventID         uuid.UUID      `json:"event_id"`
	PaymentID       uuid.UUID      `json:"payment_id"`
	DebtorAccountID uuid.UUID      `json:"debtor_account_id"`
	CreditorIBAN    string         `json:"creditor_iban"`
	RuleCode        string         `json:"rule_code"`
	Severity        string         `json:"severity"`
	AmountMinor     int64          `json:"amount_minor"`
	WindowCount     int64          `json:"window_count"`
	WindowSumMinor  int64          `json:"window_sum_minor"`
	TraceParent     string         `json:"trace_parent,omitempty"`
	Details         map[string]any `json:"details"`
	CreatedAt       time.Time      `json:"created_at"`
}

// Decision summarises the sliding-window evaluation outcome for an event.
type Decision struct {
	Duplicate      bool
	Skipped        bool
	WindowCount    int64
	WindowSumMinor int64
	Alerts         []Alert
}
