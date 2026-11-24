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
		   AND table_name IN ('accounts','account_heads','journals','postings','holds','outbox','idempotency_keys','payments')
	`).Scan(&count); err != nil {
		t.Fatalf("query tables: %v", err)
	}
	if count != 8 {
		t.Fatalf("expected 8 tables, got %d", count)
	}

	if err := migrations.DownTo(ctx, pool, 0); err != nil {
		t.Fatalf("DownTo(0): %v", err)
	}
	if err := migrations.Up(ctx, pool); err != nil {
		t.Fatalf("re-apply Up after DownTo(0): %v", err)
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
