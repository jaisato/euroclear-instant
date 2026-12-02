package logging_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
)

func TestNewEmitsJSONWithServiceAttributes(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.New(&buf, slog.LevelInfo, "payments-api", "1.2.3")

	logger.Debug("hidden")
	logger.Info("hello", "k", "v")

	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("expected a single JSON record, got %q: %v", buf.String(), err)
	}
	for key, want := range map[string]string{"msg": "hello", "service": "payments-api", "version": "1.2.3", "k": "v"} {
		if record[key] != want {
			t.Errorf("%s = %v, want %q", key, record[key], want)
		}
	}
	if _, hasTrace := record["trace_id"]; hasTrace {
		t.Errorf("expected no trace_id without active span, got %v", record["trace_id"])
	}
}

func TestNewCorrelatesActiveSpanTraceAndSpanID(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.New(&buf, slog.LevelInfo, "payments-api", "1.2.3").WithGroup("req")

	tid, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatalf("trace id: %v", err)
	}
	sid, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	if err != nil {
		t.Fatalf("span id: %v", err)
	}
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	}))

	logger.InfoContext(ctx, "correlated", "attempt", 1)

	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	reqGroup, ok := record["req"].(map[string]any)
	if !ok {
		t.Fatalf("expected req group, got %#v", record)
	}
	if reqGroup["trace_id"] != tid.String() || reqGroup["span_id"] != sid.String() {
		t.Fatalf("trace correlation mismatch: %#v", reqGroup)
	}
}
