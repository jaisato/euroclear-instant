package telemetry_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
)

func TestInitValidationAndLocalShutdown(t *testing.T) {
	if _, err := telemetry.Init(context.Background(), telemetry.Config{}); err == nil {
		t.Fatal("expected error for missing service name")
	}
	if _, err := telemetry.Init(context.Background(), telemetry.Config{
		ServiceName:  "payments-api",
		OTLPEndpoint: "ftp://bad:4318",
	}); err == nil {
		t.Fatal("expected error for invalid OTLP endpoint")
	}

	shutdown, err := telemetry.Init(context.Background(), telemetry.Config{
		ServiceName:    "payments-api",
		ServiceVersion: "0.5.0",
		Environment:    "test",
	})
	if err != nil {
		t.Fatalf("local init: %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("local shutdown: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	telemetry.Setup(context.Background(), telemetry.Config{ServiceName: "payments-api"}, logger)()
	telemetry.Setup(context.Background(), telemetry.Config{}, logger)()
	if !strings.Contains(logBuf.String(), "telemetry init failed") {
		t.Fatalf("expected fail-open warning log, got %q", logBuf.String())
	}
}

func TestInitOTLPHTTPExportsTracesAndExponentialHistograms(t *testing.T) {
	var traceHits, metricHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/traces":
			traceHits.Add(1)
		case "/v1/metrics":
			metricHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	ctx := context.Background()
	shutdown, err := telemetry.Init(ctx, telemetry.Config{
		ServiceName:    "payments-worker",
		ServiceVersion: "0.5.0",
		Environment:    "test",
		OTLPEndpoint:   srv.URL,
		MetricInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("otlp init: %v", err)
	}

	spanCtx, span := telemetry.Tracer().Start(ctx, "test.payment")
	telemetry.RecordPaymentOutcome(spanCtx, "settled", 42*time.Millisecond)
	span.End()

	if err := shutdown(ctx); err != nil {
		t.Fatalf("otlp shutdown: %v", err)
	}
	if traceHits.Load() == 0 {
		t.Error("expected at least one OTLP /v1/traces export")
	}
	if metricHits.Load() == 0 {
		t.Error("expected at least one OTLP /v1/metrics export")
	}

	// Default metric interval (<= 0 -> 15s) and https:// endpoint initialization.
	httpsShutdown, err := telemetry.Init(ctx, telemetry.Config{
		ServiceName:  "payments-worker",
		OTLPEndpoint: "https://127.0.0.1:4318",
	})
	if err != nil {
		t.Fatalf("https otlp init: %v", err)
	}
	_ = httpsShutdown(ctx)
}

func TestTraceParentPropagationRoundTrip(t *testing.T) {
	shutdown, err := telemetry.Init(context.Background(), telemetry.Config{ServiceName: "payments-api"})
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	if got := telemetry.TraceParentFromContext(context.Background()); got != "" {
		t.Fatalf("expected empty traceparent without span, got %q", got)
	}

	spanCtx, span := telemetry.Tracer().Start(context.Background(), "root")
	defer span.End()

	tp := telemetry.TraceParentFromContext(spanCtx)
	if !strings.HasPrefix(tp, "00-") {
		t.Fatalf("invalid W3C traceparent: %q", tp)
	}

	extracted := telemetry.ContextWithTraceParent(context.Background(), tp)
	gotSC := trace.SpanContextFromContext(extracted)
	wantSC := trace.SpanContextFromContext(spanCtx)
	if gotSC.TraceID() != wantSC.TraceID() || gotSC.SpanID() != wantSC.SpanID() {
		t.Fatalf("extracted span context = %v, want %v", gotSC, wantSC)
	}

	if same := telemetry.ContextWithTraceParent(context.Background(), "   "); trace.SpanContextFromContext(same).IsValid() {
		t.Fatal("blank traceparent must not inject a valid span context")
	}
}

func TestHTTPMiddlewareWrapTransportAndTemporalInterceptor(t *testing.T) {
	shutdown, err := telemetry.Init(context.Background(), telemetry.Config{ServiceName: "payments-api"})
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	var receivedTraceID string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/work", func(w http.ResponseWriter, r *http.Request) {
		receivedTraceID = trace.SpanContextFromContext(r.Context()).TraceID().String()
		w.WriteHeader(http.StatusCreated)
		w.WriteHeader(http.StatusOK) // second WriteHeader is ignored
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("/v1/cancel", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		_ = rc.Flush() // exercises Unwrap()
	})
	mux.HandleFunc("/livez", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(telemetry.HTTPMiddleware("payments-api")(mux))
	defer srv.Close()

	cli := &http.Client{Transport: telemetry.WrapTransport(http.DefaultTransport)}
	rootCtx, span := telemetry.Tracer().Start(context.Background(), "caller")
	wantTraceID := trace.SpanContextFromContext(rootCtx).TraceID().String()

	req, err := http.NewRequestWithContext(rootCtx, http.MethodGet, srv.URL+"/v1/work", nil)
	if err != nil {
		t.Fatalf("new req: %v", err)
	}
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("do req: %v", err)
	}
	_ = resp.Body.Close()
	span.End()

	if receivedTraceID != wantTraceID {
		t.Fatalf("downstream trace_id = %q, want %q", receivedTraceID, wantTraceID)
	}

	// Exercise Unwrap() and cancelled-context 499 status path.
	cancelResp, err := http.Get(srv.URL + "/v1/cancel")
	if err != nil {
		t.Fatalf("cancel req: %v", err)
	}
	_ = cancelResp.Body.Close()

	// Exercise cancelled context without explicit WriteHeader.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelReq := httptest.NewRequest(http.MethodGet, "/v1/no-write", nil).WithContext(cancelledCtx)
	telemetry.HTTPMiddleware("payments-api")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})).ServeHTTP(httptest.NewRecorder(), cancelReq)

	// Probe paths remain reachable and do not fail.
	probeResp, err := http.Get(srv.URL + "/livez")
	if err != nil {
		t.Fatalf("probe req: %v", err)
	}
	_ = probeResp.Body.Close()

	ic, err := telemetry.TemporalInterceptor()
	if err != nil || ic == nil {
		t.Fatalf("TemporalInterceptor() = %v, %v", ic, err)
	}
}

