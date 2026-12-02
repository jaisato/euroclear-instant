package payments_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/sanctions"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	os.Exit(code)
}

func newServiceFixture(t *testing.T) (*payments.Service, *ledger.Store, ledger.Account) {
	t.Helper()
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	is := idempotency.NewStore(pool)
	svc := payments.NewService(pool, ls, is, iso20022.DefaultRules())

	omnibus, err := svc.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN:          "ES9121000418450200051332",
		BIC:           "CAIXESBBXXX",
		HolderName:    "Omnibus",
		Kind:          ledger.AccountKindSettlement,
		AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("create omnibus: %v", err)
	}
	debtor, err := svc.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN:       "ES7921000813610123456789",
		BIC:        "CAIXESBBXXX",
		HolderName: "Alicia Peña",
		Kind:       ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("create debtor: %v", err)
	}
	if _, err := ls.PostJournal(ctx, ledger.JournalInput{
		Reference:   "seed:debtor",
		Description: "seed",
		Postings: []ledger.PostingInput{
			{AccountID: omnibus.ID, AmountMinor: -50_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 50_000, Bucket: ledger.BucketAvailable},
		},
	}); err != nil {
		t.Fatalf("seed debtor: %v", err)
	}
	return svc, ls, debtor
}

func TestInitiateReplayConflictAndLedgerView(t *testing.T) {
	ctx := context.Background()
	svc, ls, debtor := newServiceFixture(t)

	req := payments.CreateRequest{
		DebtorAccountID: debtor.ID,
		CreditorIBAN:    "DE89 3704 0044 0532 0130 00",
		CreditorBIC:     "cobadeffxxx",
		CreditorName:    "Bob Weber GmbH",
		AmountMinor:     12_500,
		EndToEndID:      "E2E-PAY-001",
		RemittanceInfo:  "Invoice 42",
	}

	// 1. First initiation succeeds with 201 and Replay=false.
	res, err := svc.Initiate(ctx, "key-001", "00-trace-01", req)
	if err != nil || res.StatusCode != http.StatusCreated || res.Replay {
		t.Fatalf("Initiate = %+v %v", res, err)
	}
	var created payments.Payment
	if err := json.Unmarshal(res.Body, &created); err != nil {
		t.Fatalf("decode payment: %v", err)
	}
	if created.Status != payments.StatusReserved || created.AmountMinor != 12_500 || created.CreditorIBAN != "DE89370400440532013000" {
		t.Fatalf("created = %+v", created)
	}

	// 2. Identical retry replays stored response without double-holding funds.
	replay, err := svc.Initiate(ctx, "key-001", "", req)
	if err != nil || !replay.Replay || replay.StatusCode != http.StatusCreated {
		t.Fatalf("replay = %+v %v", replay, err)
	}
	var replayed payments.Payment
	if err := json.Unmarshal(replay.Body, &replayed); err != nil || replayed != created {
		t.Fatalf("replayed = %+v (err=%v), want %+v", replayed, err, created)
	}

	// 3. Same key with mutated payload returns ErrKeyConflict (HTTP 422).
	mutated := req
	mutated.AmountMinor = 99_999
	if _, err := svc.Initiate(ctx, "key-001", "", mutated); !errors.Is(err, idempotency.ErrKeyConflict) {
		t.Fatalf("expected ErrKeyConflict, got %v", err)
	}

	// 4. Different key with same EndToEndId returns ErrDuplicateEndToEndID (HTTP 409).
	if _, err := svc.Initiate(ctx, "key-002", "", req); !errors.Is(err, idempotency.ErrDuplicateEndToEndID) {
		t.Fatalf("expected ErrDuplicateEndToEndID, got %v", err)
	}

	// 5. Insufficient funds fails and aborts the idempotency claim cleanly.
	overdraft := req
	overdraft.AmountMinor = 90_000
	overdraft.EndToEndID = "E2E-OVERDRAFT"
	if _, err := svc.Initiate(ctx, "key-overdraft", "", overdraft); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}
	// Because the claim was aborted, the same key can be retried with an affordable amount.
	overdraft.AmountMinor = 5_000
	if res2, err := svc.Initiate(ctx, "key-overdraft", "", overdraft); err != nil || res2.Replay {
		t.Fatalf("retry after abort failed: %+v %v", res2, err)
	}

	// 6. GetPayment & GetAccountLedger reflect both holds (125 + 50 = 175 EUR held; 325 EUR available).
	loaded, err := svc.GetPayment(ctx, created.ID)
	if err != nil || loaded.ID != created.ID {
		t.Fatalf("GetPayment = %+v %v", loaded, err)
	}
	if _, err := svc.GetPayment(ctx, uuid.New()); !errors.Is(err, payments.ErrPaymentNotFound) {
		t.Fatalf("expected ErrPaymentNotFound, got %v", err)
	}

	view, err := svc.GetAccountLedger(ctx, debtor.ID, 10, 0)
	if err != nil {
		t.Fatalf("GetAccountLedger: %v", err)
	}
	if view.Balance.AvailableMinor != 32_500 || view.Balance.HeldMinor != 17_500 || len(view.Postings) != 5 {
		t.Fatalf("unexpected ledger view: %+v (postings=%d)", view.Balance, len(view.Postings))
	}
	if _, err := svc.GetAccountLedger(ctx, uuid.New(), 10, 0); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("expected ErrAccountNotFound, got %v", err)
	}

	report, err := ls.VerifyInvariants(ctx)
	if err != nil || !report.OK() {
		t.Fatalf("invariants failed: %+v %v", report, err)
	}
}

