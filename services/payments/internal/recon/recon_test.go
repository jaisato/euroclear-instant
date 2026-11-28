package recon_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/recon"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	os.Exit(code)
}

type stubFetcher struct {
	stmt banksim.Camt053Statement
	err  error
}

func (f stubFetcher) FetchStatement(context.Context) (banksim.Camt053Statement, error) {
	return f.stmt, f.err
}

func TestReconciliationCleanAndAllFourBreakClasses(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	svc := payments.NewService(pool, ls, idempotency.NewStore(pool), iso20022.DefaultRules())

	omnibus, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES9121000418450200051332", BIC: "CAIXESBBXXX", HolderName: "Omnibus",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("omnibus: %v", err)
	}
	debtor, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", HolderName: "Alice Garcia",
		Kind: ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("debtor: %v", err)
	}
	if _, err := ls.PostJournal(ctx, ledger.JournalInput{
		Reference: "fund-recon", Description: "Initial liquidity",
		Postings: []ledger.PostingInput{
			{AccountID: omnibus.ID, AmountMinor: -100_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 100_000, Bucket: ledger.BucketAvailable},
		},
	}); err != nil {
		t.Fatalf("fund: %v", err)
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
		_ = json.Unmarshal(res.Body, &p)
		return p
	}

	// Payment 1: settled in both ledger & bank (clean).
	p1 := initiate("E2E-R1", "k-r1", 10_000)
	if _, err := svc.SettlePayment(ctx, p1.ID, omnibus.ID, "ACCP", ""); err != nil {
		t.Fatalf("settle p1: %v", err)
	}

	// Verify empty-history LatestReport before any run.
	cleanEngine := recon.NewEngine(pool, ls, stubFetcher{
		stmt: banksim.Camt053Statement{
			GeneratedAt: time.Now().UTC(),
			EntryCount:  1,
			TotalMinor:  10_000,
			Currency:    "EUR",
			Entries: []banksim.StatementEntry{{
				UETR: p1.UETR.String(), EndToEndID: p1.EndToEndID, AmountMinor: 10_000, Currency: "EUR",
			}},
		},
	})
	initialRep, err := cleanEngine.LatestReport(ctx)
	if err != nil || initialRep.LatestRun != nil || !initialRep.Liquidity.InvariantsOK || initialRep.Liquidity.CustomerAvailableMinor != 90_000 {
		t.Fatalf("initial report = %+v err=%v", initialRep, err)
	}

	// 1. Clean run -> 0 breaks, StatusClean.
	repClean, err := cleanEngine.RunOnce(ctx)
	if err != nil || repClean.LatestRun == nil || repClean.LatestRun.Status != recon.StatusClean || len(repClean.Breaks) != 0 {
		t.Fatalf("clean run = %+v err=%v", repClean, err)
	}

	// 2. Introduce all 6 break classes:
	//    - p2 settled in ledger but missing in bank (missing_in_bank)
	//    - p3 settled in ledger with 5,000 but bank shows 5,100 (amount_mismatch)
	//    - p4 uncertain in ledger (active hold) but bank shows ACCP (status_mismatch)
	//    - ghostUETR settled in bank but absent in ledger (missing_in_ledger)
	//    - p1 duplicated in bank statement (duplicate_in_bank)
	//    - malformed UETR with non-zero amount in bank statement (malformed_entry)
	p2 := initiate("E2E-R2", "k-r2", 8_000)
	_, _ = svc.SettlePayment(ctx, p2.ID, omnibus.ID, "ACCP", "")
	p3 := initiate("E2E-R3", "k-r3", 5_000)
	_, _ = svc.SettlePayment(ctx, p3.ID, omnibus.ID, "ACCP", "")
	p4 := initiate("E2E-R4", "k-r4", 7_000)
	_, _ = svc.MarkUncertain(ctx, p4.ID, "TM01", "")
	ghostUETR := uuid.New()

	breakEngine := recon.NewEngine(pool, ls, stubFetcher{
		stmt: banksim.Camt053Statement{
			GeneratedAt: time.Now().UTC(),
			EntryCount:  6,
			TotalMinor:  35_100,
			Currency:    "EUR",
			Entries: []banksim.StatementEntry{
				{UETR: p1.UETR.String(), EndToEndID: p1.EndToEndID, AmountMinor: 10_000, Currency: "EUR"},
				{UETR: p1.UETR.String(), EndToEndID: p1.EndToEndID, AmountMinor: 10_000, Currency: "EUR"},
				{UETR: p3.UETR.String(), EndToEndID: p3.EndToEndID, AmountMinor: 5_100, Currency: "EUR"},
				{UETR: p3.UETR.String(), EndToEndID: p3.EndToEndID, AmountMinor: 5_100, Currency: "EUR"},
				{UETR: p4.UETR.String(), EndToEndID: p4.EndToEndID, AmountMinor: 7_000, Currency: "EUR"},
				{UETR: ghostUETR.String(), EndToEndID: "E2E-GHOST", AmountMinor: 2_000, Currency: "EUR"},
				{UETR: "not-a-valid-uuid", EndToEndID: "E2E-MALFORMED-1", AmountMinor: 1_000, Currency: "EUR"},
				{UETR: "also-not-a-uuid", EndToEndID: "E2E-MALFORMED-2", AmountMinor: 500, Currency: "USD"},
			},
		},
	})

	repBreaks, err := breakEngine.RunOnce(ctx)
	if err != nil {
		t.Fatalf("break run: %v", err)
	}
	if repBreaks.LatestRun.Status != recon.StatusBreaksFound || len(repBreaks.Breaks) != 8 {
		t.Fatalf("expected 8 breaks, got status=%s len=%d", repBreaks.LatestRun.Status, len(repBreaks.Breaks))
	}
	// Verify 24/7 liquidity: 100,000 - (10k + 8k + 5k settled) - 7k held = 70,000 avail, 7,000 held, 1 active hold, 1 uncertain.
	liq := repBreaks.Liquidity
	if liq.CustomerAvailableMinor != 70_000 || liq.CustomerHeldMinor != 7_000 || liq.ActiveHoldsCount != 1 || liq.ActiveHoldsMinor != 7_000 || liq.UncertainPaymentsCount != 1 || !liq.InvariantsOK {
		t.Fatalf("unexpected 24/7 liquidity: %+v", liq)
	}

	seen := map[string]bool{}
	for _, b := range repBreaks.Breaks {
		seen[b.BreakType] = true
	}
	for _, want := range []string{
		recon.BreakMissingInBank,
		recon.BreakMissingInLedger,
		recon.BreakAmountMismatch,
		recon.BreakStatusMismatch,
		recon.BreakDuplicateInBank,
		recon.BreakMalformedEntry,
	} {
		if !seen[want] {
			t.Fatalf("missing expected break type %s in %+v", want, repBreaks.Breaks)
		}
	}

	// Verify HTTP handler GET /v1/reconciliation/report and POST /v1/reconciliation/run.
	h := recon.NewHandler(breakEngine, "test", nil)
	for _, path := range []string{"/livez", "/readyz", "/v1/info", "/v1/reconciliation/report"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/reconciliation/run", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /v1/reconciliation/run = %d %s", rec.Code, rec.Body.String())
	}

	// Upstream camt.053 failure returns sanitized 502 AND persists a truncated StatusFailed audit row!
	longErr := "secret-internal-host:8080 " + strings.Repeat("x", 300)
	errEngine := recon.NewEngine(pool, ls, stubFetcher{err: errors.New(longErr)})
	errH := recon.NewHandler(errEngine, "test", nil)
	rec = httptest.NewRecorder()
	errH.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/reconciliation/run", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("upstream fail status = %d", rec.Code)
	}
	if body := rec.Body.String(); body == "" || strings.Contains(body, "secret-internal-host") {
		t.Fatalf("502 leaked internal error detail: %s", body)
	}
	afterFail, err := errEngine.LatestReport(ctx)
	if err != nil || afterFail.LatestRun == nil || afterFail.LatestRun.Status != recon.StatusFailed {
		t.Fatalf("expected persisted StatusFailed run, got %+v err=%v", afterFail.LatestRun, err)
	}

	// Nil dependency guards & sanitized 500 on internal errors (not 502).
	var nilEng *recon.Engine
	if _, err := nilEng.LiquidityPosition(ctx); err == nil {
		t.Fatal("expected nil engine liquidity error")
	}
	if _, err := nilEng.RunOnce(ctx); err == nil {
		t.Fatal("expected nil engine RunOnce error")
	}
	if _, err := nilEng.LatestReport(ctx); err == nil {
		t.Fatal("expected nil engine LatestReport error")
	}
	if _, err := recon.NewEngine(pool, ls, nil).RunOnce(ctx); err == nil {
		t.Fatal("expected nil fetcher error")
	}
	nilH := recon.NewHandler(nilEng, "test", nil)
	rec = httptest.NewRecorder()
	nilH.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/reconciliation/report", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("nil engine report status = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	nilH.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/reconciliation/run", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("nil engine run status = %d, want 500", rec.Code)
	}

	// Cancelled client request exits cleanly without 5xx.
	cCtx, cCancel := context.WithCancel(ctx)
	cCancel()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/reconciliation/report", nil).WithContext(cCtx))
	if _, err := breakEngine.LiquidityPosition(cCtx); err == nil {
		t.Fatal("expected cancelled liquidity error")
	}
	if _, err := breakEngine.RunOnce(cCtx); err == nil {
		t.Fatal("expected cancelled RunOnce error")
	}
	unmigrated := pgtest.Shared(t).NewDatabase(t, false)
	badEng := recon.NewEngine(unmigrated, ledger.NewStore(unmigrated), stubFetcher{})
	if _, err := badEng.LiquidityPosition(ctx); err == nil {
		t.Fatal("expected unmigrated DB error")
	}

	// Targeted missing-table errors cover persistRun, listRecentRuns, and listBreaksForRun error branches.
	dropRunsDB := pgtest.Shared(t).NewDatabase(t, true)
	_, _ = dropRunsDB.Exec(ctx, "DROP TABLE reconciliation_breaks, reconciliation_runs")
	dropRunsEng := recon.NewEngine(dropRunsDB, ledger.NewStore(dropRunsDB), stubFetcher{})
	if _, err := dropRunsEng.RunOnce(ctx); err == nil {
		t.Fatal("expected persistRun error when reconciliation_runs missing")
	}
	if _, err := dropRunsEng.LatestReport(ctx); err == nil {
		t.Fatal("expected listRecentRuns error when reconciliation_runs missing")
	}

	dropBreaksDB := pgtest.Shared(t).NewDatabase(t, true)
	dropBreaksEng := recon.NewEngine(dropBreaksDB, ledger.NewStore(dropBreaksDB), stubFetcher{
		stmt: banksim.Camt053Statement{
			Entries: []banksim.StatementEntry{{UETR: uuid.NewString(), EndToEndID: "E2E-X", AmountMinor: 100}},
		},
	})
	if _, err := dropBreaksEng.RunOnce(ctx); err != nil {
		t.Fatalf("seed run before drop breaks: %v", err)
	}
	_, _ = dropBreaksDB.Exec(ctx, "DROP TABLE reconciliation_breaks")
	if _, err := dropBreaksEng.RunOnce(ctx); err == nil {
		t.Fatal("expected insert break error when reconciliation_breaks missing")
	}
	if _, err := dropBreaksEng.LatestReport(ctx); err == nil {
		t.Fatal("expected listBreaksForRun error when reconciliation_breaks missing")
	}

	dropPostingsDB := pgtest.Shared(t).NewDatabase(t, true)
	_, _ = dropPostingsDB.Exec(ctx, "DROP TABLE postings CASCADE")
	dropPostEng := recon.NewEngine(dropPostingsDB, ledger.NewStore(dropPostingsDB), stubFetcher{})
	if _, err := dropPostEng.RunOnce(ctx); err == nil {
		t.Fatal("expected VerifyInvariantsTx error when postings missing")
	}
}
