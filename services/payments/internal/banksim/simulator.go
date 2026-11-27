package banksim

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
)

// ErrSimulatedDrop signals that the receiving PSP dropped the response after
// persisting ACCP (simulates post-commit network cut resolved via pacs.028).
var ErrSimulatedDrop = errors.New("banksim: simulated response drop after commit")

// ErrSimulatedPartition signals a network partition before the receiving PSP
// received or persisted the transfer (pacs.028 will report NOOR / RJCT).
var ErrSimulatedPartition = errors.New("banksim: simulated network partition before receipt")

// Pacs008Outcome wraps the pacs.002 status report returned by HandlePacs008
// together with duplicate-ACK telemetry.
type Pacs008Outcome struct {
	StatusReport *iso20022.Pacs002Document
	DuplicateAck bool
}

// Simulator models a SEPA Instant receiving PSP with thread-safe in-memory
// transfer state and deterministic seeded fault injection.
type Simulator struct {
	mu        sync.Mutex
	policy    FaultPolicy
	rng       *rand.Rand
	transfers map[string]*TransferRecord
	rules     iso20022.Rules
	now       func() time.Time
	sleep     func(ctx context.Context, d time.Duration) error
}

// Option customises a Simulator (primarily for fast deterministic tests).
type Option func(*Simulator)

// WithClock overrides the simulator clock.
func WithClock(fn func() time.Time) Option {
	return func(s *Simulator) {
		if fn != nil {
			s.now = fn
		}
	}
}

// WithSleep overrides delay sleeping so unit tests can run without wall waits.
func WithSleep(fn func(ctx context.Context, d time.Duration) error) Option {
	return func(s *Simulator) {
		if fn != nil {
			s.sleep = fn
		}
	}
}

