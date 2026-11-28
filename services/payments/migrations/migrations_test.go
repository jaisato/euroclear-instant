package migrations_test

import (
	"context"
	"os"
	"testing"

	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
	"github.com/jaisato/euroclear-instant/services/payments/migrations"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	os.Exit(code)
}

func TestUpAndDownAreIdempotent(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, false)

	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatalf("first Up: %v", err)
	}
	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatalf("second Up must be idempotent: %v", err)
	}

	var count int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*)
		  FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name IN (
		       'accounts','account_heads','journals','postings',
		       'holds','outbox','idempotency_keys','payments',
		       'sanctions_runs','sanctions_audit','fraud_alerts',
		       'reconciliation_runs','reconciliation_breaks'
		   )
	`).Scan(&count); err != nil {
		t.Fatalf("query tables: %v", err)
	}
	if count != 13 {
		t.Fatalf("expected 13 tables, got %d", count)
	}

	if err := migrations.DownTo(ctx, pool, 0); err != nil {
		t.Fatalf("DownTo(0): %v", err)
	}
	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatalf("re-apply Up after DownTo(0): %v", err)
	}

	// Verify sanctions_audit append-only immutability trigger.
	if _, err := pool.Exec(ctx, `
		INSERT INTO accounts (id, iban, bic, holder_name, kind)
		VALUES ('00000000-0000-0000-0000-000000000001', 'ES7921000813610123456789', 'CAIXESBBXXX', 'Alice', 'customer');
		INSERT INTO sanctions_runs (id, source_uri, source_sha256, entries_count, accounts_screened, hits_count, status)
		VALUES ('00000000-0000-0000-0000-000000000002', 'embedded://sample', repeat('a', 64), 1, 1, 0, 'completed');
		INSERT INTO sanctions_audit (run_id, account_id, iban_hash, decision, score)
		VALUES ('00000000-0000-0000-0000-000000000002', '00000000-0000-0000-0000-000000000001', repeat('b', 64), 'clear', 0.0);
	`); err != nil {
		t.Fatalf("seed sanctions audit: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sanctions_audit SET decision = 'blocked'`); err == nil {
		t.Fatal("expected UPDATE on sanctions_audit to be blocked by immutability trigger")
	}
	if _, err := pool.Exec(ctx, `DELETE FROM sanctions_audit`); err == nil {
		t.Fatal("expected DELETE on sanctions_audit to be blocked by immutability trigger")
	}
}

func TestNilPoolAndCancelledContextReturnError(t *testing.T) {
	if err := migrations.Up(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil pool")
	}

	pool := pgtest.Shared(t).NewDatabase(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := migrations.Up(ctx, pool); err == nil {
		t.Fatal("expected error for cancelled context")
	}
}
