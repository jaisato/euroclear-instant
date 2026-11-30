package payments_test

import (
	"context"
	"testing"

	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestGetLedgerAuditSnapshotAndErrors(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	svc := payments.NewService(pool, ls, idempotency.NewStore(pool), iso20022.DefaultRules())

	// Empty ledger audit returns valid invariants and non-nil slices.
	empty, err := svc.GetLedgerAudit(ctx, 0)
	if err != nil {
		t.Fatalf("empty audit: %v", err)
	}
	if !empty.Invariants.OK || empty.Accounts == nil || empty.Postings == nil || empty.Holds == nil || empty.Outbox == nil || empty.Payments == nil {
		t.Fatalf("unexpected empty audit view: %+v", empty)
	}

	omnibus, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES9121000418450200051332", BIC: "CAIXESBBXXX", HolderName: "Omnibus",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("create omnibus: %v", err)
	}
	debtor, err := svc.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", HolderName: "María García López",
		Kind: ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("create debtor: %v", err)
	}
	if _, err := ls.PostJournal(ctx, ledger.JournalInput{
		Reference:   "fund-audit-1",
		Description: "Initial funding",
		Postings: []ledger.PostingInput{
			{AccountID: omnibus.ID, AmountMinor: -50_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 50_000, Bucket: ledger.BucketAvailable},
		},
	}); err != nil {
		t.Fatalf("fund debtor: %v", err)
	}

	if _, err := svc.Initiate(ctx, "idem-audit-1", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", payments.CreateRequest{
		DebtorAccountID: debtor.ID,
		CreditorIBAN:    "DE89370400440532013000",
		CreditorBIC:     "COBADEFFXXX",
		CreditorName:    "Jürgen Müller",
		AmountMinor:     12_500,
		Currency:        "EUR",
		EndToEndID:      "E2E-AUDIT-1",
		RemittanceInfo:  "Audit test",
	}); err != nil {
		t.Fatalf("initiate payment: %v", err)
	}

	view, err := svc.GetLedgerAudit(ctx, 25)
	if err != nil {
		t.Fatalf("GetLedgerAudit: %v", err)
	}
	if !view.Invariants.OK || view.Invariants.TotalPostingsSum != 0 {
		t.Fatalf("expected clean invariants, got %+v", view.Invariants)
	}
	if len(view.Accounts) != 2 || len(view.Postings) != 4 || len(view.Holds) != 1 || len(view.Outbox) != 1 || len(view.Payments) != 1 {
		t.Fatalf("unexpected audit counts: accounts=%d postings=%d holds=%d outbox=%d payments=%d",
			len(view.Accounts), len(view.Postings), len(view.Holds), len(view.Outbox), len(view.Payments))
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.GetLedgerAudit(cancelled, 10); err == nil {
		t.Fatal("expected error on cancelled context")
	}

	// Missing tables exercise query error branches cleanly on an isolated DB.
	for _, dropStmt := range []string{
		"DROP TABLE payments CASCADE",
		"DROP TABLE outbox CASCADE",
		"DROP TABLE holds CASCADE",
		"DROP TABLE postings CASCADE",
	} {
		db := pgtest.Shared(t).NewDatabase(t, true)
		if _, err := db.Exec(ctx, dropStmt); err != nil {
			t.Fatalf("%s: %v", dropStmt, err)
		}
		broken := payments.NewService(db, ledger.NewStore(db), idempotency.NewStore(db), iso20022.DefaultRules())
		if _, err := broken.GetLedgerAudit(ctx, 5); err == nil {
			t.Fatalf("expected audit error after %s", dropStmt)
		}
	}
}