// New creates a Simulator initialised with DefaultPolicy().
func New(opts ...Option) *Simulator {
	p := DefaultPolicy()
	s := &Simulator{
		policy:    p,
		rng:       newSeededRNG(p.Seed),
		transfers: make(map[string]*TransferRecord),
		rules:     iso20022.DefaultRules(),
		now:       func() time.Time { return time.Now().UTC() },
		sleep:     contextSleep,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func newSeededRNG(seed int64) *rand.Rand {
	u := uint64(seed)                                     //nolint:gosec // deterministic PRNG seed conversion
	return rand.New(rand.NewPCG(u, u^0x9e3779b97f4a7c15)) //nolint:gosec // deterministic seeded PRNG for reproducible fault injection
}

func contextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// GetPolicy returns a copy of the active fault policy.
func (s *Simulator) GetPolicy() FaultPolicy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return clonePolicy(s.policy)
}

// SetPolicy validates and installs a new fault policy, resetting the seeded PRNG.
func (s *Simulator) SetPolicy(p FaultPolicy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Seed == 0 {
		p.Seed = DefaultSeed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy = clonePolicy(p)
	s.rng = newSeededRNG(p.Seed)
	return nil
}

// Reset clears all stored transfers and restores DefaultPolicy().
func (s *Simulator) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy = DefaultPolicy()
	s.rng = newSeededRNG(s.policy.Seed)
	s.transfers = make(map[string]*TransferRecord)
}

// HandlePacs008 validates an incoming pacs.008.001.08 credit transfer, applies
// the active fault rule, records idempotent transfer state by UETR, and builds
// the ISO 20022 pacs.002.001.10 response.
func (s *Simulator) HandlePacs008(ctx context.Context, doc *iso20022.Pacs008Document) (Pacs008Outcome, error) {
	if err := iso20022.ValidatePacs008(doc, s.rules); err != nil {
		return Pacs008Outcome{}, err
	}
	tx := doc.Body.CdtTrfTxInf[0]

	// Determine effective rule and check existing UETR idempotency under lock.
	s.mu.Lock()
	if existing, ok := s.transfers[tx.PmtID.UETR]; ok {
		existing.DeliveryCount++
		rec := *existing
		now := s.now()
		s.mu.Unlock()
		return Pacs008Outcome{StatusReport: buildPacs002(rec, now)}, nil
	}

	rule := s.effectiveRuleLocked(tx.CdtrAgt.FinInstnID.BICFI)
	applyFault := rule.Mode != ModeAccept && (rule.FailureRate == 0 || s.rng.Float64() < rule.FailureRate)
	mode := ModeAccept
	if applyFault {
		mode = rule.Mode
	}
	latency := time.Duration(rule.LatencyMS) * time.Millisecond
	if mode == ModeTimeout12s && latency == 0 {
		latency = time.Duration(DefaultTimeoutLatency) * time.Millisecond
	}
	rejectCode := rule.RejectCode
	s.mu.Unlock()

	// Partition drops the message BEFORE persisting anything on the receiving PSP.
	if mode == ModePartition {
		if latency > 0 {
			if err := s.sleep(ctx, latency); err != nil {
				return Pacs008Outcome{}, err
			}
		}
		return Pacs008Outcome{}, ErrSimulatedPartition
	}

	// Delay / timeout_12s sleep outside the mutex so concurrent transfers are never blocked.
	if (mode == ModeDelay || mode == ModeTimeout12s) && latency > 0 {
		if err := s.sleep(ctx, latency); err != nil {
			// For timeout_12s: even if caller's 9 s HTTP request timed out, a real
			// receiving bank may have settled late — persist ACCP so pacs.028 reveals truth.
			if mode == ModeTimeout12s {
				s.persistTransfer(tx, "ACCP", "")
			}
			return Pacs008Outcome{}, err
		}
	}

	status := "ACCP"
	reason := ""
	if mode == ModeReject {
		status = "RJCT"
		reason = rejectCode
	}

	rec := s.persistTransfer(tx, status, reason)

	// Drop commits ACCP locally and then fails the HTTP response so pacs.028
	// discovers that the transfer actually settled.
	if mode == ModeDrop {
		return Pacs008Outcome{}, ErrSimulatedDrop
	}

	return Pacs008Outcome{
		StatusReport: buildPacs002(rec, s.now()),
		DuplicateAck: mode == ModeDuplicateAck,
	}, nil
}

// HandlePacs028 validates a pacs.028.001.03 inquiry and returns a pacs.002.001.10
// reflecting the receiving PSP's persisted truth for OrgnlUETR.
func (s *Simulator) HandlePacs028(doc *iso20022.Pacs028Document) (*iso20022.Pacs002Document, error) {
	if err := iso20022.ValidatePacs028(doc); err != nil {
		return nil, err
	}
	q := doc.Body.TxInf[0]

	s.mu.Lock()
	existing, ok := s.transfers[q.OrgnlUETR]
	now := s.now()
	var rec TransferRecord
	if ok {
		rec = *existing
	} else {
		rec = TransferRecord{
			UETR:       q.OrgnlUETR,
			EndToEndID: q.OrgnlEndToEndID,
			TxID:       q.OrgnlTxID,
			Status:     "RJCT",
			ReasonCode: "NOOR",
			SettledAt:  now,
		}
	}
	s.mu.Unlock()

	return buildPacs002(rec, now), nil
}

// HandlePacs004 validates and records an incoming pacs.004.001.09 return request.
func (s *Simulator) HandlePacs004(doc *iso20022.Pacs004Document) error {
	if err := iso20022.ValidatePacs004(doc, s.rules); err != nil {
		return err
	}
	tx := doc.Body.TxInf[0]
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.transfers[tx.OrgnlUETR]; ok {
		rec.ReturnRequested = true
	}
	return nil
}

// HandleCamt056 validates and records an incoming camt.056.001.08 recall request.
func (s *Simulator) HandleCamt056(doc *iso20022.Camt056Document) error {
	if err := iso20022.ValidateCamt056(doc, s.rules); err != nil {
		return err
	}
	tx := doc.Body.Undrlyg.TxInf[0]
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec, ok := s.transfers[tx.OrgnlUETR]; ok {
		rec.RecallRequested = true
	}
	return nil
}

// Statement builds a deterministic camt.053 settlement statement containing every
// accepted (ACCP) credit transfer processed by the simulator.
func (s *Simulator) Statement() Camt053Statement {
	s.mu.Lock()
	now := s.now()
	entries := make([]StatementEntry, 0, len(s.transfers))
	var total int64
	for _, rec := range s.transfers {
		if rec.Status != "ACCP" {
			continue
		}
		entries = append(entries, StatementEntry{
			UETR:         rec.UETR,
			EndToEndID:   rec.EndToEndID,
			DebtorIBAN:   rec.DebtorIBAN,
			CreditorIBAN: rec.CreditorIBAN,
			CreditorBIC:  rec.CreditorBIC,
			AmountMinor:  rec.AmountMinor,
			Currency:     rec.Currency,
			SettledAt:    rec.SettledAt,
		})
		total += rec.AmountMinor
	}
	s.mu.Unlock()

	sort.Slice(entries, func(i, j int) bool {
		if !entries[i].SettledAt.Equal(entries[j].SettledAt) {
			return entries[i].SettledAt.Before(entries[j].SettledAt)
		}
		return entries[i].UETR < entries[j].UETR
	})

	return Camt053Statement{
		GeneratedAt: now,
		EntryCount:  len(entries),
		TotalMinor:  total,
		Currency:    iso20022.CurrencyEUR,
		Entries:     entries,
	}
}

// GetTransfer returns a snapshot of a recorded transfer by UETR, if present.
func (s *Simulator) GetTransfer(uetr string) (TransferRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.transfers[uetr]
	if !ok {
		return TransferRecord{}, false
	}
	return *rec, true
}

func (s *Simulator) persistTransfer(tx iso20022.CreditTransferTx, status, reason string) TransferRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.transfers[tx.PmtID.UETR]; ok {
		existing.DeliveryCount++
		return *existing
	}
	rec := &TransferRecord{
		UETR:          tx.PmtID.UETR,
		EndToEndID:    tx.PmtID.EndToEndID,
		TxID:          tx.PmtID.TxID,
		DebtorIBAN:    tx.DbtrAcct.ID.IBAN,
		DebtorBIC:     tx.DbtrAgt.FinInstnID.BICFI,
		CreditorIBAN:  tx.CdtrAcct.ID.IBAN,
		CreditorBIC:   tx.CdtrAgt.FinInstnID.BICFI,
		AmountMinor:   tx.IntrBkSttlmAmt.Minor,
		Currency:      tx.IntrBkSttlmAmt.Currency,
		Status:        status,
		ReasonCode:    reason,
		SettledAt:     s.now(),
		DeliveryCount: 1,
	}
	s.transfers[rec.UETR] = rec
	return *rec
}