func TestValidationErrors(t *testing.T) {
	ctx := context.Background()
	svc, _, debtor := newServiceFixture(t)

	// CreateAccount validation.
	for _, p := range []ledger.CreateAccountParams{
		{IBAN: "BAD", BIC: "CAIXESBBXXX", HolderName: "A", Kind: ledger.AccountKindCustomer},
		{IBAN: "DE89370400440532013000", BIC: "BAD", HolderName: "A", Kind: ledger.AccountKindCustomer},
		{IBAN: "DE89370400440532013000", BIC: "COBADEFFXXX", HolderName: "", Kind: ledger.AccountKindCustomer},
	} {
		if _, err := svc.CreateAccount(ctx, p); !errors.Is(err, payments.ErrValidation) {
			t.Errorf("CreateAccount(%+v) = %v, want ErrValidation", p, err)
		}
	}

	base := func() payments.CreateRequest {
		return payments.CreateRequest{
			DebtorAccountID: debtor.ID,
			CreditorIBAN:    "DE89370400440532013000",
			CreditorBIC:     "COBADEFFXXX",
			CreditorName:    "Bob",
			AmountMinor:     1_000,
			Currency:        "EUR",
			EndToEndID:      "E2E-1",
		}
	}

	if _, err := svc.Initiate(ctx, "", "", base()); !errors.Is(err, payments.ErrValidation) {
		t.Fatalf("missing key: got %v", err)
	}

	mutations := []func(*payments.CreateRequest){
		func(r *payments.CreateRequest) { r.DebtorAccountID = uuid.Nil },
		func(r *payments.CreateRequest) { r.Currency = "USD" },
		func(r *payments.CreateRequest) { r.AmountMinor = 0 },
		func(r *payments.CreateRequest) { r.AmountMinor = 200_000_00 },
		func(r *payments.CreateRequest) { r.CreditorIBAN = "BAD" },
		func(r *payments.CreateRequest) { r.CreditorBIC = "BAD" },
		func(r *payments.CreateRequest) { r.CreditorName = "" },
		func(r *payments.CreateRequest) { r.EndToEndID = "/bad" },
		func(r *payments.CreateRequest) { r.RemittanceInfo = strings.Repeat("a", 141) },
		func(r *payments.CreateRequest) { r.CreditorIBAN = debtor.IBAN },
	}
	for i, m := range mutations {
		r := base()
		m(&r)
		if _, err := svc.Initiate(ctx, "k", "", r); !errors.Is(err, payments.ErrValidation) {
			t.Errorf("mutation %d: got %v, want ErrValidation", i, err)
		}
	}
	unknownDebtor := base()
	unknownDebtor.DebtorAccountID = uuid.New()
	if _, err := svc.Initiate(ctx, "k", "", unknownDebtor); !errors.Is(err, ledger.ErrAccountNotFound) {
		t.Fatalf("unknown debtor: got %v", err)
	}
}

