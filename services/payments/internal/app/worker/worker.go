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
	"go.temporal.io/sdk/interceptor"
	tlog "go.temporal.io/sdk/log"
	sdkworker "go.temporal.io/sdk/worker"

	"github.com/jaisato/euroclear-instant/services/payments/internal/bankclient"
	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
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

// RunnerFactory creates a Temporal worker bound to a client, task queue, and
// graceful stop timeout.
type RunnerFactory func(c client.Client, queue string, stopTimeout time.Duration) Runner

// TemporalDialer dials Temporal and returns a client plus a RunnerFactory.
type TemporalDialer func(opts client.Options) (client.Client, RunnerFactory, error)

// DefaultDialer connects to a real Temporal cluster using go.temporal.io/sdk.
func DefaultDialer(opts client.Options) (client.Client, RunnerFactory, error) {
	c, err := client.Dial(opts)
	if err != nil {
		return nil, nil, err
	}
	return c, func(cli client.Client, queue string, stopTimeout time.Duration) Runner {
		// sdkworker.New automatically inherits ClientInterceptors that also implement
		// WorkerInterceptor (including telemetry.TemporalInterceptor), so registering
		// it again here would stack duplicate tracing spans.
		return sdkworker.New(cli, queue, sdkworker.Options{
			WorkerStopTimeout: stopTimeout,
		})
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
	if listen == nil {
		listen = net.Listen
	}
	if dial == nil {
		dial = DefaultDialer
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
		// Never echo the raw DSN (may contain embedded credentials).
		return errors.New("worker: connect postgres: invalid DATABASE_URL")
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("worker: connect postgres: %w", err)
	}
	defer pool.Close()

	if err := migrations.Up(ctx, pool); err != nil {
		return fmt.Errorf("worker: migrate postgres: %w", err)
	}

	dialOpts := client.Options{
		HostPort:  cfg.TemporalAddress,
		Namespace: cfg.TemporalNamespace,
		Logger:    tlog.NewStructuredLogger(logger),
	}
	if ic, icErr := telemetry.TemporalInterceptor(); icErr == nil && ic != nil {
		dialOpts.Interceptors = []interceptor.ClientInterceptor{ic}
	}

	tClient, newRunner, err := dial(dialOpts)
	if err != nil {
		return fmt.Errorf("worker: dial temporal: %w", err)
	}
	if tClient != nil {
		defer tClient.Close()
	}

	if psp == nil && cfg.BankSimulatorURL != "" {
		psp = bankclient.New(cfg.BankSimulatorURL, 0)
	}

	svc := payments.NewService(pool, ledger.NewStore(pool), idempotency.NewStore(pool), iso20022.DefaultRules())
	acts := workflow.NewActivities(svc, psp)

	w := newRunner(tClient, cfg.TemporalTaskQueue, cfg.ShutdownTimeout)
	w.RegisterWorkflow(workflow.SCTInstPayment)
	w.RegisterActivity(acts)

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("worker: listen on %s: %w", cfg.HTTPAddr, err)
	}

	checkers := []health.Checker{
		health.NewChecker("postgres", pool.Ping),
	}
	if tClient != nil {
		checkers = append(checkers, health.NewChecker("temporal", func(hctx context.Context) error {
			_, err := tClient.CheckHealth(hctx, &client.CheckHealthRequest{})
			return err
		}))
	}

	mux := http.NewServeMux()
	health.NewHandler(2*time.Second, logger, checkers...).Register(mux)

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

	if psp == nil {
		logger.WarnContext(ctx, "temporal worker started without PSP client configured")
	}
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
