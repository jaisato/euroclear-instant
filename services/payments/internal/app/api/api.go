// Package api wires the payments HTTP API. It is kept separate from
// cmd/api/main.go so the full startup and shutdown path is unit-tested.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
)

// ServiceName identifies this binary in logs, traces and metrics.
const ServiceName = "payments-api"

// ListenFunc matches net.Listen and allows tests to inject listeners.
type ListenFunc func(network, address string) (net.Listener, error)

// Info is returned by GET /v1/info.
type Info struct {
	Service     string `json:"service"`
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	Environment string `json:"environment"`
}

// Run loads configuration, starts the HTTP server and blocks until ctx is
// cancelled and the server has shut down.
func Run(ctx context.Context, getenv config.Getenv, stdout io.Writer, listen ListenFunc) error {
	cfg, err := config.Load(ServiceName, getenv)
	if err != nil {
		return err
	}
	logger := logging.New(stdout, cfg.LogLevel, cfg.ServiceName, version.Version)

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("api: listen on %s: %w", cfg.HTTPAddr, err)
	}

	logger.InfoContext(ctx, "http server listening", "addr", ln.Addr().String(), "environment", cfg.Environment)
	err = httpserver.Serve(ctx, httpserver.New(NewHandler(cfg, logger)), ln, cfg.ShutdownTimeout)
	logger.InfoContext(context.WithoutCancel(ctx), "http server stopped")
	return err
}

// NewHandler builds the HTTP routes exposed by the API.
func NewHandler(cfg config.Config, logger *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	health.NewHandler(2*time.Second, logger).Register(mux)

	info := Info{
		Service:     cfg.ServiceName,
		Version:     version.Version,
		Commit:      version.Commit,
		Environment: cfg.Environment,
	}
	mux.HandleFunc("GET /v1/info", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(info)
	})
	return mux
}