func TestConcurrentInitiateSameKeyAndDistinctPayments(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	is := idempotency.NewStore(pool)
	svc := payments.NewService(pool, ls, is, iso20022.DefaultRules())

	omnibus, _ := svc.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES9121000418450200051332", BIC: "CAIXESBBXXX", HolderName: "Omnibus",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	debtor, _ := svc.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", HolderName: "Alice", Kind: ledger.AccountKindCustomer,
	})
	_, _ = ls.PostJournal(ctx, ledger.JournalInput{
		Reference: "seed:conc", Description: "seed",
		Postings: []ledger.PostingInput{
			{AccountID: omnibus.ID, AmountMinor: -100_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 100_000, Bucket: ledger.BucketAvailable},
		},
	})

	// 1. 10 goroutines send the exact same Idempotency-Key -> exactly 1 hold created.
	req := payments.CreateRequest{
		DebtorAccountID: debtor.ID,
		CreditorIBAN:    "DE89370400440532013000",
		CreditorBIC:     "COBADEFFXXX",
		CreditorName:    "Bob",
		AmountMinor:     2_000,
		EndToEndID:      "E2E-SAME-KEY",
	}
	var wg sync.WaitGroup
	var createdCount atomic.Int64
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := svc.Initiate(ctx, "same-key", "", req)
			switch {
			case err == nil && !res.Replay:
				createdCount.Add(1)
			case err == nil && res.Replay, errors.Is(err, idempotency.ErrInProgress):
			default:
				t.Errorf("unexpected err: %v", err)
			}
		}()
	}
	wg.Wait()
	if createdCount.Load() != 1 {
		t.Fatalf("expected exactly 1 creation for same key, got %d", createdCount.Load())
	}

	// 2. Even after idempotency key expires/deleted, reusing the same EndToEndId
	// hits payments_debtor_account_id_end_to_end_id_key and returns ErrDuplicateEndToEndID.
	_, _ = pool.Exec(ctx, `DELETE FROM idempotency_keys`)
	if _, err := svc.Initiate(ctx, "fresh-key-after-expiry", "", req); !errors.Is(err, idempotency.ErrDuplicateEndToEndID) {
		t.Fatalf("expected ErrDuplicateEndToEndID after expiry, got %v", err)
	}

	// 3. 12 concurrent distinct payments on the same debtor trigger RunInTx retries cleanly.
	var wg2 sync.WaitGroup
	for i := range 12 {
		wg2.Add(1)
		go func(idx int) {
			defer wg2.Done()
			r := req
			r.AmountMinor = 1_000
			r.EndToEndID = fmt.Sprintf("E2E-CONC-%d", idx)
			if _, err := svc.Initiate(ctx, fmt.Sprintf("key-conc-%d", idx), "", r); err != nil {
				t.Errorf("concurrent payment %d failed: %v", idx, err)
			}
		}(i)
	}
	wg2.Wait()

	_, head, _ := ls.GetAccount(ctx, debtor.ID)
	if head.HeldMinor != 14_000 || head.AvailableMinor != 86_000 {
		t.Fatalf("unexpected head after concurrent holds: %+v", head)
	}
	report, err := ls.VerifyInvariants(ctx)
	if err != nil || !report.OK() {
		t.Fatalf("invariants failed: %+v %v", report, err)
	}
}

