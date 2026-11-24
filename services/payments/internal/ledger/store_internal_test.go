package ledger

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestMapWriteError(t *testing.T) {
	tests := map[string]struct {
		err  error
		want error
	}{
		"serialization": {err: &pgconn.PgError{Code: pgErrSerializationFailure}, want: errRetryableConflict},
		"deadlock":      {err: &pgconn.PgError{Code: pgErrDeadlockDetected}, want: errRetryableConflict},
		"account_seq":   {err: &pgconn.PgError{Code: pgErrUniqueViolation, ConstraintName: constraintAccountSeq}, want: errRetryableConflict},
		"dup iban":      {err: &pgconn.PgError{Code: pgErrUniqueViolation, ConstraintName: constraintAccountsIBAN}, want: ErrDuplicateIBAN},
		"dup reference": {err: &pgconn.PgError{Code: pgErrUniqueViolation, ConstraintName: constraintJournalsReference}, want: ErrDuplicateReference},
		"dup hold":      {err: &pgconn.PgError{Code: pgErrUniqueViolation, ConstraintName: constraintHoldsPaymentID}, want: ErrDuplicateHold},
		"liquidity":     {err: &pgconn.PgError{Code: pgErrCheckViolation, ConstraintName: constraintLiquidity}, want: ErrInsufficientFunds},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := mapWriteError("op", tc.err); !errors.Is(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	plain := errors.New("boom")
	if got := mapWriteError("op", plain); !errors.Is(got, plain) {
		t.Fatalf("plain error not wrapped: %v", got)
	}
	if isRetryable(plain) || !isRetryable(errRetryableConflict) || !isRetryablePG(&pgconn.PgError{Code: pgErrDeadlockDetected}) {
		t.Fatal("unexpected isRetryable result")
	}
}

func TestRetryLoopExhaustionAndCancellation(t *testing.T) {
	calls := 0
	err := retryLoop(context.Background(), 3, time.Millisecond, func(context.Context) error {
		calls++
		return errRetryableConflict
	})
	if !errors.Is(err, ErrConcurrencyConflict) || calls != 3 {
		t.Fatalf("got err=%v calls=%d", err, calls)
	}

	ctx, cancel := context.WithCancel(context.Background())
	err = retryLoop(ctx, 5, time.Second, func(context.Context) error {
		cancel()
		return errRetryableConflict
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	if got := string(defaultJSON([]byte(`{"a":1}`))); got != `{"a":1}` {
		t.Fatalf("got %q", got)
	}
	if got := string(defaultJSON(nil)); got != `{}` {
		t.Fatalf("got %q", got)
	}
	if clampLimit(0) != 50 || clampLimit(10) != 10 || clampLimit(999) != 500 {
		t.Fatalf("unexpected clampLimit results")
	}
	if _, ok := checkedAdd(1<<62, 1<<62); ok {
		t.Fatal("positive overflow must be detected")
	}
	if _, ok := checkedAdd(-(1 << 62), -(1<<62)-1); ok {
		t.Fatal("negative overflow must be detected")
	}
}
