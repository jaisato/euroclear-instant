// Package banksim wires the bank-simulator HTTP server binary.
package banksim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	sim "github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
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
	if strings.EqualFold(cfg.Environment, "production") {
		return errors.New("banksim: refusing to start unauthenticated simulator in production environment")
	}
	if listen == nil {
		listen = net.Listen
	}
	logger := logging.New(stdout, cfg.LogLevel, cfg.ServiceName, version.Version)
	defer telemetry.Setup(ctx, telemetry.Config{
		ServiceName:    cfg.ServiceName,
		ServiceVersion: version.Version,
		Environment:    cfg.Environment,
		OTLPEndpoint:   cfg.OTLPEndpoint,
	}, logger)()

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("banksim: listen on %s: %w", cfg.HTTPAddr, err)
	}

	s := sim.New()
	defer s.Close()
	srv := httpserver.New(telemetry.HTTPMiddleware(cfg.ServiceName)(sim.NewHandler(s, cfg.Environment, logger)))
	// Allow simulated delays up to MaxLatencyMS (60 s) without WriteTimeout aborting responses.
	srv.WriteTimeout = 70 * time.Second

	logger.InfoContext(ctx, "bank-simulator started", "addr", ln.Addr().String())
	err = httpserver.Serve(ctx, srv, ln, cfg.ShutdownTimeout)
	logger.InfoContext(context.WithoutCancel(ctx), "bank-simulator stopped")
	return err
}
