package vopclient_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/vopclient"
)

func TestVerifyHappyPathsAndDefenseInDepth(t *testing.T) {
	score := 0.91
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vop/verify" || r.Method != http.MethodPost {
			t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		var req vopclient.VerifyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		if req.PartyType != vopclient.PartyNaturalPerson {
			t.Fatalf("expected default party_type natural_person, got %q", req.PartyType)
		}
		w.Header().Set("Content-Type", "application/json")
		if req.PartyName == "LeakyNMTC" {
			// Verify client scrubs leaked suggested_name/score and enforces ack.
			_ = json.NewEncoder(w).Encode(vopclient.VerifyResponse{
				Outcome:                 vopclient.OutcomeNoMatch,
				SuggestedName:           "ShouldBeScrubbed",
				ReasonCode:              "NO_MATCH",
				RequiresAcknowledgement: false,
				Score:                   &score,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(vopclient.VerifyResponse{
			Outcome:                 vopclient.OutcomeCloseMatch,
			SuggestedName:           "María García López",
			ReasonCode:              "CLOSE_MATCH",
			RequiresAcknowledgement: true,
			Degraded:                false,
			CircuitState:            "closed",
			Score:                   &score,
			LatencyUS:               55,
			RulesVersion:            "2.0.0-sim",
		})
	}))
	defer srv.Close()

	// Passing trailing slash and timeout <= 0 exercises default timeout + trimming.
	c := vopclient.New(srv.URL+"/", 0)
	res, err := c.Verify(context.Background(), vopclient.VerifyRequest{
		IBAN:      "ES7921000813610123456789",
		PartyName: "Maria Garcia",
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Outcome != vopclient.OutcomeCloseMatch || res.SuggestedName != "María García López" || !res.RequiresAcknowledgement || res.Degraded {
		t.Fatalf("unexpected response: %+v", res)
	}

	scrubbed, err := c.Verify(context.Background(), vopclient.VerifyRequest{
		IBAN:      "ES7921000813610123456789",
		PartyName: "LeakyNMTC",
	})
	if err != nil {
		t.Fatalf("Verify LeakyNMTC: %v", err)
	}
	if scrubbed.SuggestedName != "" || scrubbed.Score != nil || !scrubbed.RequiresAcknowledgement {
		t.Fatalf("defense-in-depth scrub failed: %+v", scrubbed)
	}
}

func TestVerifyDegradesToNOAPOnFailuresTimeoutsRedirectsAndOversizedBody(t *testing.T) {
	t.Run("upstream 503", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		res, err := vopclient.New(srv.URL, time.Second).Verify(context.Background(), vopclient.VerifyRequest{
			IBAN: "ES7921000813610123456789", PartyName: "Maria Garcia",
		})
		if err != nil {
			t.Fatalf("expected graceful degradation, got err=%v", err)
		}
		if res.Outcome != vopclient.OutcomeNotPossible || !res.Degraded || !res.RequiresAcknowledgement || res.ReasonCode != "VOP_SERVICE_UNAVAILABLE" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("upstream redirect is not followed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "http://127.0.0.1/elsewhere")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		defer srv.Close()

		res, err := vopclient.New(srv.URL, time.Second).Verify(context.Background(), vopclient.VerifyRequest{
			IBAN: "ES7921000813610123456789", PartyName: "Maria Garcia",
		})
		if err != nil {
			t.Fatalf("expected degradation on redirect, got err=%v", err)
		}
		if res.Outcome != vopclient.OutcomeNotPossible || res.ReasonCode != "VOP_SERVICE_UNAVAILABLE" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("upstream timeout before headers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(120 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		res, err := vopclient.New(srv.URL, 25*time.Millisecond).Verify(context.Background(), vopclient.VerifyRequest{
			IBAN: "ES7921000813610123456789", PartyName: "Maria Garcia",
		})
		if err != nil {
			t.Fatalf("expected timeout degradation, got err=%v", err)
		}
		if res.Outcome != vopclient.OutcomeNotPossible || !res.Degraded || res.ReasonCode != "VOP_SERVICE_TIMEOUT" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("upstream slow body timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"outcome":`))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-time.After(150 * time.Millisecond):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		res, err := vopclient.New(srv.URL, 35*time.Millisecond).Verify(context.Background(), vopclient.VerifyRequest{
			IBAN: "ES7921000813610123456789", PartyName: "Maria Garcia",
		})
		if err != nil {
			t.Fatalf("expected timeout degradation during slow body, got err=%v", err)
		}
		if res.Outcome != vopclient.OutcomeNotPossible || !res.Degraded || res.ReasonCode != "VOP_SERVICE_TIMEOUT" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("connection refused", func(t *testing.T) {
		srv := httptest.NewServer(http.NewServeMux())
		url := srv.URL
		srv.Close()

		res, err := vopclient.New(url, 200*time.Millisecond).Verify(context.Background(), vopclient.VerifyRequest{
			IBAN: "ES7921000813610123456789", PartyName: "Maria Garcia",
		})
		if err != nil {
			t.Fatalf("expected unavailable degradation, got err=%v", err)
		}
		if res.Outcome != vopclient.OutcomeNotPossible || !res.Degraded || res.ReasonCode != "VOP_SERVICE_UNAVAILABLE" {
			t.Fatalf("got %+v", res)
		}
	})

	t.Run("malformed, unknown outcome or oversized body", func(t *testing.T) {
		oversized := `{"outcome":"MTCH","reason_code":"` + strings.Repeat("X", 40<<10) + `"}`
		for _, payload := range []string{"not-json", `{"outcome":"UNKNOWN"}`, oversized} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(payload))
			}))
			res, err := vopclient.New(srv.URL, time.Second).Verify(context.Background(), vopclient.VerifyRequest{
				IBAN: "ES7921000813610123456789", PartyName: "Maria Garcia",
			})
			srv.Close()
			if err != nil {
				t.Fatalf("expected degradation, got %v", err)
			}
			if res.Outcome != vopclient.OutcomeNotPossible || !res.Degraded || res.ReasonCode != "VOP_SERVICE_INVALID_RESPONSE" {
				t.Fatalf("got %+v", res)
			}
		}
	})
}

