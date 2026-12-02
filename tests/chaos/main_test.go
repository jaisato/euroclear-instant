package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestUniqueRefsCharsetAndLength(t *testing.T) {
	k, e2e, err := uniqueRefs("ci_run-2026/12/02!@#", 9999)
	if err != nil {
		t.Fatalf("uniqueRefs: %v", err)
	}
	if len(e2e) > 35 {
		t.Fatalf("EndToEndId too long: %q (%d)", e2e, len(e2e))
	}
	if k != "idem-"+e2e {
		t.Fatalf("unexpected idempotency key: %q vs %q", k, e2e)
	}
}

func TestRunChaosConcurrentDuplicatesFaultWavesAndToxiproxy(t *testing.T) {
	var (
		mu             sync.Mutex
		seen           = map[string]string{}
		inFlight       = map[string]bool{}
		faultModes     []string
		toxicAdded     atomic.Bool
		toxicRemoved   atomic.Bool
		nextIDCounter  atomic.Int64
		simulate409Hit atomic.Bool
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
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
			return
		}
		inFlight[key] = true
		mu.Unlock()

		// Tiny delay so the second goroutine in duplicate storms occasionally hits 409 in-progress.
		time.Sleep(5 * time.Millisecond)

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
		switch r.Method {
		case http.MethodPost:
			toxicAdded.Store(true)
			w.WriteHeader(http.StatusOK)
		case http.MethodDelete:
			toxicRemoved.Store(true)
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
		accountsJSON:      `["10000000-0000-4000-8000-000000000001","10000000-0000-4000-8000-000000000002"]`,
		outJSON:           outPath,
		runID:             "unit1",
		transfers:         40,
		concurrency:       8,
		duplicateRatio:    0.5,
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
	if report.CreatedPayments != 40 || report.DuplicateStorms != 20 || report.DuplicateReplaysVerified != 20 {
		t.Fatalf("unexpected counts: %+v", report)
	}
	if !toxicAdded.Load() || !toxicRemoved.Load() {
		t.Fatalf("expected toxiproxy toxic add & cleanup (added=%v removed=%v)", toxicAdded.Load(), toxicRemoved.Load())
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

func TestRunChaosDetectsSplitBrainDuplicates(t *testing.T) {
	var seq atomic.Int64
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(paymentResponse{
			ID:     "distinct-" + string(rune('a'+seq.Add(1))),
			Status: "reserved",
		})
	}))
	defer apiSrv.Close()

	var out bytes.Buffer
	report, err := runChaos(context.Background(), config{
		apiURL:         apiSrv.URL,
		accountsJSON:   `["10000000-0000-4000-8000-000000000001"]`,
		runID:          "split",
		transfers:      4,
		concurrency:    2,
		duplicateRatio: 1.0,
		faultWaves:     false,
		httpTimeout:    2 * time.Second,
	}, &out)
	if err == nil || report.OK {
		t.Fatalf("expected split-brain failure, got report=%+v err=%v", report, err)
	}
	if report.SplitBrainErrors == 0 {
		t.Fatalf("expected SplitBrainErrors > 0, got %+v", report)
	}
}
