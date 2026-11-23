package health_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
)

func serve(t *testing.T, h *health.Handler, path string) (int, health.Report) {
	t.Helper()
	mux := http.NewServeMux()
	h.Register(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q", ct)
	}
	var report health.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return rec.Code, report
}

func TestLiveAlwaysOK(t *testing.T) {
	failing := health.NewChecker("db", func(context.Context) error { return errors.New("down") })
	code, report := serve(t, health.NewHandler(time.Second, nil, failing), "/livez")

	if code != http.StatusOK || report.Status != health.StatusOK || report.Checks != nil {
		t.Fatalf("got %d %+v", code, report)
	}
}

func TestReadyAllChecksPass(t *testing.T) {
	ok := health.NewChecker("postgres", func(context.Context) error { return nil })
	code, report := serve(t, health.NewHandler(time.Second, nil, ok), "/readyz")

	if code != http.StatusOK || report.Status != health.StatusOK || report.Checks["postgres"] != health.StatusOK {
		t.Fatalf("got %d %+v", code, report)
	}
}

func TestReadyRunsChecksConcurrently(t *testing.T) {
	slowOK := func(context.Context) error { time.Sleep(60 * time.Millisecond); return nil }
	h := health.NewHandler(100*time.Millisecond, nil,
		health.NewChecker("a", slowOK),
		health.NewChecker("b", slowOK),
		health.NewChecker("c", slowOK),
	)
	// Sequential execution would need 180ms and exceed the 100ms budget.
	code, report := serve(t, h, "/readyz")
	if code != http.StatusOK {
		t.Fatalf("got %d %+v", code, report)
	}
}

func TestReadyHidesFailureDetailsButLogsThem(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))

	ok := health.NewChecker("redis", func(context.Context) error { return nil })
	secret := health.NewChecker("postgres", func(context.Context) error {
		return errors.New("dial postgres://ledger:s3cr3t@db:5432 refused")
	})
	slow := health.NewChecker("temporal", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	code, report := serve(t, health.NewHandler(10*time.Millisecond, logger, ok, secret, slow), "/readyz")

	if code != http.StatusServiceUnavailable || report.Status != health.StatusUnavailable {
		t.Fatalf("got %d %+v", code, report)
	}
	want := map[string]string{
		"redis":    health.StatusOK,
		"postgres": health.StatusUnavailable,
		"temporal": health.StatusUnavailable,
	}
	for name, status := range want {
		if report.Checks[name] != status {
			t.Errorf("%s = %q, want %q", name, report.Checks[name], status)
		}
	}
	if !strings.Contains(logs.String(), "s3cr3t") || !strings.Contains(logs.String(), "deadline exceeded") {
		t.Fatalf("failure details must be logged, got %s", logs.String())
	}
}