func (s *Simulator) effectiveRuleLocked(creditorBIC string) FaultRule {
	if rule, ok := s.policy.ByBIC[creditorBIC]; ok {
		return rule
	}
	return s.policy.FaultRule
}

func clonePolicy(p FaultPolicy) FaultPolicy {
	cp := p
	if len(p.ByBIC) > 0 {
		cp.ByBIC = make(map[string]FaultRule, len(p.ByBIC))
		for k, v := range p.ByBIC {
			cp.ByBIC[k] = v
		}
	}
	return cp
}

func buildPacs002(rec TransferRecord, now time.Time) *iso20022.Pacs002Document {
	msgID := fmt.Sprintf("P2-%d", now.UnixNano())
	if len(msgID) > 35 {
		msgID = msgID[:35]
	}
	txSts := iso20022.TxStatusInfo{
		OrgnlEndToEndID: rec.EndToEndID,
		OrgnlTxID:       rec.TxID,
		OrgnlUETR:       rec.UETR,
		TxSts:           rec.Status,
	}
	if rec.Status == "ACCP" {
		txSts.AccptncDtTm = rec.SettledAt.UTC().Format(time.RFC3339)
	}
	if rec.Status == "RJCT" {
		code := rec.ReasonCode
		if code == "" {
			code = DefaultRejectCode
		}
		txSts.StsRsnInf = &iso20022.ReasonInfo{
			Reason: iso20022.ReasonCode{Code: code},
		}
	}
	return &iso20022.Pacs002Document{
		Body: iso20022.FIToFIPmtStsRpt10{
			GrpHdr: iso20022.SimpleGroupHeader{
				MsgID:   msgID,
				CreDtTm: now.UTC().Format(time.RFC3339),
			},
			TxInfAndSts: []iso20022.TxStatusInfo{txSts},
		},
	}
}
