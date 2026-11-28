package fraud_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/jaisato/euroclear-instant/services/payments/internal/events"
	"github.com/jaisato/euroclear-instant/services/payments/internal/fraud"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/redistest"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/redpandatest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	redistest.CleanupShared()
	redpandatest.CleanupShared()
	os.Exit(code)
}

func makeReservedEnv(acctID uuid.UUID, amountMinor int64) events.PaymentEnvelope {
	payID := uuid.New()
	return events.PaymentEnvelope{
		EventID:       uuid.New(),
		EventType:     events.EventFundsReserved,
		AggregateType: "payment",
		AggregateID:   payID.String(),
		TraceParent:   "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		Payload: events.PaymentPayload{
			PaymentID:       payID,
			UETR:            uuid.New(),
			EndToEndID:      "E2E-FRAUD-001",
			DebtorAccountID: acctID,
			CreditorIBAN:    "DE89370400440532013000",
			CreditorBIC:     "COBADEFFXXX",
			AmountMinor:     amountMinor,
			Currency:        "EUR",
		},
	}
}

func TestRedisLuaSlidingWindowVelocityExpiryAndConcurrentDedup(t *testing.T) {
	rdb := redistest.Shared(t).NewClient(t)
	ctx := context.Background()

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	eval := fraud.NewEvaluator(rdb, fraud.Rules{
		WindowDuration:          60 * time.Second,
		MaxTxPerWindow:          2,
		MaxAmountPerWindowMinor: 30_000,
		HighValueThresholdMinor: 25_000,
		DedupTTL:                time.Hour,
	}).WithClock(func() time.Time { return now })

	acct := uuid.New()

	// Non-FundsReserved events are skipped without touching Redis velocity.
	skipEnv := makeReservedEnv(acct, 100_000)
	skipEnv.EventType = events.EventPaymentSettled
	if dec, err := eval.Evaluate(ctx, skipEnv); err != nil || !dec.Skipped || len(dec.Alerts) != 0 {
		t.Fatalf("skip settled = %+v %v", dec, err)
	}

	// 1st transfer: 10,000 -> clean (count=1, sum=10,000).
	d1, err := eval.Evaluate(ctx, makeReservedEnv(acct, 10_000))
	if err != nil || d1.WindowCount != 1 || d1.WindowSumMinor != 10_000 || len(d1.Alerts) != 0 {
		t.Fatalf("d1 = %+v %v", d1, err)
	}

	// 2nd transfer (concurrent duplicate delivery of the EXACT same event_id):
	// atomic Redis Lua SET NX guarantees exactly 1 goroutine evaluates and the
	// other 7 observe Duplicate=true with zero double-counting!
	env2 := makeReservedEnv(acct, 15_000)
	var processed atomic.Int32
	var dupes atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, err := eval.Evaluate(ctx, env2)
			if err != nil {
				t.Errorf("concurrent eval err: %v", err)
				return
			}
			if d.Duplicate {
				dupes.Add(1)
			} else {
				processed.Add(1)
			}
		}()
	}
	wg.Wait()
	if processed.Load() != 1 || dupes.Load() != 7 {
		t.Fatalf("atomic dedup failed: processed=%d dupes=%d", processed.Load(), dupes.Load())
	}

	// 3rd transfer (+10s, 30,000): breaches ALL THREE rules (count=3>2, sum=55,000>30,000, amount>=25,000)!
	now = now.Add(10 * time.Second)
	d3, err := eval.Evaluate(ctx, makeReservedEnv(acct, 30_000))
	if err != nil || d3.WindowCount != 3 || d3.WindowSumMinor != 55_000 || len(d3.Alerts) != 3 {
		t.Fatalf("d3 = %+v %v", d3, err)
	}

	// Advance clock past the 60 s sliding window: previous 3 entries are evicted!
	now = now.Add(65 * time.Second)
	d4, err := eval.Evaluate(ctx, makeReservedEnv(acct, 5_000))
	if err != nil || d4.WindowCount != 1 || d4.WindowSumMinor != 5_000 || len(d4.Alerts) != 0 {
		t.Fatalf("post-window expiry d4 = %+v %v", d4, err)
	}

	// Nil evaluator guard.
	if _, err := fraud.NewEvaluator(nil, fraud.Rules{}).Evaluate(ctx, env2); err == nil {
		t.Fatal("expected error for nil redis client")
	}
}

