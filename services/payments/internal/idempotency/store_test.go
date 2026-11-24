package idempotency_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	os.Exit(code)
}

func TestClaimReplayConflictAndAbort(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	store := idempotency.NewStore(pool)

	hash1 := idempotency.HashRequest([]byte(`{"amount":1000}`))
	hash2 := idempotency.HashRequest([]byte(`{"amount":2000}`))

	// Invalid inputs rejected.
	if _, err := store.Claim(ctx, idempotency.ClaimParams{}); !errors.Is(err, idempotency.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput, got %v", err)
	}

	// 1. Fresh claim succeeds with Replay=false.
	res, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope:       "payment:acc1",
		Key:         "idem-1",
		EndToEndID:  "E2E-1",
		RequestHash: hash1,
	})
	if err != nil || res.Replay {
		t.Fatalf("first claim = %+v %v", res, err)
	}

	// 2. Concurrent duplicate while still incomplete returns ErrInProgress.
	if _, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope: "payment:acc1", Key: "idem-1", EndToEndID: "E2E-1", RequestHash: hash1,
	}); !errors.Is(err, idempotency.ErrInProgress) {
		t.Fatalf("expected ErrInProgress, got %v", err)
	}

	// 3. Same key with different hash returns ErrKeyConflict (422).
	if _, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope: "payment:acc1", Key: "idem-1", EndToEndID: "E2E-1", RequestHash: hash2,
	}); !errors.Is(err, idempotency.ErrKeyConflict) {
		t.Fatalf("expected ErrKeyConflict, got %v", err)
	}

	// 4. Different key with same EndToEndId in same scope returns ErrDuplicateEndToEndID (409).
	if _, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope: "payment:acc1", Key: "idem-2", EndToEndID: "E2E-1", RequestHash: hash1,
	}); !errors.Is(err, idempotency.ErrDuplicateEndToEndID) {
		t.Fatalf("expected ErrDuplicateEndToEndID, got %v", err)
	}

	// 5. Same EndToEndId in a different scope (different debtor) is allowed.
	resOther, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope: "payment:acc2", Key: "idem-other", EndToEndID: "E2E-1", RequestHash: hash1,
	})
	if err != nil || resOther.Replay {
		t.Fatalf("different scope claim failed: %+v %v", resOther, err)
	}
	if err := store.Abort(ctx, "payment:acc2", "idem-other"); err != nil {
		t.Fatalf("abort: %v", err)
	}

	// 6. CompleteTx commits stored response, then replay returns exact status & body.
	payID := uuid.New()
	body := json.RawMessage(`{"id":"` + payID.String() + `"}`)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := idempotency.CompleteTx(ctx, tx, "payment:acc1", "idem-1", http.StatusCreated, body, &payID); err != nil {
		t.Fatalf("CompleteTx: %v", err)
	}
	// Completing a second time fails.
	if err := idempotency.CompleteTx(ctx, tx, "payment:acc1", "idem-1", http.StatusCreated, body, &payID); err == nil {
		t.Fatal("second CompleteTx must fail")
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	replay, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope: "payment:acc1", Key: "idem-1", EndToEndID: "E2E-1", RequestHash: hash1,
	})
	if err != nil || !replay.Replay || replay.StatusCode != http.StatusCreated {
		t.Fatalf("replay = %+v %v", replay, err)
	}
	var gotBody map[string]string
	if err := json.Unmarshal(replay.ResponseBody, &gotBody); err != nil || gotBody["id"] != payID.String() {
		t.Fatalf("replay body = %s (%v)", replay.ResponseBody, err)
	}
	if replay.PaymentID == nil || *replay.PaymentID != payID {
		t.Fatalf("replay paymentID = %v, want %v", replay.PaymentID, payID)
	}

	// 7. Expired entries and stale incomplete claims are reclaimed automatically.
	if _, err := pool.Exec(ctx, `UPDATE idempotency_keys SET expires_at = now() - interval '1 second' WHERE key = 'idem-1'`); err != nil {
		t.Fatalf("expire key: %v", err)
	}
	reclaimed, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope: "payment:acc1", Key: "idem-1", EndToEndID: "E2E-1", RequestHash: hash2, TTL: 500 * time.Microsecond,
	})
	if err != nil || reclaimed.Replay {
		t.Fatalf("expired key should be reclaimed: %+v %v", reclaimed, err)
	}
	// Backdate created_at to simulate a crashed in-flight worker -> reclaimed.
	if _, err := pool.Exec(ctx, `UPDATE idempotency_keys SET created_at = now() - interval '5 minutes' WHERE key = 'idem-1'`); err != nil {
		t.Fatalf("backdate claim: %v", err)
	}
	staleReclaimed, err := store.Claim(ctx, idempotency.ClaimParams{
		Scope: "payment:acc1", Key: "idem-1", EndToEndID: "E2E-1", RequestHash: hash2, StaleAfter: time.Minute,
	})
	if err != nil || staleReclaimed.Replay {
		t.Fatalf("stale incomplete claim should be reclaimed: %+v %v", staleReclaimed, err)
	}

	// Cancelled context returns errors.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.Claim(cancelled, idempotency.ClaimParams{
		Scope: "payment:acc1", Key: "idem-c", RequestHash: hash1,
	}); err == nil {
		t.Fatal("expected error on cancelled Claim")
	}
	if err := store.Abort(cancelled, "payment:acc1", "idem-c"); err == nil {
		t.Fatal("expected error on cancelled Abort")
	}
}
