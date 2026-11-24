package ledger_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	os.Exit(code)
}

func newFixture(t *testing.T) (*pgxpool.Pool, *ledger.Store, ledger.Account, ledger.Account, ledger.Account) {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	store := ledger.NewStore(pool)

	settlement, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN:          "ES9121000418450200051332",
		BIC:           "CAIXESBBXXX",
		HolderName:    "EuroClear Settlement Omnibus",
		Kind:          ledger.AccountKindSettlement,
		AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("create settlement: %v", err)
	}
	alice, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN:       "ES7921000813610123456789",
		BIC:        "CAIXESBBXXX",
		HolderName: "Alice Garcia",
		Kind:       ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN:       "DE89370400440532013000",
		BIC:        "COBADEFFXXX",
		HolderName: "Bob Weber",
		Kind:       ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	// Fund Alice with 1000.00 EUR from the settlement omnibus account.
	_, err = store.PostJournal(ctx, ledger.JournalInput{
		Reference:   "fund:alice:init",
		Description: "Initial funding",
		Postings: []ledger.PostingInput{
			{AccountID: settlement.ID, AmountMinor: -100_000, Bucket: ledger.BucketAvailable},
			{AccountID: alice.ID, AmountMinor: 100_000, Bucket: ledger.BucketAvailable},
		},
	})
	if err != nil {
		t.Fatalf("fund alice: %v", err)
	}
	return pool, store, settlement, alice, bob
}

func TestAccountsAndValidation(t *testing.T) {
	ctx := context.Background()
	_, store, _, alice, _ := newFixture(t)

	// Lookup by ID and by IBAN (with spaces/lowercase normalised).
	gotAcc, gotHead, err := store.GetAccount(ctx, alice.ID)
	if err != nil || gotAcc.ID != alice.ID || gotHead.AvailableMinor != 100_000 || gotHead.LastSeq != 1 {
		t.Fatalf("GetAccount = %+v %+v %v", gotAcc, gotHead, err)
	}
	byIBAN, _, err := store.GetAccountByIBAN(ctx, "es79 2100 0813 6101 2345 6789")
	if err != nil || byIBAN.ID != alice.ID {
		t.Fatalf("GetAccountByIBAN = %+v %v", byIBAN, err)
	}

	if _, _, err := store.GetAccount(ctx, uuid.New()); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}
	if _, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: alice.IBAN, BIC: "CAIXESBBXXX", HolderName: "Dup", Kind: ledger.AccountKindCustomer,
	}); !errors.Is(err, ledger.ErrDuplicateIBAN) {
		t.Fatalf("expected ErrDuplicateIBAN, got %v", err)
	}
	if _, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "", BIC: "X", HolderName: "Y", Kind: ledger.AccountKind("bogus"),
	}); !errors.Is(err, ledger.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput, got %v", err)
	}
}