type stubSanctionsChecker struct {
	fn func(ctx context.Context, iban string) (sanctions.Result, error)
}

func (s stubSanctionsChecker) CheckIBAN(ctx context.Context, iban string) (sanctions.Result, error) {
	return s.fn(ctx, iban)
}

func TestInitiateSanctionsScreeningDecisions(t *testing.T) {
	ctx := context.Background()
	svc, ls, debtor := newServiceFixture(t)

	var mode string
	svc.WithSanctions(stubSanctionsChecker{fn: func(_ context.Context, iban string) (sanctions.Result, error) {
		switch mode {
		case "unscreened_debtor":
			return sanctions.Result{Decision: sanctions.DecisionClear, Hit: false}, nil
		case "block_debtor":
			if iban == debtor.IBAN {
				return sanctions.Result{Decision: sanctions.DecisionBlocked, MatchedEntryID: "EU.1", Hit: true}, nil
			}
		case "block_creditor":
			if iban == debtor.IBAN {
				return sanctions.Result{Decision: sanctions.DecisionClear, Hit: true}, nil
			}
			if iban == "DE89370400440532013000" {
				return sanctions.Result{Decision: sanctions.DecisionBlocked, MatchedEntryID: "EU.2", Hit: true}, nil
			}
		case "review":
			return sanctions.Result{Decision: sanctions.DecisionReview, MatchedEntryID: "EU.3", Hit: true}, nil
		case "unavailable":
			return sanctions.Result{}, sanctions.ErrUnavailable
		case "unavailable_creditor":
			if iban == debtor.IBAN {
				return sanctions.Result{Decision: sanctions.DecisionClear, Hit: true}, nil
			}
			return sanctions.Result{}, sanctions.ErrUnavailable
		case "canceled":
			return sanctions.Result{}, context.Canceled
		}
		return sanctions.Result{Decision: sanctions.DecisionClear, Hit: iban == debtor.IBAN}, nil
	}})

	req := payments.CreateRequest{
		DebtorAccountID: debtor.ID,
		CreditorIBAN:    "DE89370400440532013000",
		CreditorBIC:     "COBADEFFXXX",
		CreditorName:    "Bob",
		AmountMinor:     1_000,
		EndToEndID:      "E2E-SANC-1",
	}

	mode = "unscreened_debtor"
	if _, err := svc.Initiate(ctx, "k-s0", "", req); !errors.Is(err, payments.ErrSanctionsUnavailable) {
		t.Fatalf("unscreened_debtor = %v", err)
	}
	mode = "block_debtor"
	if _, err := svc.Initiate(ctx, "k-s1", "", req); !errors.Is(err, payments.ErrSanctionsBlocked) {
		t.Fatalf("block_debtor = %v", err)
	}
	mode = "block_creditor"
	if _, err := svc.Initiate(ctx, "k-s2", "", req); !errors.Is(err, payments.ErrSanctionsBlocked) {
		t.Fatalf("block_creditor = %v", err)
	}
	mode = "unavailable"
	if _, err := svc.Initiate(ctx, "k-s3", "", req); !errors.Is(err, payments.ErrSanctionsUnavailable) {
		t.Fatalf("unavailable = %v", err)
	}
	mode = "unavailable_creditor"
	if _, err := svc.Initiate(ctx, "k-s3b", "", req); !errors.Is(err, payments.ErrSanctionsUnavailable) {
		t.Fatalf("unavailable_creditor = %v", err)
	}
	mode = "canceled"
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.Initiate(cancelCtx, "k-s4", "", req); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled = %v", err)
	}

	// REVIEW does not auto-block the instant payment rail.
	mode = "review"
	res, err := svc.Initiate(ctx, "k-s5", "", req)
	if err != nil || res.StatusCode != http.StatusCreated {
		t.Fatalf("review = %+v err=%v", res, err)
	}

	_, head, _ := ls.GetAccount(ctx, debtor.ID)
	if head.HeldMinor != 1_000 {
		t.Fatalf("expected only 1 hold (1000 minor), got held=%d", head.HeldMinor)
	}
}

