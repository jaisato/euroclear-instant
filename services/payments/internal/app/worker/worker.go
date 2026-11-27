// Package worker wires the Temporal payments-worker process (SCTInstPayment
// workflow + activities) alongside an HTTP /livez /readyz health server.
package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/client"
	sdkworker "go.temporal.io/sdk/worker"

	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
	"github.com/jaisato/euroclear-instant/services/payments/internal/workflow"
	"github.com/jaisato/euroclear-instant/services/payments/migrations"
)

// ServiceName identifies this binary in logs, traces and health checks.
const ServiceName = "payments-worker"

// ListenFunc matches net.Listen so tests can inject ephemeral listeners.
type ListenFunc func(network, address string) (net.Listener, error)

// Runner abstracts Temporal worker execution for unit tests.
type Runner interface {
	RegisterWorkflow(w any)
	RegisterActivity(a any)
	Run(interruptCh <-chan any) error
}

// TemporalDialer dials Temporal and returns a client plus a Runner factory.
type TemporalDialer func(opts client.Options) (client.Client, func(c client.Client, queue string) Runner, error)

// DefaultDialer connects to a real Temporal cluster using go.temporal.io/sdk.
func DefaultDialer(opts client.Options) (client.Client, func(c client.Client, queue string) Runner, error) {
	c, err := client.Dial(opts)
	if err != nil {
		return nil, nil, err
	}
	return c, func(cli client.Client, queue string) Runner {
		return sdkworker.New(cli, queue, sdkworker.Options{})
	}, nil
}

// Run loads configuration, connects to PostgreSQL and Temporal, registers the
// SCTInstPayment workflow and activities, serves /livez and /readyz, and blocks
// until ctx is cancelled or the worker fails.
func Run(ctx context.Context, getenv config.Getenv, stdout io.Writer, listen ListenFunc, dial TemporalDialer, psp workflow.PSPClient) error {
	cfg, err := config.Load(ServiceName, getenv)
	if err != nil {
		return err
	}
	if cfg.DatabaseURL == "" {
		return errors.New("worker: DATABASE_URL is required")
	}
	if cfg.TemporalAddress == "" {
		return errors.New("worker: TEMPORAL_ADDRESS is required")
	}
	if dial == nil {
		dial = DefaultDialer
	}

	logger := logging.New(stdout, cfg.LogLevel, cfg.ServiceName, version.Version)

	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("worker: connect postgres: %w", err)
	}
	defer pool.Close()

	if err := migrations.Up(ctx, pool); err != nil {
		return fmt.Errorf("worker: migrate postgres: %w", err)
	}

	tClient, newRunner, err := dial(client.Options{
		HostPort:  cfg.TemporalAddress,
		Namespace: cfg.TemporalNamespace,
	})
	if err != nil {
		return fmt.Errorf("worker: dial temporal: %w", err)
	}
	if tClient != nil {
		defer tClient.Close()
	}

	svc := payments.NewService(pool, ledger.NewStore(pool), idempotency.NewStore(pool), iso20022.DefaultRules())
	acts := workflow.NewActivities(svc, psp)

	w := newRunner(tClient, cfg.TemporalTaskQueue)
	w.RegisterWorkflow(workflow.SCTInstPayment)
	w.RegisterActivity(acts)

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("worker: listen on %s: %w", cfg.HTTPAddr, err)
	}

	mux := http.NewServeMux()
	health.NewHandler(2*time.Second, logger, health.NewChecker("postgres", pool.Ping)).Register(mux)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	httpDone := make(chan error, 1)
	go func() {
		err := httpserver.Serve(runCtx, httpserver.New(mux), ln, cfg.ShutdownTimeout)
		if err != nil {
			cancel()
		}
		httpDone <- err
	}()

	interruptCh := make(chan any, 1)
	go func() {
		<-runCtx.Done()
		interruptCh <- struct{}{}
	}()

	logger.InfoContext(ctx, "temporal worker started",
		"namespace", cfg.TemporalNamespace,
		"task_queue", cfg.TemporalTaskQueue,
		"health_addr", ln.Addr().String(),
	)

	workerErr := w.Run(interruptCh)
	cancel()
	httpErr := <-httpDone
	logger.InfoContext(context.WithoutCancel(ctx), "temporal worker stopped")

	if workerErr != nil {
		return fmt.Errorf("worker: run: %w", workerErr)
	}
	return httpErr
}
