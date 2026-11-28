package fraud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/jaisato/euroclear-instant/services/payments/internal/events"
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
// evaluation, persists alerts in PostgreSQL, and emits alerts to fraud.alerts.v1.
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

// HandleRecord parses a payments.events.v1 Kafka record, evaluates fraud rules,
// persists any alerts idempotently, and publishes them to fraud.alerts.v1.
func (p *Processor) HandleRecord(ctx context.Context, rec *kgo.Record) (Decision, error) {
	env, err := events.FromKafkaRecord(rec)
	if err != nil {
		return Decision{}, fmt.Errorf("fraud processor: decode record: %w", err)
	}
	dec, err := p.eval.Evaluate(ctx, env)
	if err != nil {
		return Decision{}, err
	}
	if dec.Duplicate || dec.Skipped || len(dec.Alerts) == 0 {
		return dec, nil
	}
	if p.store != nil {
		if err := p.store.SaveAlerts(ctx, dec.Alerts); err != nil {
			return Decision{}, err
		}
	}
	if p.pub != nil {
		for _, alert := range dec.Alerts {
			if err := p.pub.PublishAlert(ctx, alert); err != nil {
				return Decision{}, err
			}
		}
	}
	return dec, nil
}

// ConsumeLoop polls consumer until ctx is cancelled, processing each record and
// committing offsets only after successful handling.
func (p *Processor) ConsumeLoop(ctx context.Context, consumer *kgo.Client) error {
	for {
		fetches := consumer.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if errs := fetches.Errors(); len(errs) > 0 {
			for _, fe := range errs {
				p.logger.ErrorContext(ctx, "fraud consumer fetch error", "topic", fe.Topic, "error", fe.Err)
			}
			continue
		}
		var handleErr error
		fetches.EachRecord(func(rec *kgo.Record) {
			if handleErr != nil {
				return
			}
			if _, err := p.HandleRecord(ctx, rec); err != nil {
				if errors.Is(err, events.ErrInvalidEvent) {
					p.logger.WarnContext(ctx, "skipping malformed payment event", "offset", rec.Offset, "error", err)
					return
				}
				handleErr = err
			}
		})
		if handleErr != nil {
			p.logger.ErrorContext(ctx, "fraud record processing failed", "error", handleErr)
			continue
		}
		if err := consumer.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			p.logger.ErrorContext(ctx, "fraud offset commit failed", "error", err)
		}
	}
}