func TestEndToEndRedpandaConsumerToPostgresAndFraudAlertsTopic(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, true)
	rdb := redistest.Shared(t).NewClient(t)
	cluster := redpandatest.Shared(t)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Ensure both topics exist.
	relay, err := events.NewOutboxRelay(cluster.Brokers)
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	defer relay.Close()
	if err := relay.EnsureTopic(ctx, events.TopicPaymentsEvents, 1); err != nil {
		t.Fatalf("ensure payments topic: %v", err)
	}
	if err := relay.EnsureTopic(ctx, events.TopicFraudAlerts, 1); err != nil {
		t.Fatalf("ensure fraud topic: %v", err)
	}

	store := fraud.NewStore(pool)
	eval := fraud.NewEvaluator(rdb, fraud.Rules{
		WindowDuration:          5 * time.Minute,
		MaxTxPerWindow:          1,
		MaxAmountPerWindowMinor: 10_000,
		HighValueThresholdMinor: 20_000,
	})

	prodCli, err := kgo.NewClient(kgo.SeedBrokers(cluster.Brokers...))
	if err != nil {
		t.Fatalf("producer client: %v", err)
	}
	defer prodCli.Close()

	proc := fraud.NewProcessor(eval, store, fraud.NewKafkaAlertPublisher(prodCli), nil)

	// Start consumer loop in background.
	groupID := "fraud-test-" + uuid.NewString()
	consumer, err := kgo.NewClient(
		kgo.SeedBrokers(cluster.Brokers...),
		kgo.ConsumerGroup(groupID),
		kgo.ConsumeTopics(events.TopicPaymentsEvents),
		kgo.DisableAutoCommit(),
	)
	if err != nil {
		t.Fatalf("consumer: %v", err)
	}
	defer consumer.Close()

	loopCtx, stopLoop := context.WithCancel(ctx)
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- proc.ConsumeLoop(loopCtx, consumer)
	}()

	// Produce one malformed record (skipped cleanly) + two FundsReserved events
	// for the same debtor account (2nd breaches VELOCITY_COUNT, VELOCITY_AMOUNT, HIGH_VALUE).
	acct := uuid.New()
	p1ID, p2ID := uuid.New(), uuid.New()
	raw1, _ := json.Marshal(events.PaymentPayload{
		PaymentID: p1ID, UETR: uuid.New(), EndToEndID: "E2E-F-1", DebtorAccountID: acct,
		CreditorIBAN: "DE89370400440532013000", CreditorBIC: "COBADEFFXXX", AmountMinor: 5_000, Currency: "EUR",
	})
	raw2, _ := json.Marshal(events.PaymentPayload{
		PaymentID: p2ID, UETR: uuid.New(), EndToEndID: "E2E-F-2", DebtorAccountID: acct,
		CreditorIBAN: "DE89370400440532013000", CreditorBIC: "COBADEFFXXX", AmountMinor: 25_000, Currency: "EUR",
	})

	_ = prodCli.ProduceSync(ctx, &kgo.Record{Topic: events.TopicPaymentsEvents, Key: []byte("bad"), Value: []byte("{bad")}).FirstErr()
	if _, err := relay.PublishOutbox(ctx, []ledger.OutboxEvent{
		{ID: uuid.New(), AggregateType: "payment", AggregateID: p1ID.String(), EventType: events.EventFundsReserved, Payload: raw1, TraceParent: "00-trace-1"},
		{ID: uuid.New(), AggregateType: "payment", AggregateID: p2ID.String(), EventType: events.EventFundsReserved, Payload: raw2, TraceParent: "00-trace-2"},
	}); err != nil {
		t.Fatalf("publish outbox: %v", err)
	}

	// Wait for Postgres fraud_alerts to contain the 3 alerts for p2ID.
	deadline := time.Now().Add(20 * time.Second)
	var persisted []fraud.Alert
	for time.Now().Before(deadline) {
		persisted, err = store.ListRecent(ctx, 10)
		if err != nil {
			t.Fatalf("ListRecent: %v", err)
		}
		if len(persisted) >= 3 {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	stopLoop()
	if err := <-loopDone; err != nil {
		t.Fatalf("ConsumeLoop: %v", err)
	}
	if len(persisted) != 3 {
		t.Fatalf("expected 3 persisted alerts, got %d", len(persisted))
	}

	// Re-saving the same alerts must be strictly idempotent (ON CONFLICT DO NOTHING).
	if err := store.SaveAlerts(ctx, persisted); err != nil {
		t.Fatalf("idempotent SaveAlerts: %v", err)
	}
	after, err := store.ListRecent(ctx, 0)
	if err != nil || len(after) != 3 {
		t.Fatalf("after idempotent save: len=%d err=%v", len(after), err)
	}

	// Verify alerts were also emitted to Redpanda topic fraud.alerts.v1.
	alertReader, err := kgo.NewClient(
		kgo.SeedBrokers(cluster.Brokers...),
		kgo.ConsumeTopics(events.TopicFraudAlerts),
	)
	if err != nil {
		t.Fatalf("alert reader: %v", err)
	}
	defer alertReader.Close()

	gotAlerts := 0
	for gotAlerts < 3 {
		fetches := alertReader.PollFetches(ctx)
		if err := fetches.Err(); err != nil {
			t.Fatalf("poll fraud.alerts.v1: %v", err)
		}
		fetches.EachRecord(func(rec *kgo.Record) {
			var a fraud.Alert
			if err := json.Unmarshal(rec.Value, &a); err != nil {
				t.Errorf("unmarshal alert: %v", err)
				return
			}
			if a.PaymentID == p2ID {
				gotAlerts++
			}
		})
	}
}

type failingStore struct{ err error }

func (f failingStore) SaveAlerts(context.Context, []fraud.Alert) error { return f.err }

type failingPub struct{ err error }

func (f failingPub) PublishAlert(context.Context, fraud.Alert) error { return f.err }

func TestStorePublisherAndProcessorErrorPaths(t *testing.T) {
	ctx := context.Background()
	rdb := redistest.Shared(t).NewClient(t)

	var nilStore *fraud.Store
	if err := nilStore.SaveAlerts(ctx, nil); err == nil {
		t.Fatal("expected nil store error")
	}
	if _, err := nilStore.ListRecent(ctx, 10); err == nil {
		t.Fatal("expected nil store list error")
	}
	var nilPub *fraud.KafkaAlertPublisher
	if err := nilPub.PublishAlert(ctx, fraud.Alert{}); err == nil {
		t.Fatal("expected nil publisher error")
	}

	eval := fraud.NewEvaluator(rdb, fraud.Rules{HighValueThresholdMinor: 100})
	env := makeReservedEnv(uuid.New(), 500)
	raw, _ := json.Marshal(env.Payload)
	rec1, _ := events.ToKafkaRecord(ledger.OutboxEvent{
		ID: uuid.New(), AggregateType: "payment", AggregateID: env.Payload.PaymentID.String(),
		EventType: events.EventFundsReserved, Payload: raw,
	})
	procStoreErr := fraud.NewProcessor(eval, failingStore{err: errors.New("db down")}, nil, nil)
	if _, err := procStoreErr.HandleRecord(ctx, rec1); err == nil {
		t.Fatal("expected store error")
	}

	rec2, _ := events.ToKafkaRecord(ledger.OutboxEvent{
		ID: uuid.New(), AggregateType: "payment", AggregateID: env.Payload.PaymentID.String(),
		EventType: events.EventFundsReserved, Payload: raw,
	})
	procPubErr := fraud.NewProcessor(eval, nil, failingPub{err: errors.New("kafka down")}, nil)
	if _, err := procPubErr.HandleRecord(ctx, rec2); err == nil {
		t.Fatal("expected publish error")
	}

	// Cancelled context triggers evaluator error inside HandleRecord & Evaluate.
	cCtx, cCancel := context.WithCancel(ctx)
	cCancel()
	if _, err := procPubErr.HandleRecord(cCtx, rec2); err == nil {
		t.Fatal("expected cancelled eval error")
	}

	// Store nil Details defaulting + DB constraint error + cancelled ListRecent.
	pool := pgtest.Shared(t).NewDatabase(t, true)
	st := fraud.NewStore(pool)
	if err := st.SaveAlerts(ctx, []fraud.Alert{{
		ID: uuid.New(), EventID: uuid.New(), PaymentID: uuid.New(), DebtorAccountID: uuid.New(),
		CreditorIBAN: "DE89370400440532013000", RuleCode: fraud.RuleHighValueTransfer,
		Severity: fraud.SeverityMedium, AmountMinor: 100, CreatedAt: time.Now().UTC(),
	}}); err != nil {
		t.Fatalf("SaveAlerts nil details: %v", err)
	}
	if err := st.SaveAlerts(ctx, []fraud.Alert{{
		ID: uuid.New(), EventID: uuid.New(), PaymentID: uuid.New(), DebtorAccountID: uuid.New(),
		CreditorIBAN: "DE89370400440532013000", RuleCode: "BAD", Severity: "invalid_sev",
		AmountMinor: 100, CreatedAt: time.Now().UTC(),
	}}); err == nil {
		t.Fatal("expected DB check violation error")
	}
	if err := st.SaveAlerts(ctx, []fraud.Alert{{Details: map[string]any{"bad": make(chan int)}}}); err == nil {
		t.Fatal("expected details marshal error")
	}
	if _, err := st.ListRecent(cCtx, 10); err == nil {
		t.Fatal("expected cancelled ListRecent error")
	}

	// KafkaAlertPublisher marshal & cancelled context errors.
	cluster := redpandatest.Shared(t)
	cli, err := kgo.NewClient(kgo.SeedBrokers(cluster.Brokers...))
	if err != nil {
		t.Fatalf("kgo client: %v", err)
	}
	defer cli.Close()
	if err := fraud.NewKafkaAlertPublisher(cli).PublishAlert(ctx, fraud.Alert{Details: map[string]any{"bad": make(chan int)}}); err == nil {
		t.Fatal("expected PublishAlert marshal error")
	}
	if err := fraud.NewKafkaAlertPublisher(cli).PublishAlert(cCtx, fraud.Alert{
		ID: uuid.New(), EventID: uuid.New(), DebtorAccountID: uuid.New(), RuleCode: fraud.RuleVelocityCount,
	}); err == nil {
		t.Fatal("expected cancelled PublishAlert error")
	}

	// ConsumeLoop handles store errors without crashing and exits cleanly on cancel.
	badConsumer, err := kgo.NewClient(
		kgo.SeedBrokers(cluster.Brokers...),
		kgo.ConsumerGroup("fraud-err-"+uuid.NewString()),
		kgo.ConsumeTopics(events.TopicPaymentsEvents),
		kgo.DisableAutoCommit(),
	)
	if err != nil {
		t.Fatalf("bad consumer: %v", err)
	}
	defer badConsumer.Close()
	errLoopCtx, errLoopCancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer errLoopCancel()
	errProc := fraud.NewProcessor(fraud.NewEvaluator(rdb, fraud.Rules{HighValueThresholdMinor: 100}), failingStore{err: errors.New("db down")}, nil, nil)
	if err := errProc.ConsumeLoop(errLoopCtx, badConsumer); err != nil {
		t.Fatalf("ConsumeLoop with store error returned: %v", err)
	}
}
