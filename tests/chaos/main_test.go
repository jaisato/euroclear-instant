package main

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUniqueRefsDeterministicHashAndLength(t *testing.T) {
	k1, e1, err := uniqueRefs("1796247124-123456", 9999)
	if err != nil {
		t.Fatalf("uniqueRefs: %v", err)
	}
	_, e2, err := uniqueRefs("1796247125-123456", 9999)
	if err != nil {
		t.Fatalf("uniqueRefs 2: %v", err)
	}
	if len(e1) > 35 || len(e2) > 35 {
		t.Fatalf("EndToEndId too long: %q (%d)", e1, len(e1))
	}
	if e1 == e2 {
		t.Fatalf("expected distinct hashed EndToEndIds for different timestamps, got %q", e1)
	}
	if k1 != "idem-"+e1 {
		t.Fatalf("unexpected idempotency key: %q vs %q", k1, e1)
	}
}

func TestConfigValidationRejectsNaNAndZeroIntervals(t *testing.T) {
	base := config{
		accountsJSON:      `["10000000-0000-4000-8000-000000000001"]`,
		transfers:         10,
		concurrency:       2,
		duplicateRatio:    0.25,
		max5xxRatio:       0.001,
		faultWaves:        true,
		faultWaveInterval: time.Second,
		httpTimeout:       time.Second,
	}
	cases := []struct {
		name   string
		mutate func(*config)
	}{
		{"nan duplicateRatio", func(c *config) { c.duplicateRatio = math.NaN() }},
		{"nan max5xxRatio", func(c *config) { c.max5xxRatio = math.NaN() }},
		{"zero faultWaveInterval", func(c *config) { c.faultWaveInterval = 0 }},
		{"zero httpTimeout", func(c *config) { c.httpTimeout = 0 }},
		{"blank debtor id", func(c *config) { c.accountsJSON = `["  "]` }},
	}
	for _, tc := range cases {
		cfg := base
		tc.mutate(&cfg)
		var buf bytes.Buffer
		if _, err := runChaos(context.Background(), cfg, &buf); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestRunChaosConcurrentDuplicates503RetryFaultWavesAndToxiproxy(t *testing.T) {
	var (
		mu             sync.Mutex
		seen           = map[string]string{}
		inFlight       = map[string]bool{}
		faultModes     []string
		toxicAdded     atomic.Bool
		toxicDeletes   atomic.Int32
		nextIDCounter  atomic.Int64
		simulate409Hit atomic.Bool
		injected503    atomic.Bool
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		// Inject one transient 503 on the very first request to verify idempotent retry recovery.
		if injected503.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}

		mu.Lock()
		if id, ok := seen[key]; ok {
			mu.Unlock()
			w.Header().Set("Idempotent-Replay", "true")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(paymentResponse{ID: id, Status: "reserved"})
			return
		}
		if inFlight[key] {
			mu.Unlock()
			simulate409Hit.Store(true)
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(problemResponse{Code: "idempotency_in_progress"})
			return
		}
		inFlight[key] = true
		mu.Unlock()

		time.Sleep(15 * time.Millisecond)

		id := "pay-" + string(rune('a'+nextIDCounter.Add(1)%26)) + "-" + key
		mu.Lock()
		seen[key] = id
		delete(inFlight, key)
		mu.Unlock()

		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(paymentResponse{ID: id, Status: "reserved"})
	}))
	defer apiSrv.Close()

	bankSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]any
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		if m, ok := p["mode"].(string); ok {
			faultModes = append(faultModes, m)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer bankSrv.Close()

	toxiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/proxies/redis/toxics") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPost:
			toxicAdded.Store(true)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			toxicDeletes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer toxiSrv.Close()

	outPath := filepath.Join(t.TempDir(), "chaos-report.json")
	var out bytes.Buffer
	report, err := runChaos(context.Background(), config{
		apiURL:            apiSrv.URL,
		bankSimURL:        bankSrv.URL,
		toxiproxyURL:      toxiSrv.URL,
		toxiproxyProxy:    "redis",
		accountsJSON:      `["10000000-0000-4000-8000-000000000001","10000000-0000-4000-8000-000000000002"]`,
		outJSON:           outPath,
		runID:             "unit1",
		transfers:         20,
		concurrency:       6,
		duplicateRatio:    0.5,
		max5xxRatio:       0.05,
		faultWaves:        true,
		faultWaveInterval: 15 * time.Millisecond,
		httpTimeout:       2 * time.Second,
	}, &out)
	if err != nil {
		t.Fatalf("runChaos failed: %v\noutput:\n%s", err, out.String())
	}
	if !report.OK {
		t.Fatalf("expected report.OK=true, got %+v", report)
	}
	if !simulate409Hit.Load() {
		t.Fatal("expected at least one deterministic 409 idempotency_in_progress race")
	}
	if report.Server5xxErrors != 1 {
		t.Fatalf("expected 1 retried 503 recorded, got %d", report.Server5xxErrors)
	}
	if report.CreatedPayments != 20 || report.DuplicateStorms != 10 || report.DuplicateReplaysVerified != 10 {
		t.Fatalf("unexpected counts: %+v", report)
	}
	if !toxicAdded.Load() || toxicDeletes.Load() < 2 {
		t.Fatalf("expected pre-clean + post-clean toxiproxy deletes (added=%v deletes=%d)", toxicAdded.Load(), toxicDeletes.Load())
	}
	mu.Lock()
	lastMode := ""
	if len(faultModes) > 0 {
		lastMode = faultModes[len(faultModes)-1]
	}
	mu.Unlock()
	if lastMode != "accept" {
		t.Fatalf("expected bank-simulator restored to accept, got last mode %q (%v)", lastMode, faultModes)
	}
}

func TestRunChaosDetectsSplitBrainAndMissingReplayHeader(t *testing.T) {
	// 1. Split-brain distinct IDs for same Idempotency-Key.
	var seq atomic.Int64
	splitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(paymentResponse{
			ID:     "distinct-" + string(rune('a'+seq.Add(1))),
			Status: "reserved",
		})
	}))
	defer splitSrv.Close()

	var out bytes.Buffer
	report, err := runChaos(context.Background(), config{
		apiURL:         splitSrv.URL,
		accountsJSON:   `["10000000-0000-4000-8000-000000000001"]`,
		runID:          "split",
		transfers:      4,
		concurrency:    2,
		duplicateRatio: 1.0,
		max5xxRatio:    0.001,
		faultWaves:     false,
		httpTimeout:    2 * time.Second,
	}, &out)
	if err == nil || report.OK || report.SplitBrainErrors == 0 {
		t.Fatalf("expected split-brain failure, got report=%+v err=%v", report, err)
	}

	// 2. Both legs return 201 with same ID, but omit Idempotent-Replay: true header.
	noReplayHdrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(paymentResponse{
			ID:     "same-" + r.Header.Get("Idempotency-Key"),
			Status: "reserved",
		})
	}))
	defer noReplayHdrSrv.Close()

	report2, err2 := runChaos(context.Background(), config{
		apiURL:         noReplayHdrSrv.URL,
		accountsJSON:   `["10000000-0000-4000-8000-000000000001"]`,
		runID:          "nohdr",
		transfers:      4,
		concurrency:    2,
		duplicateRatio: 1.0,
		max5xxRatio:    0.001,
		faultWaves:     false,
		httpTimeout:    2 * time.Second,
	}, &out)
	if err2 == nil || report2.OK || report2.ReplayHeaderErrors == 0 {
		t.Fatalf("expected ReplayHeaderErrors > 0, got report=%+v err=%v", report2, err2)
	}
}
