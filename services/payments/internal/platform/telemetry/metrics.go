package telemetry

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type domainInstruments struct {
	provider        metric.MeterProvider
	paymentsTotal   metric.Int64Counter
	paymentDuration metric.Float64Histogram
	vopOutcomes     metric.Int64Counter
	vopDuration     metric.Float64Histogram
	fraudAlerts     metric.Int64Counter
	reconRuns       metric.Int64Counter
	reconBreaks     metric.Int64Counter
	reconDuration   metric.Float64Histogram
	httpRequests    metric.Int64Counter
	httpDuration    metric.Float64Histogram
}

var (
	instMu sync.RWMutex
	cached *domainInstruments
)

func instruments() *domainInstruments {
	mp := otel.GetMeterProvider()
	instMu.RLock()
	if cached != nil && cached.provider == mp {
		c := cached
		instMu.RUnlock()
		return c
	}
	instMu.RUnlock()

	instMu.Lock()
	defer instMu.Unlock()
	if cached != nil && cached.provider == mp {
		return cached
	}

	m := mp.Meter(scopeName)
	di := &domainInstruments{provider: mp}
	di.paymentsTotal, _ = m.Int64Counter(
		"euroclear_payments_total",
		metric.WithDescription("Total SEPA Instant payments by terminal or transition status."),
	)
	di.paymentDuration, _ = m.Float64Histogram(
		"euroclear_payment_duration_seconds",
		metric.WithDescription("End-to-end SEPA Instant payment execution duration in seconds."),
		metric.WithUnit("s"),
	)
	di.vopOutcomes, _ = m.Int64Counter(
		"euroclear_vop_outcomes_total",
		metric.WithDescription("Total EPC Verification of Payee checks by outcome and degradation flag."),
	)
	di.vopDuration, _ = m.Float64Histogram(
		"euroclear_vop_duration_seconds",
		metric.WithDescription("Verification of Payee lookup duration in seconds."),
		metric.WithUnit("s"),
	)
	di.fraudAlerts, _ = m.Int64Counter(
		"euroclear_fraud_alerts_total",
		metric.WithDescription("Total fraud alerts emitted by rule code and severity."),
	)
	di.reconRuns, _ = m.Int64Counter(
		"euroclear_reconciliation_runs_total",
		metric.WithDescription("Total 24/7 reconciliation runs by status."),
	)
	di.reconBreaks, _ = m.Int64Counter(
		"euroclear_reconciliation_breaks_total",
		metric.WithDescription("Total accounting breaks detected by 24/7 reconciliation."),
	)
	di.reconDuration, _ = m.Float64Histogram(
		"euroclear_reconciliation_duration_seconds",
		metric.WithDescription("24/7 reconciliation run duration in seconds."),
		metric.WithUnit("s"),
	)
	di.httpRequests, _ = m.Int64Counter(
		"euroclear_http_requests_total",
		metric.WithDescription("Total HTTP requests handled by service, method, and status class."),
	)
	di.httpDuration, _ = m.Float64Histogram(
		"euroclear_http_request_duration_seconds",
		metric.WithDescription("HTTP server request duration in seconds."),
		metric.WithUnit("s"),
	)

	cached = di
	return di
}

// RecordPaymentOutcome records a payment lifecycle transition and elapsed duration.
func RecordPaymentOutcome(ctx context.Context, status string, duration time.Duration) {
	di := instruments()
	attrs := metric.WithAttributes(attribute.String("status", status))
	di.paymentsTotal.Add(ctx, 1, attrs)
	if duration >= 0 {
		di.paymentDuration.Record(ctx, duration.Seconds(), attrs)
	}
}

// RecordVoPOutcome records an EPC VoP outcome (matching alerts.yaml contract).
func RecordVoPOutcome(ctx context.Context, outcome string, degraded bool, duration time.Duration) {
	di := instruments()
	degradedStr := "false"
	if degraded {
		degradedStr = "true"
	}
	di.vopOutcomes.Add(ctx, 1, metric.WithAttributes(
		attribute.String("outcome", outcome),
		attribute.String("degraded", degradedStr),
	))
	if duration >= 0 {
		di.vopDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(
			attribute.String("outcome", outcome),
		))
	}
}

// RecordFraudAlert records a persisted fraud alert by rule and severity.
func RecordFraudAlert(ctx context.Context, ruleCode, severity string) {
	instruments().fraudAlerts.Add(ctx, 1, metric.WithAttributes(
		attribute.String("rule", ruleCode),
		attribute.String("severity", severity),
	))
}

// RecordReconciliationRun records a 24/7 reconciliation run outcome and break count.
func RecordReconciliationRun(ctx context.Context, status string, breaks int, duration time.Duration) {
	di := instruments()
	di.reconRuns.Add(ctx, 1, metric.WithAttributes(attribute.String("status", status)))
	if breaks > 0 {
		di.reconBreaks.Add(ctx, int64(breaks))
	}
	if duration >= 0 {
		di.reconDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(attribute.String("status", status)))
	}
}

// RecordHTTPRequest records HTTP request count and duration using bounded method
// and status-class labels to prevent cardinality explosion.
func RecordHTTPRequest(ctx context.Context, service, method string, statusCode int, duration time.Duration) {
	di := instruments()
	statusClass := "5xx"
	switch {
	case statusCode >= 100 && statusCode < 200:
		statusClass = "1xx"
	case statusCode >= 200 && statusCode < 300:
		statusClass = "2xx"
	case statusCode >= 300 && statusCode < 400:
		statusClass = "3xx"
	case statusCode >= 400 && statusCode < 500:
		statusClass = "4xx"
	}
	attrs := metric.WithAttributes(
		attribute.String("service", service),
		attribute.String("method", canonicalHTTPMethod(method)),
		attribute.String("status_class", statusClass),
	)
	di.httpRequests.Add(ctx, 1, attrs)
	if duration >= 0 {
		di.httpDuration.Record(ctx, duration.Seconds(), attrs)
	}
}

func canonicalHTTPMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return method
	default:
		return "_OTHER"
	}
}
