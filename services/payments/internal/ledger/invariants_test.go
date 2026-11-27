package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"pgregory.net/rapid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

// ledgerMachine models an in-memory reference ledger and compares every
// randomised sequence of transfers, holds, settlements, releases and duplicate
// references against a real PostgreSQL 18 ledger.Store.
type ledgerMachine struct {
	ctx         context.Context
	pool        *pgxpool.Pool
	store       *ledger.Store
	accounts    []uuid.UUID
	avail       map[uuid.UUID]int64
	held        map[uuid.UUID]int64
	activeHolds []modelHold // insertion-ordered for deterministic rapid shrinking
	usedRefs    []string
	opSeq       int
	outboxCnt   int
}

type modelHold struct {
	paymentID uuid.UUID
	account   uuid.UUID
	amount    int64
}

func (m *ledgerMachine) Transfer(t *rapid.T) {
	from := m.accounts[rapid.IntRange(0, len(m.accounts)-1).Draw(t, "from")]
	to := m.accounts[rapid.IntRange(0, len(m.accounts)-1).Draw(t, "to")]
	amt := rapid.Int64Range(1, 30_000).Draw(t, "amt")
	m.opSeq++
	ref := fmt.Sprintf("prop:tx:%d", m.opSeq)

	_, err := m.store.PostJournal(m.ctx, ledger.JournalInput{
		Reference:   ref,
		Description: "property transfer",
		Postings: []ledger.PostingInput{
			{AccountID: from, AmountMinor: -amt, Bucket: ledger.BucketAvailable},
			{AccountID: to, AmountMinor: amt, Bucket: ledger.BucketAvailable},
		},
	})

	// Account 0 is the omnibus settlement account (allow_negative = true);
	// self-transfers net to zero on the same account.
	canAfford := from == m.accounts[0] || from == to || m.avail[from] >= amt
	if !canAfford {
		if !errors.Is(err, ledger.ErrInsufficientFunds) {
			t.Fatalf("expected ErrInsufficientFunds (avail=%d amt=%d), got %v", m.avail[from], amt, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("transfer failed unexpectedly: %v", err)
	}
	m.avail[from] -= amt
	m.avail[to] += amt
	m.usedRefs = append(m.usedRefs, ref)
}

func (m *ledgerMachine) ReserveHold(t *rapid.T) {
	acc := m.accounts[rapid.IntRange(1, len(m.accounts)-1).Draw(t, "acc")]
	amt := rapid.Int64Range(1, 20_000).Draw(t, "amt")
	payID := uuid.New()

	_, err := m.store.CreateHold(m.ctx, ledger.CreateHoldParams{
		PaymentID:   payID,
		AccountID:   acc,
		AmountMinor: amt,
	})
	if m.avail[acc] < amt {
		if !errors.Is(err, ledger.ErrInsufficientFunds) {
			t.Fatalf("expected ErrInsufficientFunds on hold, got %v", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("CreateHold failed unexpectedly: %v", err)
	}
	m.avail[acc] -= amt
	m.held[acc] += amt
	m.activeHolds = append(m.activeHolds, modelHold{paymentID: payID, account: acc, amount: amt})
	m.outboxCnt++
}

func (m *ledgerMachine) SettleHold(t *rapid.T) {
	if len(m.activeHolds) == 0 {
		t.Skip("no active holds")
	}
	idx := rapid.IntRange(0, len(m.activeHolds)-1).Draw(t, "holdIdx")
	h := m.activeHolds[idx]
	creditor := m.accounts[rapid.IntRange(1, len(m.accounts)-1).Draw(t, "creditor")]

	if _, err := m.store.SettleHold(m.ctx, ledger.SettleHoldParams{
		PaymentID:         h.paymentID,
		CreditorAccountID: creditor,
	}); err != nil {
		t.Fatalf("SettleHold failed: %v", err)
	}
	m.held[h.account] -= h.amount
	m.avail[creditor] += h.amount
	m.activeHolds = append(m.activeHolds[:idx], m.activeHolds[idx+1:]...)
	m.outboxCnt++
}

func (m *ledgerMachine) ReleaseHold(t *rapid.T) {
	if len(m.activeHolds) == 0 {
		t.Skip("no active holds")
	}
	idx := rapid.IntRange(0, len(m.activeHolds)-1).Draw(t, "holdIdx")
	h := m.activeHolds[idx]

	if _, err := m.store.ReleaseHold(m.ctx, ledger.ReleaseHoldParams{PaymentID: h.paymentID}); err != nil {
		t.Fatalf("ReleaseHold failed: %v", err)
	}
	m.held[h.account] -= h.amount
	m.avail[h.account] += h.amount
	m.activeHolds = append(m.activeHolds[:idx], m.activeHolds[idx+1:]...)
	m.outboxCnt++
}

func (m *ledgerMachine) DuplicateReference(t *rapid.T) {
	if len(m.usedRefs) == 0 {
		t.Skip("no references yet")
	}
	ref := m.usedRefs[rapid.IntRange(0, len(m.usedRefs)-1).Draw(t, "ref")]
	_, err := m.store.PostJournal(m.ctx, ledger.JournalInput{
		Reference:   ref,
		Description: "duplicate attempt",
		Postings: []ledger.PostingInput{
			{AccountID: m.accounts[0], AmountMinor: -100, Bucket: ledger.BucketAvailable},
			{AccountID: m.accounts[1], AmountMinor: 100, Bucket: ledger.BucketAvailable},
		},
	})
	if !errors.Is(err, ledger.ErrDuplicateReference) {
		t.Fatalf("expected ErrDuplicateReference for %q, got %v", ref, err)
	}
}

func (m *ledgerMachine) Check(t *rapid.T) {
	var totalMoney int64
	for _, id := range m.accounts {
		_, head, err := m.store.GetAccount(m.ctx, id)
		if err != nil {
			t.Fatalf("GetAccount(%s): %v", id, err)
		}
		if head.AvailableMinor != m.avail[id] || head.HeldMinor != m.held[id] {
			t.Fatalf("account %s drift: db=(avail=%d held=%d) model=(avail=%d held=%d)",
				id, head.AvailableMinor, head.HeldMinor, m.avail[id], m.held[id])
		}
		totalMoney += head.AvailableMinor + head.HeldMinor
	}
	if totalMoney != 0 {
		t.Fatalf("conservation of money violated: total=%d", totalMoney)
	}
	report, err := m.store.VerifyInvariants(m.ctx)
	if err != nil || !report.OK() {
		t.Fatalf("VerifyInvariants failed: %+v %v", report, err)
	}
	var outboxCount int
	if err := m.pool.QueryRow(m.ctx, `SELECT COUNT(*) FROM outbox`).Scan(&outboxCount); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outboxCount != m.outboxCnt {
		t.Fatalf("outbox count = %d, want %d", outboxCount, m.outboxCnt)
	}
}

func TestLedgerStateMachineProperties(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	store := ledger.NewStore(pool)

	rapid.Check(t, func(rt *rapid.T) {
		if _, err := pool.Exec(ctx, `TRUNCATE payments, holds, outbox, idempotency_keys, postings, journals, account_heads, accounts RESTART IDENTITY CASCADE`); err != nil {
			rt.Fatalf("reset db: %v", err)
		}

		ibans := []string{
			"ES9121000418450200051332",
			"ES7921000813610123456789",
			"DE89370400440532013000",
			"FR1420041010050500013M02606",
		}
		m := &ledgerMachine{
			ctx:      ctx,
			pool:     pool,
			store:    store,
			accounts: make([]uuid.UUID, 0, len(ibans)),
			avail:    make(map[uuid.UUID]int64, len(ibans)),
			held:     make(map[uuid.UUID]int64, len(ibans)),
		}
		for i, iban := range ibans {
			kind := ledger.AccountKindCustomer
			if i == 0 {
				kind = ledger.AccountKindSettlement
			}
			acc, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
				IBAN:          iban,
				BIC:           "CAIXESBBXXX",
				HolderName:    fmt.Sprintf("Holder %d", i),
				Kind:          kind,
				AllowNegative: i == 0,
			})
			if err != nil {
				rt.Fatalf("create account %d: %v", i, err)
			}
			m.accounts = append(m.accounts, acc.ID)
		}

		// Seed customer accounts with 500 EUR each from omnibus.
		for i := 1; i < len(m.accounts); i++ {
			ref := fmt.Sprintf("seed:%d", i)
			if _, err := store.PostJournal(ctx, ledger.JournalInput{
				Reference:   ref,
				Description: "seed",
				Postings: []ledger.PostingInput{
					{AccountID: m.accounts[0], AmountMinor: -50_000, Bucket: ledger.BucketAvailable},
					{AccountID: m.accounts[i], AmountMinor: 50_000, Bucket: ledger.BucketAvailable},
				},
			}); err != nil {
				rt.Fatalf("seed %d: %v", i, err)
			}
			m.avail[m.accounts[0]] -= 50_000
			m.avail[m.accounts[i]] += 50_000
			m.usedRefs = append(m.usedRefs, ref)
		}

		rt.Repeat(rapid.StateMachineActions(m))
	})
}

func TestHighConcurrencyCrossTransfersAndDuplicateRetries(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	store := ledger.NewStore(pool, ledger.WithMaxRetries(64))

	ibans := []string{
		"ES9121000418450200051332",
		"ES7921000813610123456789",
		"DE89370400440532013000",
		"FR1420041010050500013M02606",
		"NL91ABNA0417164300",
	}
	accs := make([]ledger.Account, len(ibans))
	for i, iban := range ibans {
		kind := ledger.AccountKindCustomer
		if i == 0 {
			kind = ledger.AccountKindSettlement
		}
		acc, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
			IBAN: iban, BIC: "CAIXESBBXXX", HolderName: fmt.Sprintf("Acc %d", i),
			Kind: kind, AllowNegative: i == 0,
		})
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		accs[i] = acc
	}
	for i := 1; i < len(accs); i++ {
		if _, err := store.PostJournal(ctx, ledger.JournalInput{
			Reference: fmt.Sprintf("init:%d", i), Description: "seed",
			Postings: []ledger.PostingInput{
				{AccountID: accs[0].ID, AmountMinor: -100_000, Bucket: ledger.BucketAvailable},
				{AccountID: accs[i].ID, AmountMinor: 100_000, Bucket: ledger.BucketAvailable},
			},
		}); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	// Launch 40 logical payments, each sent by 3 duplicate goroutines (120 total)
	// across the 4 customer accounts (half settled, half released).
	const logicalPayments = 40
	const duplicates = 3
	var wg sync.WaitGroup
	var uniqueHolds atomic.Int64
	var resolved atomic.Int64

	for p := range logicalPayments {
		payID := uuid.New()
		debtor := accs[1+(p%4)].ID
		creditor := accs[1+((p+1)%4)].ID
		settle := p%2 == 0

		for range duplicates {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := store.CreateHold(ctx, ledger.CreateHoldParams{
					PaymentID: payID, AccountID: debtor, AmountMinor: 500,
				})
				switch {
				case err == nil:
					uniqueHolds.Add(1)
				case errors.Is(err, ledger.ErrDuplicateHold):
					// Expected duplicate retry rejection.
				default:
					t.Errorf("unexpected hold err: %v", err)
					return
				}

				// Both original and duplicate callers race to resolve the hold.
				var rErr error
				if settle {
					_, rErr = store.SettleHold(ctx, ledger.SettleHoldParams{PaymentID: payID, CreditorAccountID: creditor})
				} else {
					_, rErr = store.ReleaseHold(ctx, ledger.ReleaseHoldParams{PaymentID: payID})
				}
				switch {
				case rErr == nil:
					resolved.Add(1)
				case errors.Is(rErr, ledger.ErrHoldAlreadyResolved):
				default:
					t.Errorf("unexpected resolve err: %v", rErr)
				}
			}()
		}
	}
	wg.Wait()

	if uniqueHolds.Load() != logicalPayments {
		t.Fatalf("unique holds = %d, want %d (duplicate hold created!)", uniqueHolds.Load(), logicalPayments)
	}
	if resolved.Load() != logicalPayments {
		t.Fatalf("resolved holds = %d, want %d", resolved.Load(), logicalPayments)
	}

	var sum int64
	for _, acc := range accs {
		_, head, err := store.GetAccount(ctx, acc.ID)
		if err != nil {
			t.Fatalf("GetAccount: %v", err)
		}
		if head.HeldMinor != 0 {
			t.Fatalf("account %s still has held=%d", acc.ID, head.HeldMinor)
		}
		sum += head.AvailableMinor
	}
	if sum != 0 {
		t.Fatalf("global money sum = %d, want 0", sum)
	}

	report, err := store.VerifyInvariants(ctx)
	if err != nil || !report.OK() {
		t.Fatalf("VerifyInvariants failed: %+v %v", report, err)
	}
}
