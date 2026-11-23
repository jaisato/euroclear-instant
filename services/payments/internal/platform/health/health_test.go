package health_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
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
	code, report := serve(t, health.NewHandler(time.Second, failing), "/livez")

	if code != http.StatusOK || report.Status != health.StatusOK || report.Checks != nil {
		t.Fatalf("got %d %+v", code, report)
	}
}

func TestReadyAllChecksPass(t *testing.T) {
	ok := health.NewChecker("postgres", func(context.Context) error { return nil })
	code, report := serve(t, health.NewHandler(time.Second, ok), "/readyz")

	if code != http.StatusOK || report.Status != health.StatusOK || report.Checks["postgres"] != health.StatusOK {
		t.Fatalf("got %d %+v", code, report)
	}
}

func TestReadyReportsFailingDependency(t *testing.T) {
	ok := health.NewChecker("redis", func(context.Context) error { return nil })
	slow := health.NewChecker("temporal", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	code, report := serve(t, health.NewHandler(10*time.Millisecond, ok, slow), "/readyz")

	if code != http.StatusServiceUnavailable || report.Status != health.StatusUnavailable {
		t.Fatalf("got %d %+v", code, report)
	}
	if report.Checks["redis"] != health.StatusOK {
		t.Fatalf("redis = %q", report.Checks["redis"])
	}
	if report.Checks["temporal"] != context.DeadlineExceeded.Error() {
		t.Fatalf("temporal = %q", report.Checks["temporal"])
	}
}