func TestJournalValidationAndLiquidity(t *testing.T) {
	ctx := context.Background()
	_, store, _, alice, bob := newFixture(t)

	tests := map[string]struct {
		in      ledger.JournalInput
		wantErr error
	}{
		"missing reference": {
			in: ledger.JournalInput{Postings: []ledger.PostingInput{
				{AccountID: alice.ID, AmountMinor: -10, Bucket: ledger.BucketAvailable},
				{AccountID: bob.ID, AmountMinor: 10, Bucket: ledger.BucketAvailable},
			}},
			wantErr: ledger.ErrInvalidInput,
		},
		"single posting": {
			in: ledger.JournalInput{
				Reference: "single",
				Postings:  []ledger.PostingInput{{AccountID: alice.ID, AmountMinor: -10, Bucket: ledger.BucketAvailable}},
			},
			wantErr: ledger.ErrInvalidInput,
		},
		"zero amount or invalid bucket": {
			in: ledger.JournalInput{
				Reference: "bad-bucket",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: 0, Bucket: ledger.Bucket("invalid")},
					{AccountID: bob.ID, AmountMinor: 0, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrInvalidInput,
		},
		"unbalanced": {
			in: ledger.JournalInput{
				Reference: "unbalanced",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -100, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 99, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrUnbalancedJournal,
		},
		"unknown account": {
			in: ledger.JournalInput{
				Reference: "missing-acc",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -100, Bucket: ledger.BucketAvailable},
					{AccountID: uuid.New(), AmountMinor: 100, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrAccountNotFound,
		},
		"insufficient available": {
			in: ledger.JournalInput{
				Reference: "overdraft",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -200_000, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 200_000, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrInsufficientFunds,
		},
		"insufficient held": {
			in: ledger.JournalInput{
				Reference: "over-held",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -100, Bucket: ledger.BucketHeld},
					{AccountID: bob.ID, AmountMinor: 100, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrInsufficientFunds,
		},
		"duplicate reference": {
			in: ledger.JournalInput{
				Reference: "fund:alice:init",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -100, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 100, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrDuplicateReference,
		},
		"invalid outbox rolls back tx": {
			in: ledger.JournalInput{
				Reference: "bad-outbox",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -100, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 100, Bucket: ledger.BucketAvailable},
				},
				Outbox: []ledger.OutboxEvent{{AggregateType: ""}},
			},
			wantErr: ledger.ErrInvalidInput,
		},
		"invalid outbox JSON rejected": {
			in: ledger.JournalInput{
				Reference: "bad-json",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -100, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 100, Bucket: ledger.BucketAvailable},
				},
				Outbox: []ledger.OutboxEvent{{
					AggregateType: "payment", AggregateID: "1", EventType: "Test", Payload: json.RawMessage(`{not-json`),
				}},
			},
			wantErr: ledger.ErrInvalidInput,
		},
		"int64 sum overflow rejected": {
			in: ledger.JournalInput{
				Reference: "overflow-sum",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -5_000_000_000_000_000_000, Bucket: ledger.BucketAvailable},
					{AccountID: alice.ID, AmountMinor: -5_000_000_000_000_000_000, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 5_000_000_000_000_000_000, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 5_000_000_000_000_000_000, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrInvalidInput,
		},
		"int64 balance overflow rejected": {
			in: ledger.JournalInput{
				Reference: "overflow-bal",
				Postings: []ledger.PostingInput{
					{AccountID: bob.ID, AmountMinor: -9_223_372_036_854_775_800, Bucket: ledger.BucketAvailable},
					{AccountID: alice.ID, AmountMinor: 9_223_372_036_854_775_800, Bucket: ledger.BucketAvailable},
				},
			},
			wantErr: ledger.ErrInvalidInput,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := store.PostJournal(ctx, tc.in); !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
		})
	}

	// Verify none of the rejected transactions altered balances or emitted outbox rows.
	_, head, err := store.GetAccount(ctx, alice.ID)
	if err != nil || head.AvailableMinor != 100_000 {
		t.Fatalf("alice balance altered after failed txs: %+v %v", head, err)
	}
	events, err := store.ListOutbox(ctx, 0)
	if err != nil || len(events) != 0 {
		t.Fatalf("expected 0 outbox events, got %d (%v)", len(events), err)
	}
}

func TestHoldSettleAndReleaseLifecycle(t *testing.T) {
	ctx := context.Background()
	_, store, _, alice, bob := newFixture(t)

	// 1. Hold + Settle
	pay1 := uuid.New()
	hold1, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID:   pay1,
		AccountID:   alice.ID,
		AmountMinor: 25_000,
		TraceParent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		Payload:     json.RawMessage(`{"amount":25000}`),
	})
	if err != nil {
		t.Fatalf("CreateHold 1: %v", err)
	}
	if hold1.Status != ledger.HoldStatusActive {
		t.Fatalf("status = %s", hold1.Status)
	}
	// Duplicate hold for same payment is rejected.
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: pay1, AccountID: alice.ID, AmountMinor: 100,
	}); !errors.Is(err, ledger.ErrDuplicateHold) {
		t.Fatalf("expected ErrDuplicateHold, got %v", err)
	}

	_, aliceHead, _ := store.GetAccount(ctx, alice.ID)
	if aliceHead.AvailableMinor != 75_000 || aliceHead.HeldMinor != 25_000 {
		t.Fatalf("after hold1: %+v", aliceHead)
	}

	settled, err := store.SettleHold(ctx, ledger.SettleHoldParams{
		PaymentID:         pay1,
		CreditorAccountID: bob.ID,
	})
	if err != nil || settled.Status != ledger.HoldStatusSettled || settled.ResolutionJournalID == nil {
		t.Fatalf("SettleHold = %+v %v", settled, err)
	}
	// Double resolution (settle or release) must fail.
	if _, err := store.ReleaseHold(ctx, ledger.ReleaseHoldParams{PaymentID: pay1}); !errors.Is(err, ledger.ErrHoldAlreadyResolved) {
		t.Fatalf("expected ErrHoldAlreadyResolved, got %v", err)
	}

	// 2. Hold + Release
	pay2 := uuid.New()
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: pay2, AccountID: alice.ID, AmountMinor: 10_000,
	}); err != nil {
		t.Fatalf("CreateHold 2: %v", err)
	}
	released, err := store.ReleaseHold(ctx, ledger.ReleaseHoldParams{PaymentID: pay2})
	if err != nil || released.Status != ledger.HoldStatusReleased {
		t.Fatalf("ReleaseHold = %+v %v", released, err)
	}

	gotHold, err := store.GetHold(ctx, pay2)
	if err != nil || gotHold.Status != ledger.HoldStatusReleased {
		t.Fatalf("GetHold = %+v %v", gotHold, err)
	}
	if _, err := store.GetHold(ctx, uuid.New()); !errors.Is(err, ledger.ErrHoldNotFound) {
		t.Fatalf("expected ErrHoldNotFound, got %v", err)
	}
	if _, err := store.SettleHold(ctx, ledger.SettleHoldParams{PaymentID: uuid.New(), CreditorAccountID: bob.ID}); !errors.Is(err, ledger.ErrHoldNotFound) {
		t.Fatalf("expected ErrHoldNotFound on settle, got %v", err)
	}
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{}); !errors.Is(err, ledger.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on empty CreateHold, got %v", err)
	}
	if _, err := store.SettleHold(ctx, ledger.SettleHoldParams{}); !errors.Is(err, ledger.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on empty SettleHold, got %v", err)
	}
	if _, err := store.ReleaseHold(ctx, ledger.ReleaseHoldParams{}); !errors.Is(err, ledger.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on empty ReleaseHold, got %v", err)
	}

	// Final balances: Alice 750.00 available / 0 held; Bob 250.00 available.
	_, aliceHead, _ = store.GetAccount(ctx, alice.ID)
	_, bobHead, _ := store.GetAccount(ctx, bob.ID)
	if aliceHead.AvailableMinor != 75_000 || aliceHead.HeldMinor != 0 || bobHead.AvailableMinor != 25_000 {
		t.Fatalf("final heads alice=%+v bob=%+v", aliceHead, bobHead)
	}

	// Check postings listing, descending seq order, pagination and outbox ordering.
	postings, err := store.ListPostings(ctx, alice.ID, 0, -1)
	if err != nil || len(postings) != 8 {
		t.Fatalf("alice postings = %d (%v)", len(postings), err)
	}
	for i := 1; i < len(postings); i++ {
		if postings[i-1].AccountSeq <= postings[i].AccountSeq {
			t.Fatalf("postings not descending: seq[%d]=%d seq[%d]=%d", i-1, postings[i-1].AccountSeq, i, postings[i].AccountSeq)
		}
	}
	page, err := store.ListPostings(ctx, alice.ID, 3, 2)
	if err != nil || len(page) != 3 || page[0].AccountSeq != postings[2].AccountSeq {
		t.Fatalf("paginated postings = %+v (%v)", page, err)
	}
	// Invalid JSON payload rejected on CreateHold / SettleHold / ReleaseHold.
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: uuid.New(), AccountID: alice.ID, AmountMinor: 10, Payload: json.RawMessage(`{bad`),
	}); !errors.Is(err, ledger.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on bad hold JSON, got %v", err)
	}
	if _, err := store.SettleHold(ctx, ledger.SettleHoldParams{
		PaymentID: uuid.New(), CreditorAccountID: bob.ID, Payload: json.RawMessage(`{bad`),
	}); !errors.Is(err, ledger.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on bad settle JSON, got %v", err)
	}
	if _, err := store.ReleaseHold(ctx, ledger.ReleaseHoldParams{
		PaymentID: uuid.New(), Payload: json.RawMessage(`{bad`),
	}); !errors.Is(err, ledger.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput on bad release JSON, got %v", err)
	}
	events, err := store.ListOutbox(ctx, 10)
	if err != nil || len(events) != 4 {
		t.Fatalf("outbox events = %d (%v)", len(events), err)
	}
	wantTypes := []string{"FundsReserved", "PaymentSettled", "FundsReserved", "PaymentReverted"}
	for i, want := range wantTypes {
		if events[i].EventType != want {
			t.Errorf("outbox[%d].EventType = %q, want %q", i, events[i].EventType, want)
		}
	}

	report, err := store.VerifyInvariants(ctx)
	if err != nil || !report.OK() {
		t.Fatalf("invariants failed: %+v %v", report, err)
	}
}

