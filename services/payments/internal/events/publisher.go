package events

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
)

// OutboxRelay publishes committed PostgreSQL outbox events to Redpanda/Kafka
// using franz-go with idempotent production and sticky-key partitioning by
// aggregate_id.
type OutboxRelay struct {
	client *kgo.Client
}

// NewOutboxRelay connects a franz-go producer to brokers.
func NewOutboxRelay(brokers []string) (*OutboxRelay, error) {
	clean := cleanBrokers(brokers)
	if len(clean) == 0 {
		return nil, errors.New("events: at least one Kafka/Redpanda broker is required")
	}
	cli, err := kgo.NewClient(
		kgo.SeedBrokers(clean...),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.RequiredAcks(kgo.AllISRAcks()),
	)
	if err != nil {
		return nil, fmt.Errorf("events: create kafka client: %w", err)
	}
	return &OutboxRelay{client: cli}, nil
}

// Close flushes and closes the underlying franz-go client.
func (r *OutboxRelay) Close() {
	if r != nil && r.client != nil {
		r.client.Close()
	}
}

// EnsureTopic creates topic with the requested partition count if it does not
// already exist.
func (r *OutboxRelay) EnsureTopic(ctx context.Context, topic string, partitions int32) error {
	if r == nil || r.client == nil {
		return errors.New("events: relay client not initialised")
	}
	if partitions <= 0 {
		partitions = 3
	}
	adm := kadm.NewClient(r.client)
	resp, err := adm.CreateTopics(ctx, partitions, 1, nil, topic)
	if err != nil {
		return fmt.Errorf("events: create topic %s: %w", topic, err)
	}
	if detail, ok := resp[topic]; ok && detail.Err != nil {
		// Ignore TOPIC_ALREADY_EXISTS cleanly so EnsureTopic is idempotent.
		if !strings.Contains(strings.ToUpper(detail.Err.Error()), "TOPIC_ALREADY_EXISTS") {
			return fmt.Errorf("events: create topic %s: %w", topic, detail.Err)
		}
	}
	return nil
}

// PublishOutbox validates and synchronously produces every outbox event to
// payments.events.v1, returning an error on the first failed record.
func (r *OutboxRelay) PublishOutbox(ctx context.Context, rows []ledger.OutboxEvent) (int, error) {
	if r == nil || r.client == nil {
		return 0, errors.New("events: relay client not initialised")
	}
	records := make([]*kgo.Record, 0, len(rows))
	for _, row := range rows {
		rec, err := ToKafkaRecord(row)
		if err != nil {
			return 0, err
		}
		records = append(records, rec)
	}
	if len(records) == 0 {
		return 0, nil
	}
	results := r.client.ProduceSync(ctx, records...)
	if err := results.FirstErr(); err != nil {
		return 0, fmt.Errorf("events: produce outbox batch: %w", err)
	}
	return len(records), nil
}

func cleanBrokers(brokers []string) []string {
	out := make([]string, 0, len(brokers))
	for _, b := range brokers {
		if s := strings.TrimSpace(b); s != "" {
			out = append(out, s)
		}
	}
	return out
}
