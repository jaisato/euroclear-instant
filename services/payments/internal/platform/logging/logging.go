// Package logging builds the structured JSON logger used by every binary.
package logging

import (
	"io"
	"log/slog"
)

// New returns a JSON slog.Logger that tags every record with the service
// name and build version, so logs can be correlated with traces in Loki.
func New(w io.Writer, level slog.Level, service, version string) *slog.Logger {
	handler := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})
	return slog.New(handler).With(
		slog.String("service", service),
		slog.String("version", version),
	)
}
