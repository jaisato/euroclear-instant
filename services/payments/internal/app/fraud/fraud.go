// Package fraud wires the fraud-detector Redpanda consumer process alongside
// an HTTP /livez /readyz health server.
package fraud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/jaisato/euroclear-instant/services/payments/internal/events"
	"github.com/jaisato/euroclear-instant/services/payments/internal/fraud"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
	"github.com/jaisato/euroclear-instant/services/payments/migrations"
)

// ServiceName identifies this binary in logs, traces and health checks.
const ServiceName = "fraud-detector"

// ConsumerGroup is the Kafka/Redpanda consumer group ID for fraud-detector.
const ConsumerGroup = "euroclear-fraud-detector"

// ListenFunc matches net.Listen so tests can bind ephemeral ports.
type ListenFunc func(network, address string) (net.Listener, error)

// Run connects PostgreSQL, Redis, and Redpanda, ensures topics exist, serves
// /livez and /readyz, and runs the fraud consumer loop until ctx is cancelled.
func Run(ctx context.Context, getenv config.Getenv, stdout io.Writer, listen ListenFunc) error {
	cfg, err := config.Load(ServiceName, getenv)
	if err != nil {
		return err
	}
	if cfg.DatabaseURL == "" {
		return errors.New("fraud: DATABASE_URL is required")
	}
	if cfg.RedisURL == "" {
		return errors.New("fraud: REDIS_URL is required")
	}
	if len(cfg.KafkaBrokers) == 0 {
		return errors.New("fraud: KAFKA_BROKERS is required")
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
		return errors.New("fraud: connect postgres: invalid DATABASE_URL")
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return fmt.Errorf("fraud: connect postgres: %w", err)
	}
	defer pool.Close()

	if err := migrations.Up(ctx, pool); err != nil {
		return fmt.Errorf("fraud: migrate postgres: %w", err)
	}

	redisOpts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return errors.New("fraud: connect redis: invalid REDIS_URL")
	}
	rdb := redis.NewClient(redisOpts)
	defer func() { _ = rdb.Close() }()

	if err := ensureTopics(ctx, cfg.KafkaBrokers); err != nil {
		return err
	}

	kafkaCli, err := kgo.NewClient(
		kgo.SeedBrokers(cfg.KafkaBrokers...),
		kgo.ConsumerGroup(ConsumerGroup),
		kgo.ConsumeTopics(events.TopicPaymentsEvents),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
		kgo.RequiredAcks(kgo.AllISRAcks()),
	)
	if err != nil {
		return fmt.Errorf("fraud: create kafka client: %w", err)
	}
	defer kafkaCli.CloseAllowingRebalance()

	proc := fraud.NewProcessor(
		fraud.NewEvaluator(rdb, fraud.DefaultRules()),
		fraud.NewStore(pool),
		fraud.NewKafkaAlertPublisher(kafkaCli),
		logger,
	)

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("fraud: listen on %s: %w", cfg.HTTPAddr, err)
	}

	mux := http.NewServeMux()
	health.NewHandler(2*time.Second, logger,
		health.NewChecker("kafka", kafkaCli.Ping),
		health.NewChecker("postgres", pool.Ping),
		health.NewChecker("redis", func(hctx context.Context) error { return rdb.Ping(hctx).Err() }),
	).Register(mux)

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

	logger.InfoContext(ctx, "fraud detector started",
		"brokers", cfg.KafkaBrokers,
		"group", ConsumerGroup,
		"health_addr", ln.Addr().String(),
	)

	loopErr := proc.ConsumeLoop(runCtx, kafkaCli)
	cancel()
	httpErr := <-httpDone
	logger.InfoContext(context.WithoutCancel(ctx), "fraud detector stopped")

	if loopErr != nil {
		return fmt.Errorf("fraud: consume loop: %w", loopErr)
	}
	return httpErr
}

func ensureTopics(ctx context.Context, brokers []string) error {
	relay, err := events.NewOutboxRelay(brokers)
	if err != nil {
		return fmt.Errorf("fraud: kafka admin client: %w", err)
	}
	defer relay.Close()
	if err := relay.EnsureTopic(ctx, events.TopicPaymentsEvents, 3); err != nil {
		return fmt.Errorf("fraud: ensure topic %s: %w", events.TopicPaymentsEvents, err)
	}
	if err := relay.EnsureTopic(ctx, events.TopicFraudAlerts, 3); err != nil {
		return fmt.Errorf("fraud: ensure topic %s: %w", events.TopicFraudAlerts, err)
	}
	return nil
}
