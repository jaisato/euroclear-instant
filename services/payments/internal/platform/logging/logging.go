// Package logging builds the structured JSON logger used by every binary,
// automatically attaching active OpenTelemetry trace_id and span_id attributes
// for Loki <-> Tempo log-trace correlation.
package logging

import (
	"context"
	"io"
	"log/slog"

	"go.opentelemetry.io/otel/trace"
)

type traceHandler struct {
	next slog.Handler
}

func (h traceHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h traceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r = r.Clone()
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.next.Handle(ctx, r)
}

func (h traceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return traceHandler{next: h.next.WithAttrs(attrs)}
}

func (h traceHandler) WithGroup(name string) slog.Handler {
	return traceHandler{next: h.next.WithGroup(name)}
}

// New returns a JSON slog.Logger that tags every record with the service
// name, build version, and active OpenTelemetry trace_id/span_id when present.
func New(w io.Writer, level slog.Level, service, version string) *slog.Logger {
	handler := traceHandler{next: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})}
	return slog.New(handler).With(
		slog.String("service", service),
		slog.String("version", version),
	)
}
