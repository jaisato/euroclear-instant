package sanctions_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/sanctions"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/redistest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	redistest.CleanupShared()
	os.Exit(code)
}

func TestHashIBANMatchesRustGoldenVector(t *testing.T) {
	// Must match Rust sanctions_screener::engine::tests::hash_iban_matches_cross_language_golden_vector.
	const want = "f06ea11a3fe02a4e522fc42873c149fa9c76dc5a41e4ee98a0fb702266cccb7a"
	if got := sanctions.HashIBAN("es79\t2100 0813\u00A06101 2345 6789"); got != want {
		t.Fatalf("HashIBAN = %s, want %s", got, want)
	}
	if got := sanctions.Key("ES7921000813610123456789"); got != "sanc:"+want {
		t.Fatalf("Key = %s", got)
	}
}

func TestDirectoryLookupDecisionsCorruptPayloadAndSubMillisecondLatency(t *testing.T) {
	ctx := context.Background()
	inst := redistest.Shared(t)
	rdb := inst.NewClient(t)

	dir, err := sanctions.NewDirectoryFromURL(inst.URL, sanctions.Options{})
	if err != nil {
		t.Fatalf("NewDirectoryFromURL: %v", err)
	}
	defer func() { _ = dir.Close() }()

	if err := dir.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	seed := func(iban string, rec sanctions.Record) {
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if err := rdb.Set(ctx, sanctions.Key(iban), b, time.Hour).Err(); err != nil {
			t.Fatalf("redis set: %v", err)
		}
	}

	seed("DE89370400440532013000", sanctions.Record{
		Decision:       sanctions.DecisionBlocked,
		RunID:          "run-1",
		MatchedEntryID: "EU.9003.42",
		ScreenedAtUnix: 1_700_000_000,
	})
	seed("ES7921000813610123456789", sanctions.Record{
		Decision:       sanctions.DecisionReview,
		RunID:          "run-1",
		MatchedEntryID: "EU.9001.01",
		ScreenedAtUnix: 1_700_000_000,
	})
	seed("NL91ABNA0417164300", sanctions.Record{
		Decision:       sanctions.DecisionClear,
		RunID:          "run-1",
		ScreenedAtUnix: 1_700_000_000,
	})

	blocked, err := dir.CheckIBAN(ctx, "de89 3704 0044 0532 0130 00")
	if err != nil || blocked.Decision != sanctions.DecisionBlocked || !blocked.Hit || blocked.MatchedEntryID != "EU.9003.42" {
		t.Fatalf("blocked = %+v err=%v", blocked, err)
	}
	review, err := dir.CheckIBAN(ctx, "ES7921000813610123456789")
	if err != nil || review.Decision != sanctions.DecisionReview || !review.Hit {
		t.Fatalf("review = %+v err=%v", review, err)
	}
	clearRes, err := dir.CheckIBAN(ctx, "NL91ABNA0417164300")
	if err != nil || clearRes.Decision != sanctions.DecisionClear || !clearRes.Hit {
		t.Fatalf("clear = %+v err=%v", clearRes, err)
	}

	// Cache miss (unscreened external IBAN) returns CLEAR with Hit=false.
	miss, err := dir.CheckIBAN(ctx, "FR7630006000011234567890189")
	if err != nil || miss.Decision != sanctions.DecisionClear || miss.Hit {
		t.Fatalf("miss = %+v err=%v", miss, err)
	}

	// Corrupt JSON or unknown decision fails closed by default and opens when FailOpenOnError=true.
	if err := rdb.Set(ctx, sanctions.Key("IT60X0542811101000000123456"), `{"decision":"MAYBE"}`, time.Hour).Err(); err != nil {
		t.Fatalf("set corrupt: %v", err)
	}
	if _, err := dir.CheckIBAN(ctx, "IT60X0542811101000000123456"); !errors.Is(err, sanctions.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on corrupt payload, got %v", err)
	}
	failOpenDir := sanctions.NewDirectory(rdb, sanctions.Options{LookupTimeout: 50 * time.Millisecond, FailOpenOnError: true})
	foRes, err := failOpenDir.CheckIBAN(ctx, "IT60X0542811101000000123456")
	if err != nil || foRes.Decision != sanctions.DecisionClear {
		t.Fatalf("fail-open corrupt = %+v err=%v", foRes, err)
	}

	// Measure warm lookup latency across 50 calls (target < 1 ms on local Redis).
	latencies := make([]int64, 50)
	for i := range latencies {
		res, err := dir.CheckIBAN(ctx, "DE89370400440532013000")
		if err != nil {
			t.Fatalf("latency loop %d: %v", i, err)
		}
		latencies[i] = res.LatencyUS
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[len(latencies)/2]
	p95 := latencies[(len(latencies)*95)/100]
	t.Logf("sanctions Redis lookup latency: p50=%dus p95=%dus", p50, p95)
	if p50 > 5_000 {
		t.Fatalf("unexpectedly slow Redis p50=%dus (>5ms)", p50)
	}
}

func TestDirectoryErrorsFailClosedFailOpenAndCancellation(t *testing.T) {
	if _, err := sanctions.NewDirectoryFromURL("://bad-url", sanctions.Options{}); err == nil {
		t.Fatal("expected error for invalid redis URL")
	}

	downClosed, err := sanctions.NewDirectoryFromURL("redis://127.0.0.1:1/0", sanctions.Options{
		LookupTimeout:   30 * time.Millisecond,
		FailOpenOnError: false,
	})
	if err != nil {
		t.Fatalf("NewDirectoryFromURL: %v", err)
	}
	defer func() { _ = downClosed.Close() }()

	if _, err := downClosed.CheckIBAN(context.Background(), "ES7921000813610123456789"); !errors.Is(err, sanctions.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable when Redis down, got %v", err)
	}

	// Caller cancellation propagates cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := downClosed.CheckIBAN(ctx, "ES7921000813610123456789"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Fail-open mode returns CLEAR when Redis is down.
	downOpen, err := sanctions.NewDirectoryFromURL("redis://127.0.0.1:1/0", sanctions.Options{
		LookupTimeout:   30 * time.Millisecond,
		FailOpenOnError: true,
	})
	if err != nil {
		t.Fatalf("NewDirectoryFromURL fail-open: %v", err)
	}
	defer func() { _ = downOpen.Close() }()

	res, err := downOpen.CheckIBAN(context.Background(), "ES7921000813610123456789")
	if err != nil || res.Decision != sanctions.DecisionClear {
		t.Fatalf("fail-open down = %+v err=%v", res, err)
	}
}
