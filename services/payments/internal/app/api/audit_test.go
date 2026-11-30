package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/api"
	"github.com/jaisato/euroclear-instant/services/payments/internal/fraud"
	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestAuditLedgerAndFraudAlertsHTTP(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	svc := payments.NewService(pool, ls, idempotency.NewStore(pool), iso20022.DefaultRules())
	fraudStore := fraud.NewStore(pool)

	if err := fraudStore.SaveAlerts(ctx, []fraud.Alert{
		{
			ID:              uuid.New(),
			EventID:         uuid.New(),
			PaymentID:       uuid.New(),
			DebtorAccountID: uuid.New(),
			CreditorIBAN:    "DE89370400440532013000",
			RuleCode:        fraud.RuleHighValueTransfer,
			Severity:        fraud.SeverityHigh,
			AmountMinor:     750_000,
			WindowCount:     1,
			WindowSumMinor:  750_000,
			Details:         map[string]any{"threshold_minor": 500_000},
			CreatedAt:       time.Now().UTC(),
		},
	}); err != nil {
		t.Fatalf("save alert: %v", err)
	}

	handler := api.NewHandler(
		config.Config{ServiceName: api.ServiceName, Environment: "test"},
		nil,
		api.Dependencies{Payments: svc, Fraud: fraudStore},
	)

	// GET /v1/audit/ledger happy path + invalid limit
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/audit/ledger?limit=20", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("audit ledger status = %d %s", rec.Code, rec.Body.String())
	}
	var audit payments.LedgerAuditView
	if err := json.Unmarshal(rec.Body.Bytes(), &audit); err != nil {
		t.Fatalf("decode audit: %v", err)
	}
	if !audit.Invariants.OK {
		t.Fatalf("expected invariants ok, got %+v", audit.Invariants)
	}

	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/v1/audit/ledger?limit=999", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad audit limit status = %d", badRec.Code)
	}

	// GET /v1/fraud/alerts happy path + invalid limit + cancelled context
	fRec := httptest.NewRecorder()
	handler.ServeHTTP(fRec, httptest.NewRequest(http.MethodGet, "/v1/fraud/alerts?limit=10", nil))
	if fRec.Code != http.StatusOK {
		t.Fatalf("fraud alerts status = %d %s", fRec.Code, fRec.Body.String())
	}
	var alertsResp struct {
		Alerts []fraud.Alert `json:"alerts"`
	}
	if err := json.Unmarshal(fRec.Body.Bytes(), &alertsResp); err != nil {
		t.Fatalf("decode alerts: %v", err)
	}
	if len(alertsResp.Alerts) != 1 || alertsResp.Alerts[0].RuleCode != fraud.RuleHighValueTransfer {
		t.Fatalf("unexpected alerts: %+v", alertsResp.Alerts)
	}

	badFRec := httptest.NewRecorder()
	handler.ServeHTTP(badFRec, httptest.NewRequest(http.MethodGet, "/v1/fraud/alerts?limit=0", nil))
	if badFRec.Code != http.StatusBadRequest {
		t.Fatalf("bad fraud limit status = %d", badFRec.Code)
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/fraud/alerts", nil).WithContext(cancelCtx))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/audit/ledger", nil).WithContext(cancelCtx))

	// Uninitialized fraud store triggers 500 path cleanly.
	brokenHandler := api.NewHandler(
		config.Config{ServiceName: api.ServiceName, Environment: "test"},
		nil,
		api.Dependencies{Fraud: fraud.NewStore(nil)},
	)
	errRec := httptest.NewRecorder()
	brokenHandler.ServeHTTP(errRec, httptest.NewRequest(http.MethodGet, "/v1/fraud/alerts", nil))
	if errRec.Code != http.StatusInternalServerError {
		t.Fatalf("broken fraud store status = %d", errRec.Code)
	}
}
