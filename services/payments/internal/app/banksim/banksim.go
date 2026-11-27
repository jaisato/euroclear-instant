// Package banksim wires the bank-simulator HTTP server binary.
package banksim

import (
	"context"
	"fmt"
	"io"
	"net"

	sim "github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
)

// ServiceName identifies this binary in logs, traces and health checks.
const ServiceName = "bank-simulator"

// ListenFunc matches net.Listen so tests can bind ephemeral ports.
type ListenFunc func(network, address string) (net.Listener, error)

// Run starts the ISO 20022 bank-simulator HTTP server and blocks until ctx is cancelled.
func Run(ctx context.Context, getenv config.Getenv, stdout io.Writer, listen ListenFunc) error {
	cfg, err := config.Load(ServiceName, getenv)
	if err != nil {
		return err
	}
	if listen == nil {
		listen = net.Listen
	}
	logger := logging.New(stdout, cfg.LogLevel, cfg.ServiceName, version.Version)

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("banksim: listen on %s: %w", cfg.HTTPAddr, err)
	}

	handler := sim.NewHandler(sim.New(), cfg.Environment, logger)
	logger.InfoContext(ctx, "bank-simulator started", "addr", ln.Addr().String())
	err = httpserver.Serve(ctx, httpserver.New(handler), ln, cfg.ShutdownTimeout)
	logger.InfoContext(context.WithoutCancel(ctx), "bank-simulator stopped")
	return err
}