func TestVerifyPropagatesValidationErrorsAndCallerCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/vop/verify" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"detail":"invalid IBAN: bad checksum"}`))
		}
	}))
	defer srv.Close()

	_, err := vopclient.New(srv.URL, time.Second).Verify(context.Background(), vopclient.VerifyRequest{
		IBAN: "BAD", PartyName: "Maria",
	})
	var valErr *vopclient.ValidationError
	if !errors.Is(err, vopclient.ErrValidation) || !errors.As(err, &valErr) || valErr.Detail != "invalid IBAN: bad checksum" {
		t.Fatalf("expected ValidationError with detail, got %v", err)
	}

	// Non-JSON 400 fallback detail.
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("bad request"))
	}))
	defer srv400.Close()
	_, err = vopclient.New(srv400.URL, time.Second).Verify(context.Background(), vopclient.VerifyRequest{
		IBAN: "BAD", PartyName: "Maria",
	})
	if !errors.Is(err, vopclient.ErrValidation) || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected HTTP 400 detail, got %v", err)
	}

	// Caller context cancellation before request is not swallowed as NOAP.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = vopclient.New(srv.URL, time.Second).Verify(ctx, vopclient.VerifyRequest{
		IBAN: "ES7921000813610123456789", PartyName: "Maria",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Caller context cancellation mid-body read is also propagated.
	headersSent := make(chan struct{})
	srvMid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(headersSent)
		<-r.Context().Done()
	}))
	defer srvMid.Close()

	midCtx, midCancel := context.WithCancel(context.Background())
	go func() {
		<-headersSent
		midCancel()
	}()
	_, err = vopclient.New(srvMid.URL, time.Second).Verify(midCtx, vopclient.VerifyRequest{
		IBAN: "ES7921000813610123456789", PartyName: "Maria",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled during body read, got %v", err)
	}

	// Invalid base URL fails request construction cleanly.
	_, err = vopclient.New("://bad-url", time.Second).Verify(context.Background(), vopclient.VerifyRequest{
		IBAN: "ES7921000813610123456789", PartyName: "Maria",
	})
	if err == nil {
		t.Fatal("expected error for invalid base URL")
	}
}