func TestDomainMetricsRecordExponentialHistogramsAndCounters(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(reader),
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Name: "*_duration_seconds", Kind: sdkmetric.InstrumentKindHistogram},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationBase2ExponentialHistogram{MaxSize: 160, MaxScale: 20}},
		)),
	)
	prev := otel.GetMeterProvider()
	otel.SetMeterProvider(mp)
	defer otel.SetMeterProvider(prev)

	ctx := context.Background()
	telemetry.RecordPaymentOutcome(ctx, "settled", 120*time.Millisecond)
	telemetry.RecordVoPOutcome(ctx, "MTCH", false, 5*time.Millisecond)
	telemetry.RecordVoPOutcome(ctx, "NOAP", true, 510*time.Millisecond)
	telemetry.RecordFraudAlert(ctx, "VEL_COUNT_5M", "high")
	telemetry.RecordReconciliationRun(ctx, "breaks_found", 2, 35*time.Millisecond)
	telemetry.RecordHTTPRequest(ctx, "payments-api", "GET", 102, 1*time.Millisecond)
	telemetry.RecordHTTPRequest(ctx, "payments-api", "POST", 201, 12*time.Millisecond)
	telemetry.RecordHTTPRequest(ctx, "payments-api", "GET", 304, 1*time.Millisecond)
	telemetry.RecordHTTPRequest(ctx, "payments-api", "POST", 422, 2*time.Millisecond)
	telemetry.RecordHTTPRequest(ctx, "payments-api", "PURGE", 503, 9*time.Millisecond)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &rm); err != nil {
		t.Fatalf("collect metrics: %v", err)
	}

	found := map[string]bool{}
	var expHistCount int
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			found[m.Name] = true
			if _, ok := m.Data.(metricdata.ExponentialHistogram[float64]); ok {
				expHistCount++
			}
		}
	}

	for _, name := range []string{
		"euroclear_payments_total",
		"euroclear_payment_duration_seconds",
		"euroclear_vop_outcomes_total",
		"euroclear_vop_duration_seconds",
		"euroclear_fraud_alerts_total",
		"euroclear_reconciliation_runs_total",
		"euroclear_reconciliation_breaks_total",
		"euroclear_reconciliation_duration_seconds",
		"euroclear_http_requests_total",
		"euroclear_http_request_duration_seconds",
	} {
		if !found[name] {
			t.Errorf("missing expected metric %q", name)
		}
	}
	if expHistCount != 4 {
		t.Errorf("exponential histogram count = %d, want 4", expHistCount)
	}
}
