package events_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/jaisato/euroclear-instant/services/payments/internal/events"
	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/redpandatest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	redpandatest.CleanupShared()
	os.Exit(code)
}

func TestJSONSchemaFileIsValidDraft202012(t *testing.T) {
	path := filepath.Join("..", "..", "..", "..", "contracts", "events", "payments.events.v1.schema.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	if doc["$schema"] != "https://json-schema.org/draft/2020-12/schema" {
		t.Fatalf("unexpected $schema: %v", doc["$schema"])
	}
}

func TestParseAndValidateContractErrors(t *testing.T) {
	uid := uuid.New()
	valid := func(m map[string]any) []byte {
		b, _ := json.Marshal(m)
		return b
	}

	cases := []struct {
		name      string
		eventType string
		payload   []byte
	}{
		{"unknown event type", "UnknownEvent", []byte(`{}`)},
		{"unknown json field", events.EventPaymentReverted, []byte(`{"extra":1}`)},
		{"trailing json garbage", events.EventPaymentReverted, append(valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR"}), []byte(" garbage")...)},
		{"reason too long", events.EventPaymentReverted, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR", "reason": string(make([]byte, 141))})},
		{"non-canonical lowercase IBAN", events.EventFundsReserved, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR", "creditor_iban": "de89370400440532013000", "creditor_bic": "COBADEFFXXX"})},
		{"non-canonical lowercase BIC", events.EventFundsReserved, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR", "creditor_iban": "DE89370400440532013000", "creditor_bic": "cobadeffxxx"})},
		{"missing uuids", events.EventPaymentReverted, valid(map[string]any{"end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR"})},
		{"bad e2e", events.EventPaymentReverted, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "//bad", "amount_minor": 100, "currency": "EUR"})},
		{"zero amount", events.EventPaymentReverted, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 0, "currency": "EUR"})},
		{"non-EUR currency", events.EventPaymentReverted, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "USD"})},
		{"FundsReserved bad IBAN", events.EventFundsReserved, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR", "creditor_iban": "BAD", "creditor_bic": "COBADEFFXXX"})},
		{"FundsReserved bad BIC", events.EventFundsReserved, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR", "creditor_iban": "DE89370400440532013000", "creditor_bic": "BAD"})},
		{"PaymentSettled missing settlement account", events.EventPaymentSettled, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR", "creditor_iban": "DE89370400440532013000"})},
		{"PaymentSettled bad IBAN", events.EventPaymentSettled, valid(map[string]any{"payment_id": uid, "uetr": uid, "debtor_account_id": uid, "settlement_account_id": uid, "end_to_end_id": "E2E-1", "amount_minor": 100, "currency": "EUR", "creditor_iban": "BAD"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := events.ParseAndValidate(tc.eventType, tc.payload); !errors.Is(err, events.ErrInvalidEvent) {
				t.Fatalf("got %v, want ErrInvalidEvent", err)
			}
		})
	}

	if _, err := events.ToKafkaRecord(ledger.OutboxEvent{}); !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("empty outbox = %v", err)
	}
	if _, err := events.FromKafkaRecord(nil); !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("nil record = %v", err)
	}
	if _, err := events.FromKafkaRecord(&kgo.Record{}); !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("missing headers = %v", err)
	}
	if _, err := events.FromKafkaRecord(&kgo.Record{
		Headers: []kgo.RecordHeader{{Key: events.HeaderEventID, Value: []byte(uid.String())}},
		Value:   []byte(`{}`),
	}); !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("bad event type header = %v", err)
	}

	// Debezium JsonConverter schemaless wire format (quoted headers + literal null traceparent) + key mismatch guard.
	evID := uuid.New()
	debeziumPayload := valid(map[string]any{
		"payment_id":        uid,
		"uetr":              uid,
		"debtor_account_id": uid,
		"end_to_end_id":     "E2E-DBZ",
		"amount_minor":      500,
		"currency":          "EUR",
		"reason":            "TM01",
	})
	env, err := events.FromKafkaRecord(&kgo.Record{
		Key:   []byte(uid.String()),
		Value: debeziumPayload,
		Headers: []kgo.RecordHeader{
			{Key: events.HeaderEventID, Value: []byte(`"` + evID.String() + `"`)},
			{Key: events.HeaderEventType, Value: []byte(`"PaymentUncertain"`)},
			{Key: events.HeaderAggregateType, Value: []byte(`"payment"`)},
			{Key: events.HeaderTraceParent, Value: []byte(`null`)},
		},
	})
	if err != nil || env.EventID != evID || env.EventType != events.EventPaymentUncertain || env.TraceParent != "" {
		t.Fatalf("debezium record decode = %+v %v", env, err)
	}
	if _, err := events.FromKafkaRecord(&kgo.Record{
		Key:   []byte(uuid.NewString()), // mismatches payment_id!
		Value: debeziumPayload,
		Headers: []kgo.RecordHeader{
			{Key: events.HeaderEventID, Value: []byte(evID.String())},
			{Key: events.HeaderEventType, Value: []byte(events.EventPaymentUncertain)},
		},
	}); !errors.Is(err, events.ErrInvalidEvent) {
		t.Fatalf("expected key mismatch error, got %v", err)
	}

	// Nil/empty broker validation.
	if _, err := events.NewOutboxRelay(nil); err == nil {
		t.Fatal("expected error for empty brokers")
	}
	var nilRelay *events.OutboxRelay
	nilRelay.Close()
	if err := nilRelay.EnsureTopic(context.Background(), events.TopicPaymentsEvents, 3); err == nil {
		t.Fatal("expected nil relay EnsureTopic error")
	}
	if _, err := nilRelay.PublishOutbox(context.Background(), nil); err == nil {
		t.Fatal("expected nil relay PublishOutbox error")
	}
}