func TestDatabaseTriggersEnforceImmutabilityAndZeroSum(t *testing.T) {
	ctx := context.Background()
	pool, store, _, alice, _ := newFixture(t)

	// 1. Direct SQL UPDATE/DELETE on postings and journals must be rejected by triggers.
	if _, err := pool.Exec(ctx, `UPDATE postings SET amount_minor = 1`); err == nil {
		t.Fatal("UPDATE on postings must be forbidden")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM postings`); err == nil {
		t.Fatal("DELETE on postings must be forbidden")
	}
	if _, err := pool.Exec(ctx, `UPDATE journals SET description = 'tampered'`); err == nil {
		t.Fatal("UPDATE on journals must be forbidden")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM journals`); err == nil {
		t.Fatal("DELETE on journals must be forbidden")
	}

	// 2. Direct SQL insert of an unbalanced journal must fail at COMMIT (deferred constraint trigger).
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	jID := uuid.New()
	if _, err := tx.Exec(ctx, `INSERT INTO journals (id, reference, description) VALUES ($1, 'sql-unbal', 'test')`, jID); err != nil {
		t.Fatalf("insert journal: %v", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO postings (journal_id, account_id, account_seq, amount_minor, bucket)
		VALUES ($1, $2, 99, 500, 'available')
	`, jID, alice.ID); err != nil {
		t.Fatalf("insert single posting: %v", err)
	}
	if err := tx.Commit(ctx); err == nil {
		t.Fatal("unbalanced single-posting journal must fail at COMMIT")
	}

	// 3. Direct SQL insert of 2 postings that don't sum to zero must also fail at COMMIT.
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	jID2 := uuid.New()
	_, _ = tx2.Exec(ctx, `INSERT INTO journals (id, reference, description) VALUES ($1, 'sql-unbal-2', 'test')`, jID2)
	_, _ = tx2.Exec(ctx, `INSERT INTO postings (journal_id, account_id, account_seq, amount_minor, bucket) VALUES ($1, $2, 98, 500, 'available')`, jID2, alice.ID)
	_, _ = tx2.Exec(ctx, `INSERT INTO postings (journal_id, account_id, account_seq, amount_minor, bucket) VALUES ($1, $2, 99, -400, 'available')`, jID2, alice.ID)
	if err := tx2.Commit(ctx); err == nil {
		t.Fatal("unbalanced two-posting journal must fail at COMMIT")
	}

	// 3b. Direct SQL insert of a 0-posting journal must fail at COMMIT (trg_journals_balanced).
	tx0, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx0: %v", err)
	}
	if _, err := tx0.Exec(ctx, `INSERT INTO journals (id, reference, description) VALUES ($1, 'sql-empty', 'test')`, uuid.New()); err != nil {
		t.Fatalf("insert empty journal: %v", err)
	}
	if err := tx0.Commit(ctx); err == nil {
		t.Fatal("0-posting journal must fail at COMMIT")
	}

	// 4. VerifyInvariants detects direct tampering of account_heads.
	if _, err := pool.Exec(ctx, `UPDATE account_heads SET available_minor = available_minor + 1 WHERE account_id = $1`, alice.ID); err != nil {
		t.Fatalf("tamper account_heads: %v", err)
	}
	report, err := store.VerifyInvariants(ctx)
	if err != nil {
		t.Fatalf("VerifyInvariants: %v", err)
	}
	if report.OK() || report.MismatchedAccountHeads != 1 {
		t.Fatalf("expected MismatchedAccountHeads=1, got %+v", report)
	}
}

func TestOptimisticConcurrencyRetryAndHoldRace(t *testing.T) {
	ctx := context.Background()
	pool, _, _, alice, bob := newFixture(t)
	store := ledger.NewStore(pool, ledger.WithMaxRetries(32))

	// 20 concurrent transfers of 10.00 EUR from Alice to Bob (Alice has 1000.00 EUR).
	const workers = 20
	var wg sync.WaitGroup
	var succeeded atomic.Int64
	errs := make(chan error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := store.PostJournal(ctx, ledger.JournalInput{
				Reference:   fmt.Sprintf("conc:%d", idx),
				Description: "concurrent transfer",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -1_000, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 1_000, Bucket: ledger.BucketAvailable},
				},
			})
			if err != nil {
				errs <- err
				return
			}
			succeeded.Add(1)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent PostJournal failed: %v", err)
	}
	if succeeded.Load() != workers {
		t.Fatalf("succeeded = %d, want %d", succeeded.Load(), workers)
	}

	// Concurrent SettleHold vs ReleaseHold on the same payment: exactly one wins.
	payID := uuid.New()
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: payID, AccountID: alice.ID, AmountMinor: 5_000,
	}); err != nil {
		t.Fatalf("CreateHold: %v", err)
	}
	var resWG sync.WaitGroup
	var winners, alreadyResolved atomic.Int64
	resWG.Add(2)
	go func() {
		defer resWG.Done()
		_, err := store.SettleHold(ctx, ledger.SettleHoldParams{PaymentID: payID, CreditorAccountID: bob.ID})
		switch {
		case err == nil:
			winners.Add(1)
		case errors.Is(err, ledger.ErrHoldAlreadyResolved):
			alreadyResolved.Add(1)
		default:
			t.Errorf("unexpected settle err: %v", err)
		}
	}()
	go func() {
		defer resWG.Done()
		_, err := store.ReleaseHold(ctx, ledger.ReleaseHoldParams{PaymentID: payID})
		switch {
		case err == nil:
			winners.Add(1)
		case errors.Is(err, ledger.ErrHoldAlreadyResolved):
			alreadyResolved.Add(1)
		default:
			t.Errorf("unexpected release err: %v", err)
		}
	}()
	resWG.Wait()
	if winners.Load() != 1 || alreadyResolved.Load() != 1 {
		t.Fatalf("race winners=%d alreadyResolved=%d", winners.Load(), alreadyResolved.Load())
	}

	// Double SettleHold with a second active hold present: loser must get
	// ErrHoldAlreadyResolved (never ErrDuplicateReference or ErrInsufficientFunds).
	otherHold := uuid.New()
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: otherHold, AccountID: alice.ID, AmountMinor: 5_000,
	}); err != nil {
		t.Fatalf("CreateHold other: %v", err)
	}
	payDouble := uuid.New()
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: payDouble, AccountID: alice.ID, AmountMinor: 5_000,
	}); err != nil {
		t.Fatalf("CreateHold double: %v", err)
	}
	var dblWG sync.WaitGroup
	var dblWin, dblDup atomic.Int64
	for range 2 {
		dblWG.Add(1)
		go func() {
			defer dblWG.Done()
			_, err := store.SettleHold(ctx, ledger.SettleHoldParams{PaymentID: payDouble, CreditorAccountID: bob.ID})
			switch {
			case err == nil:
				dblWin.Add(1)
			case errors.Is(err, ledger.ErrHoldAlreadyResolved):
				dblDup.Add(1)
			default:
				t.Errorf("unexpected double settle err: %v", err)
			}
		}()
	}
	dblWG.Wait()
	if dblWin.Load() != 1 || dblDup.Load() != 1 {
		t.Fatalf("double settle win=%d dup=%d", dblWin.Load(), dblDup.Load())
	}

	// Bidirectional Alice <-> Bob concurrent transfers must never deadlock.
	var biWG sync.WaitGroup
	biErrs := make(chan error, 20)
	for i := range 10 {
		biWG.Add(2)
		go func(idx int) {
			defer biWG.Done()
			_, err := store.PostJournal(ctx, ledger.JournalInput{
				Reference: fmt.Sprintf("a2b:%d", idx), Description: "a->b",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -100, Bucket: ledger.BucketAvailable},
					{AccountID: bob.ID, AmountMinor: 100, Bucket: ledger.BucketAvailable},
				},
			})
			if err != nil {
				biErrs <- err
			}
		}(i)
		go func(idx int) {
			defer biWG.Done()
			_, err := store.PostJournal(ctx, ledger.JournalInput{
				Reference: fmt.Sprintf("b2a:%d", idx), Description: "b->a",
				Postings: []ledger.PostingInput{
					{AccountID: bob.ID, AmountMinor: -100, Bucket: ledger.BucketAvailable},
					{AccountID: alice.ID, AmountMinor: 100, Bucket: ledger.BucketAvailable},
				},
			})
			if err != nil {
				biErrs <- err
			}
		}(i)
	}
	biWG.Wait()
	close(biErrs)
	for err := range biErrs {
		t.Errorf("bidirectional transfer failed: %v", err)
	}

	// Concurrent overdraft race: Bob tries 10 concurrent debits of 100 EUR
	// (only ~2-3 can succeed), balance must stay >= 0.
	_, bobBefore, _ := store.GetAccount(ctx, bob.ID)
	expectedWins := bobBefore.AvailableMinor / 10_000
	var odWG sync.WaitGroup
	var odWins, odDeclines atomic.Int64
	for i := range 10 {
		odWG.Add(1)
		go func(idx int) {
			defer odWG.Done()
			_, err := store.PostJournal(ctx, ledger.JournalInput{
				Reference: fmt.Sprintf("od:%d", idx), Description: "overdraft race",
				Postings: []ledger.PostingInput{
					{AccountID: bob.ID, AmountMinor: -10_000, Bucket: ledger.BucketAvailable},
					{AccountID: alice.ID, AmountMinor: 10_000, Bucket: ledger.BucketAvailable},
				},
			})
			switch {
			case err == nil:
				odWins.Add(1)
			case errors.Is(err, ledger.ErrInsufficientFunds):
				odDeclines.Add(1)
			default:
				t.Errorf("unexpected overdraft err: %v", err)
			}
		}(i)
	}
	odWG.Wait()
	if odWins.Load() != expectedWins || odWins.Load()+odDeclines.Load() != 10 {
		t.Fatalf("overdraft race wins=%d (want %d) declines=%d", odWins.Load(), expectedWins, odDeclines.Load())
	}

	report, err := store.VerifyInvariants(ctx)
	if err != nil || !report.OK() {
		t.Fatalf("invariants after concurrency test: %+v %v", report, err)
	}
}

func TestErrorPathsAndCancelledContext(t *testing.T) {
	ctx := context.Background()
	pool, store, _, alice, _ := newFixture(t)

	// SettleHold against unknown creditor fails cleanly and leaves hold active.
	payID := uuid.New()
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: payID, AccountID: alice.ID, AmountMinor: 1_000,
	}); err != nil {
		t.Fatalf("CreateHold: %v", err)
	}
	if _, err := store.SettleHold(ctx, ledger.SettleHoldParams{
		PaymentID: payID, CreditorAccountID: uuid.New(),
	}); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}

	// CreateHold with insufficient funds fails cleanly.
	if _, err := store.CreateHold(ctx, ledger.CreateHoldParams{
		PaymentID: uuid.New(), AccountID: alice.ID, AmountMinor: 500_000,
	}); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}

	// Exhaust retries with WithMaxRetries(1) under heavy contention.
	strict := ledger.NewStore(pool, ledger.WithMaxRetries(1))
	var conflicts atomic.Int64
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, err := strict.PostJournal(ctx, ledger.JournalInput{
				Reference:   fmt.Sprintf("strict:%d", idx),
				Description: "contention",
				Postings: []ledger.PostingInput{
					{AccountID: alice.ID, AmountMinor: -10, Bucket: ledger.BucketAvailable},
					{AccountID: alice.ID, AmountMinor: 10, Bucket: ledger.BucketAvailable},
				},
			})
			if errors.Is(err, ledger.ErrConcurrencyConflict) {
				conflicts.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if conflicts.Load() == 0 {
		t.Log("no conflict triggered with 24 goroutines (non-fatal)")
	}

	// Cancelled context propagates errors from every Store method.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	if _, err := store.CreateAccount(cancelled, ledger.CreateAccountParams{
		IBAN: "FR1420041010050500013M02606", BIC: "BNPAFRPPXXX", HolderName: "C", Kind: ledger.AccountKindCustomer,
	}); err == nil {
		t.Fatal("CreateAccount must fail on cancelled ctx")
	}
	if _, _, err := store.GetAccount(cancelled, alice.ID); err == nil {
		t.Fatal("GetAccount must fail on cancelled ctx")
	}
	if _, err := store.GetHold(cancelled, payID); err == nil {
		t.Fatal("GetHold must fail on cancelled ctx")
	}
	if _, err := store.ListPostings(cancelled, alice.ID, 10, 0); err == nil {
		t.Fatal("ListPostings must fail on cancelled ctx")
	}
	if _, err := store.ListOutbox(cancelled, 10); err == nil {
		t.Fatal("ListOutbox must fail on cancelled ctx")
	}
	if _, err := store.VerifyInvariants(cancelled); err == nil {
		t.Fatal("VerifyInvariants must fail on cancelled ctx")
	}
	if _, err := store.PostJournal(cancelled, ledger.JournalInput{
		Reference: "cancel",
		Postings: []ledger.PostingInput{
			{AccountID: alice.ID, AmountMinor: -10, Bucket: ledger.BucketAvailable},
			{AccountID: alice.ID, AmountMinor: 10, Bucket: ledger.BucketAvailable},
		},
	}); err == nil {
		t.Fatal("PostJournal must fail on cancelled ctx")
	}
}
