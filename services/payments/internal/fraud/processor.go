package fraud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/jaisato/euroclear-instant/services/payments/internal/events"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
)

const (
	retryBackoff = 250 * time.Millisecond
	drainTimeout = 5 * time.Second
)

// AlertStore persists evaluated fraud alerts.
type AlertStore interface {
	SaveAlerts(ctx context.Context, alerts []Alert) error
}

// AlertPublisher emits fraud alerts to the fraud.alerts.v1 topic.
type AlertPublisher interface {
	PublishAlert(ctx context.Context, alert Alert) error
}

// KafkaAlertPublisher publishes alerts to fraud.alerts.v1 via franz-go.
type KafkaAlertPublisher struct {
	client *kgo.Client
}

// NewKafkaAlertPublisher wraps an existing franz-go client.
func NewKafkaAlertPublisher(cli *kgo.Client) *KafkaAlertPublisher {
	return &KafkaAlertPublisher{client: cli}
}

// PublishAlert serialises alert as JSON and synchronously produces it to
// fraud.alerts.v1 partitioned by debtor_account_id.
func (p *KafkaAlertPublisher) PublishAlert(ctx context.Context, alert Alert) error {
	if p == nil || p.client == nil {
		return errors.New("fraud publisher: kafka client not configured")
	}
	payload, err := json.Marshal(alert)
	if err != nil {
		return fmt.Errorf("fraud publisher: marshal alert: %w", err)
	}
	headers := []kgo.RecordHeader{
		{Key: "alertId", Value: []byte(alert.ID.String())},
		{Key: events.HeaderEventID, Value: []byte(alert.EventID.String())},
		{Key: "ruleCode", Value: []byte(alert.RuleCode)},
		{Key: "severity", Value: []byte(alert.Severity)},
	}
	if alert.TraceParent != "" {
		headers = append(headers, kgo.RecordHeader{Key: events.HeaderTraceParent, Value: []byte(alert.TraceParent)})
	}
	rec := &kgo.Record{
		Topic:   events.TopicFraudAlerts,
		Key:     []byte(alert.DebtorAccountID.String()),
		Value:   payload,
		Headers: headers,
	}
	if err := p.client.ProduceSync(ctx, rec).FirstErr(); err != nil {
		return fmt.Errorf("fraud publisher: produce %s: %w", alert.RuleCode, err)
	}
	return nil
}

// Processor consumes payments.events.v1 records, runs atomic Redis Lua fraud
// evaluation, persists alerts in PostgreSQL, emits alerts to fraud.alerts.v1,
// and only then marks the event completed in Redis.
type Processor struct {
	eval   *Evaluator
	store  AlertStore
	pub    AlertPublisher
	logger *slog.Logger
}

// NewProcessor constructs a fraud event Processor.
func NewProcessor(eval *Evaluator, store AlertStore, pub AlertPublisher, logger *slog.Logger) *Processor {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Processor{
		eval:   eval,
		store:  store,
		pub:    pub,
		logger: logger,
	}
}

// HandleRecord parses a payments.events.v1 Kafka record, evaluates fraud rules
// using event time, persists any alerts atomically, publishes them to
// fraud.alerts.v1, and marks the event completed in Redis so transient
// downstream failures never silently lose alerts on Kafka redelivery.
func (p *Processor) HandleRecord(ctx context.Context, rec *kgo.Record) (Decision, error) {
	env, err := events.FromKafkaRecord(rec)
	if err != nil {
		return Decision{}, fmt.Errorf("fraud processor: decode record: %w", err)
	}
	ctx = telemetry.ContextWithTraceParent(ctx, env.TraceParent)
	ctx, span := telemetry.Tracer().Start(ctx, "fraud.evaluate",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("messaging.system", "kafka"),
			attribute.String("messaging.destination.name", rec.Topic),
			attribute.String("euroclear.event_type", env.EventType),
		),
	)
	defer span.End()

	dec, err := p.eval.EvaluateAt(ctx, env, rec.Timestamp)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return Decision{}, err
	}
	if dec.Duplicate || dec.Skipped {
		return dec, nil
	}
	if len(dec.Alerts) > 0 {
		if p.store != nil {
			if err := p.store.SaveAlerts(ctx, dec.Alerts); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				return Decision{}, err
			}
		}
		if p.pub != nil {
			for _, alert := range dec.Alerts {
				if err := p.pub.PublishAlert(ctx, alert); err != nil {
					span.RecordError(err)
					span.SetStatus(codes.Error, err.Error())
					return Decision{}, err
				}
			}
		}
	}
	if err := p.eval.MarkCompleted(ctx, env); err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return Decision{}, err
	}
	for _, alert := range dec.Alerts {
		telemetry.RecordFraudAlert(ctx, alert.RuleCode, alert.Severity)
	}
	return dec, nil
}

// ConsumeLoop polls consumer until ctx is cancelled, processing each partition
// independently, committing only succeeded records, and rewinding any partition
// that hit a transient error so no record is ever skipped or committed past.
func (p *Processor) ConsumeLoop(ctx context.Context, consumer *kgo.Client) error {
	for {
		fetches := consumer.PollFetches(ctx)
		if fetches.IsClientClosed() || ctx.Err() != nil {
			consumer.AllowRebalance()
			return nil
		}

		// Use a bounded drain context for already-polled records so SIGTERM
		// lets in-flight Postgres/Kafka writes finish and commit cleanly.
		drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), drainTimeout)

		var toCommit []*kgo.Record
		rewind := make(map[string]map[int32]kgo.EpochOffset)

		fetches.EachPartition(func(part kgo.FetchTopicPartition) {
			if part.Err != nil {
				p.logger.ErrorContext(drainCtx, "fraud partition fetch error",
					"topic", part.Topic, "partition", part.Partition, "error", part.Err)
				return
			}
			for _, rec := range part.Records {
				if _, err := p.HandleRecord(drainCtx, rec); err != nil {
					if errors.Is(err, events.ErrInvalidEvent) {
						p.logger.WarnContext(drainCtx, "skipping malformed payment event",
							"topic", part.Topic, "partition", part.Partition, "offset", rec.Offset, "error", err)
						toCommit = append(toCommit, rec)
						continue
					}
					p.logger.ErrorContext(drainCtx, "fraud record processing failed; rewinding partition",
						"topic", part.Topic, "partition", part.Partition, "offset", rec.Offset, "error", err)
					if rewind[part.Topic] == nil {
						rewind[part.Topic] = make(map[int32]kgo.EpochOffset)
					}
					rewind[part.Topic][part.Partition] = kgo.EpochOffset{
						Epoch:  rec.LeaderEpoch,
						Offset: rec.Offset,
					}
					break
				}
				toCommit = append(toCommit, rec)
			}
		})

		if len(toCommit) > 0 {
			if err := consumer.CommitRecords(drainCtx, toCommit...); err != nil {
				p.logger.ErrorContext(drainCtx, "fraud offset commit failed", "error", err)
			}
		}
		if len(rewind) > 0 {
			consumer.SetOffsets(rewind)
		}
		drainCancel()
		consumer.AllowRebalance()

		if len(rewind) > 0 {
			timer := time.NewTimer(retryBackoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
		}
	}
}