// TestOutboxCrashRecoveryAndRedpandaContract proves the Transactional Outbox
// invariant end-to-end: payments committed in PostgreSQL (even if the API
// crashes before publishing) are relayed to Redpanda payments.events.v1
// partitioned by aggregate_id with valid v1 payloads and W3C traceparent headers.
func TestOutboxCrashRecoveryAndRedpandaContract(t *testing.T) {
	// Start shared containers before starting the test deadline so cold pulls do not expire ctx.
	pool := pgtest.Shared(t).NewDatabase(t, true)
	cluster := redpandatest.Shared(t)

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	ls := ledger.NewStore(pool)
	svc := payments.NewService(pool, ls, idempotency.NewStore(pool), iso20022.DefaultRules())

	omnibus, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES9121000418450200051332", BIC: "CAIXESBBXXX", HolderName: "Omnibus",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("create omnibus: %v", err)
	}
	debtor, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", HolderName: "Alice Garcia",
		Kind: ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("create debtor: %v", err)
	}
	if _, err := ls.PostJournal(ctx, ledger.JournalInput{
		Reference: "fund-outbox-test", Description: "Initial funding",
		Postings: []ledger.PostingInput{
			{AccountID: omnibus.ID, AmountMinor: -50_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 50_000, Bucket: ledger.BucketAvailable},
		},
	}); err != nil {
		t.Fatalf("fund debtor: %v", err)
	}

	trace := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	// Payment 1: FundsReserved -> PaymentUncertain -> PaymentSettled
	res1, err := svc.Initiate(ctx, "idem-ob-1", trace, payments.CreateRequest{
		DebtorAccountID: debtor.ID,
		CreditorIBAN:    "DE89370400440532013000",
		CreditorBIC:     "COBADEFFXXX",
		CreditorName:    "Bob Mueller",
		AmountMinor:     12_000,
		EndToEndID:      "E2E-OUTBOX-1",
	})
	if err != nil {
		t.Fatalf("initiate p1: %v", err)
	}
	var p1 payments.Payment
	_ = json.Unmarshal(res1.Body, &p1)
	if _, err := svc.MarkUncertain(ctx, p1.ID, "TM01", trace); err != nil {
		t.Fatalf("mark uncertain: %v", err)
	}
	if _, err := svc.SettlePayment(ctx, p1.ID, omnibus.ID, "ACCP", trace); err != nil {
		t.Fatalf("settle p1: %v", err)
	}

	// Payment 2: FundsReserved -> PaymentReverted
	res2, err := svc.Initiate(ctx, "idem-ob-2", trace, payments.CreateRequest{
		DebtorAccountID: debtor.ID,
		CreditorIBAN:    "FR7630006000011234567890189",
		CreditorBIC:     "BNPAFRPPXXX",
		CreditorName:    "Claire Dupont",
		AmountMinor:     5_000,
		EndToEndID:      "E2E-OUTBOX-2",
	})
	if err != nil {
		t.Fatalf("initiate p2: %v", err)
	}
	var p2 payments.Payment
	_ = json.Unmarshal(res2.Body, &p2)
	if _, err := svc.RevertPayment(ctx, p2.ID, "AC04", trace); err != nil {
		t.Fatalf("revert p2: %v", err)
	}

	// Simulate crash recovery: a completely fresh OutboxRelay reads committed
	// PostgreSQL outbox rows after the transaction committed and publishes to Redpanda.
	outboxRows, err := ls.ListOutbox(ctx, 20)
	if err != nil || len(outboxRows) != 5 {
		t.Fatalf("ListOutbox = %d rows, err=%v", len(outboxRows), err)
	}

	relay, err := events.NewOutboxRelay(cluster.Brokers)
	if err != nil {
		t.Fatalf("NewOutboxRelay: %v", err)
	}
	defer relay.Close()

	if err := relay.EnsureTopic(ctx, "", 3); err == nil {
		t.Fatal("expected blank topic error")
	}

	if err := relay.EnsureTopic(ctx, events.TopicPaymentsEvents, 3); err != nil {
		t.Fatalf("EnsureTopic: %v", err)
	}
	// Idempotent second EnsureTopic call succeeds.
	if err := relay.EnsureTopic(ctx, events.TopicPaymentsEvents, 3); err != nil {
		t.Fatalf("EnsureTopic idempotent: %v", err)
	}
	if n, err := relay.PublishOutbox(ctx, nil); err != nil || n != 0 {
		t.Fatalf("empty publish = %d %v", n, err)
	}
	if _, err := relay.PublishOutbox(ctx, []ledger.OutboxEvent{{}}); err == nil {
		t.Fatal("expected contract validation error for invalid outbox event")
	}

	published, err := relay.PublishOutbox(ctx, outboxRows)
	if err != nil || published != 5 {
		t.Fatalf("PublishOutbox = %d %v", published, err)
	}

	// Consume all 5 records from Redpanda and verify partition affinity,
	// headers, traceparent, and v1 schema validity.
	consumer, err := kgo.NewClient(
		kgo.SeedBrokers(cluster.Brokers...),
		kgo.ConsumeTopics(events.TopicPaymentsEvents),
	)
	if err != nil {
		t.Fatalf("create consumer: %v", err)
	}
	defer consumer.Close()

	gotByType := map[string]int{}
	partitionsByPayment := map[string]int32{}
	received := 0
	for received < 5 {
		fetches := consumer.PollFetches(ctx)
		if err := fetches.Err(); err != nil {
			t.Fatalf("poll fetches: %v", err)
		}
		fetches.EachRecord(func(rec *kgo.Record) {
			received++
			env, err := events.FromKafkaRecord(rec)
			if err != nil {
				t.Errorf("FromKafkaRecord failed: %v", err)
				return
			}
			if env.TraceParent != trace {
				t.Errorf("traceparent = %q, want %q", env.TraceParent, trace)
			}
			if prev, ok := partitionsByPayment[env.AggregateID]; ok && prev != rec.Partition {
				t.Errorf("aggregate %s split across partitions %d and %d", env.AggregateID, prev, rec.Partition)
			}
			partitionsByPayment[env.AggregateID] = rec.Partition
			gotByType[env.EventType]++
		})
	}

	if gotByType[events.EventFundsReserved] != 2 ||
		gotByType[events.EventPaymentUncertain] != 1 ||
		gotByType[events.EventPaymentSettled] != 1 ||
		gotByType[events.EventPaymentReverted] != 1 {
		t.Fatalf("unexpected event counts: %+v", gotByType)
	}
}
