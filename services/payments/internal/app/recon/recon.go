// Package recon wires the 24/7 reconciliation HTTP server binary.
package recon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jaisato/euroclear-instant/services/payments/internal/bankclient"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
	"github.com/jaisato/euroclear-instant/services/payments/internal/recon"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
	"github.com/jaisato/euroclear-instant/services/payments/migrations"
)

// ServiceName identifies this binary in logs, traces and health checks.
const ServiceName = "reconciliation"

// ListenFunc matches net.Listen so tests can bind ephemeral ports.
type ListenFunc func(network, address string) (net.Listener, error)

// Run connects PostgreSQL, configures the camt.053 bank client, runs
// migrations, and serves the reconciliation API until ctx is cancelled.
func Run(ctx context.Context, getenv config.Getenv, stdout io.Writer, listen ListenFunc) error {
	cfg, err := config.Load(ServiceName, getenv)
	if err != nil {
		return err
	}
	if cfg.DatabaseURL == "" {
		return errors.New("recon: DATABASE_URL is required")
	}
	if cfg.BankSimulatorURL == "" {
		return errors.New("recon: BANK_SIMULATOR_URL is required")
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

	poolCfg, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return errors.New("recon: connect postgres: invalid DATABASE_URL")
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("recon: connect postgres: %w", err)
	}
	defer pool.Close()

	if err := migrations.Up(ctx, pool); err != nil {
		return fmt.Errorf("recon: migrate postgres: %w", err)
	}

	engine := recon.NewEngine(pool, ledger.NewStore(pool), bankclient.New(cfg.BankSimulatorURL, 0))
	handler := telemetry.HTTPMiddleware(cfg.ServiceName)(
		recon.NewHandler(engine, cfg.Environment, logger, health.NewChecker("postgres", pool.Ping)),
	)

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("recon: listen on %s: %w", cfg.HTTPAddr, err)
	}

	logger.InfoContext(ctx, "reconciliation service started", "addr", ln.Addr().String())
	err = httpserver.Serve(ctx, httpserver.New(handler), ln, cfg.ShutdownTimeout)
	logger.InfoContext(context.WithoutCancel(ctx), "reconciliation service stopped")
	return err
}