func TestPaymentLifecycleTransitionsIdempotencyAndGuards(t *testing.T) {
	ctx := context.Background()
	svc, ls, debtor := newServiceFixture(t)

	settlement, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES6621000418401234567891", BIC: "CAIXESBBXXX", HolderName: "SCT Inst Clearing",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("create settlement: %v", err)
	}

	initiate := func(e2e, key string, amt int64) payments.Payment {
		res, err := svc.Initiate(ctx, key, "", payments.CreateRequest{
			DebtorAccountID: debtor.ID,
			CreditorIBAN:    "DE89370400440532013000",
			CreditorBIC:     "COBADEFFXXX",
			CreditorName:    "Bob",
			AmountMinor:     amt,
			EndToEndID:      e2e,
		})
		if err != nil {
			t.Fatalf("initiate %s: %v", e2e, err)
		}
		var p payments.Payment
		if err := json.Unmarshal(res.Body, &p); err != nil {
			t.Fatalf("unmarshal %s: %v", e2e, err)
		}
		return p
	}

	// 1. reserved -> uncertain (idempotent) -> settled (idempotent); cannot revert or downgrade.
	p1 := initiate("E2E-LIFE-1", "k-life-1", 4_000)
	u1, err := svc.MarkUncertain(ctx, p1.ID, "TM01", "")
	if err != nil || u1.Status != payments.StatusUncertain {
		t.Fatalf("MarkUncertain = %+v %v", u1, err)
	}
	u1Again, err := svc.MarkUncertain(ctx, p1.ID, "TM01", "")
	if err != nil || u1Again.Status != payments.StatusUncertain {
		t.Fatalf("idempotent MarkUncertain = %+v %v", u1Again, err)
	}
	s1, err := svc.SettlePayment(ctx, p1.ID, settlement.ID, "ACCP", "")
	if err != nil || s1.Status != payments.StatusSettled {
		t.Fatalf("SettlePayment = %+v %v", s1, err)
	}
	s1Again, err := svc.SettlePayment(ctx, p1.ID, settlement.ID, "ACCP", "")
	if err != nil || s1Again.Status != payments.StatusSettled {
		t.Fatalf("idempotent SettlePayment = %+v %v", s1Again, err)
	}
	if _, err := svc.RevertPayment(ctx, p1.ID, "RJCT", ""); !errors.Is(err, payments.ErrInvalidTransition) {
		t.Fatalf("revert settled = %v, want ErrInvalidTransition", err)
	}
	if _, err := svc.MarkUncertain(ctx, p1.ID, "TM01", ""); !errors.Is(err, payments.ErrInvalidTransition) {
		t.Fatalf("uncertain settled = %v, want ErrInvalidTransition", err)
	}

	// 2. reserved -> reverted (idempotent); cannot settle or mark uncertain.
	p2 := initiate("E2E-LIFE-2", "k-life-2", 6_000)
	r2, err := svc.RevertPayment(ctx, p2.ID, "AC04", "")
	if err != nil || r2.Status != payments.StatusReverted {
		t.Fatalf("RevertPayment = %+v %v", r2, err)
	}
	r2Again, err := svc.RevertPayment(ctx, p2.ID, "AC04", "")
	if err != nil || r2Again.Status != payments.StatusReverted {
		t.Fatalf("idempotent RevertPayment = %+v %v", r2Again, err)
	}
	if _, err := svc.SettlePayment(ctx, p2.ID, settlement.ID, "ACCP", ""); !errors.Is(err, payments.ErrInvalidTransition) {
		t.Fatalf("settle reverted = %v, want ErrInvalidTransition", err)
	}
	if _, err := svc.MarkUncertain(ctx, p2.ID, "TM01", ""); !errors.Is(err, payments.ErrInvalidTransition) {
		t.Fatalf("uncertain reverted = %v, want ErrInvalidTransition", err)
	}

	// 2b. reserved -> uncertain -> reverted (pacs.028 resolved RJCT).
	p3 := initiate("E2E-LIFE-3", "k-life-3", 2_500)
	if _, err := svc.MarkUncertain(ctx, p3.ID, "TM01", "00-trace-3"); err != nil {
		t.Fatalf("MarkUncertain p3 = %v", err)
	}
	if r3, err := svc.RevertPayment(ctx, p3.ID, "RJCT", "00-trace-3"); err != nil || r3.Status != payments.StatusReverted {
		t.Fatalf("RevertPayment p3 = %+v %v", r3, err)
	}

	// Verify outbox events were recorded once per transition (not duplicated on retries).
	outboxEvents, err := ls.ListOutbox(ctx, 50)
	if err != nil {
		t.Fatalf("list outbox: %v", err)
	}
	counts := map[string]int{}
	for _, ev := range outboxEvents {
		if ev.AggregateID == p1.ID.String() || ev.AggregateID == p2.ID.String() || ev.AggregateID == p3.ID.String() {
			counts[ev.AggregateID+":"+ev.EventType]++
		}
	}
	for _, key := range []string{
		p1.ID.String() + ":PaymentUncertain",
		p1.ID.String() + ":PaymentSettled",
		p2.ID.String() + ":PaymentReverted",
		p3.ID.String() + ":PaymentUncertain",
		p3.ID.String() + ":PaymentReverted",
	} {
		if counts[key] != 1 {
			t.Fatalf("outbox count[%s] = %d, want 1", key, counts[key])
		}
	}

	// 3. Input validation and not-found checks.
	if _, err := svc.SettlePayment(ctx, uuid.Nil, settlement.ID, "", ""); !errors.Is(err, payments.ErrValidation) {
		t.Fatalf("nil id settle = %v", err)
	}
	if _, err := svc.RevertPayment(ctx, uuid.Nil, "", ""); !errors.Is(err, payments.ErrValidation) {
		t.Fatalf("nil id revert = %v", err)
	}
	if _, err := svc.MarkUncertain(ctx, uuid.Nil, "", ""); !errors.Is(err, payments.ErrValidation) {
		t.Fatalf("nil id uncertain = %v", err)
	}
	if _, err := svc.SettlePayment(ctx, uuid.New(), settlement.ID, "", ""); !errors.Is(err, payments.ErrPaymentNotFound) {
		t.Fatalf("missing settle = %v", err)
	}

	// Verify accounting invariants: debtor started at 50,000, paid 4,000, reverted 6,000 -> 46,000 avail, 0 held.
	_, dHead, _ := ls.GetAccount(ctx, debtor.ID)
	_, sHead, _ := ls.GetAccount(ctx, settlement.ID)
	if dHead.AvailableMinor != 46_000 || dHead.HeldMinor != 0 || sHead.AvailableMinor != 4_000 {
		t.Fatalf("balances mismatch: debtor=%+v settlement=%+v", dHead, sHead)
	}
	report, err := ls.VerifyInvariants(ctx)
	if err != nil || !report.OK() {
		t.Fatalf("invariants failed: %+v %v", report, err)
	}
}

func TestEnsureSettlementAccountCreatesAndReusesOmnibus(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	svc := payments.NewService(pool, ledger.NewStore(pool), idempotency.NewStore(pool), iso20022.DefaultRules())

	first, err := svc.EnsureSettlementAccount(ctx)
	if err != nil || first == uuid.Nil {
		t.Fatalf("first EnsureSettlementAccount = %v, %v", first, err)
	}
	second, err := svc.EnsureSettlementAccount(ctx)
	if err != nil || second != first {
		t.Fatalf("second EnsureSettlementAccount = %v, want %v (err=%v)", second, first, err)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.EnsureSettlementAccount(cancelledCtx); err == nil {
		t.Fatal("expected error with cancelled context")
	}
}
