// Package events defines the canonical Redpanda/Kafka event contracts for
// EuroClear Instant (payments.events.v1 and fraud.alerts.v1), validates outbox
// payloads against the v1 schema, and relays committed PostgreSQL outbox rows
// to Kafka/Redpanda using franz-go.
package events

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
)

// Canonical Kafka/Redpanda topic names and header keys (aligned with Debezium Outbox Event Router).
const (
	TopicPaymentsEvents = "payments.events.v1"
	TopicFraudAlerts    = "fraud.alerts.v1"

	HeaderEventID       = "id"
	HeaderEventType     = "eventType"
	HeaderAggregateType = "aggregateType"
	HeaderTraceParent   = "traceparent"
)

// Canonical payment lifecycle event types emitted to payments.events.v1.
const (
	EventFundsReserved    = "FundsReserved"
	EventPaymentSettled   = "PaymentSettled"
	EventPaymentReverted  = "PaymentReverted"
	EventPaymentUncertain = "PaymentUncertain"
)

// ErrInvalidEvent indicates an event payload or envelope violates the v1 contract.
var ErrInvalidEvent = errors.New("events: contract violation")

// PaymentPayload is the canonical JSON payload schema for payments.events.v1.
type PaymentPayload struct {
	PaymentID           uuid.UUID  `json:"payment_id"`
	UETR                uuid.UUID  `json:"uetr"`
	EndToEndID          string     `json:"end_to_end_id"`
	DebtorAccountID     uuid.UUID  `json:"debtor_account_id"`
	SettlementAccountID *uuid.UUID `json:"settlement_account_id,omitempty"`
	CreditorIBAN        string     `json:"creditor_iban,omitempty"`
	CreditorBIC         string     `json:"creditor_bic,omitempty"`
	AmountMinor         int64      `json:"amount_minor"`
	Currency            string     `json:"currency"`
	Reason              string     `json:"reason,omitempty"`
}

// PaymentEnvelope pairs Kafka/Debezium headers with the parsed PaymentPayload.
type PaymentEnvelope struct {
	EventID       uuid.UUID      `json:"event_id"`
	EventType     string         `json:"event_type"`
	AggregateType string         `json:"aggregate_type"`
	AggregateID   string         `json:"aggregate_id"`
	TraceParent   string         `json:"trace_parent,omitempty"`
	Payload       PaymentPayload `json:"payload"`
}

// ParseAndValidate decodes and verifies a payments.events.v1 JSON payload
// according to eventType.
func ParseAndValidate(eventType string, raw []byte) (PaymentPayload, error) {
	switch eventType {
	case EventFundsReserved, EventPaymentSettled, EventPaymentReverted, EventPaymentUncertain:
	default:
		return PaymentPayload{}, fmt.Errorf("%w: unknown event_type %q", ErrInvalidEvent, eventType)
	}
	var p PaymentPayload
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return PaymentPayload{}, fmt.Errorf("%w: decode payload: %w", ErrInvalidEvent, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return PaymentPayload{}, fmt.Errorf("%w: trailing data after payload JSON", ErrInvalidEvent)
	}
	if p.PaymentID == uuid.Nil || p.UETR == uuid.Nil || p.DebtorAccountID == uuid.Nil {
		return PaymentPayload{}, fmt.Errorf("%w: payment_id, uetr, and debtor_account_id are required", ErrInvalidEvent)
	}
	if err := iso20022.ValidateEndToEndID(p.EndToEndID); err != nil {
		return PaymentPayload{}, fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	if p.AmountMinor <= 0 {
		return PaymentPayload{}, fmt.Errorf("%w: amount_minor must be positive", ErrInvalidEvent)
	}
	if p.Currency != iso20022.CurrencyEUR {
		return PaymentPayload{}, fmt.Errorf("%w: currency must be EUR (got %q)", ErrInvalidEvent, p.Currency)
	}
	if utf8.RuneCountInString(p.Reason) > 140 {
		return PaymentPayload{}, fmt.Errorf("%w: reason exceeds 140 chars", ErrInvalidEvent)
	}
	if p.CreditorIBAN != "" {
		if err := validateCanonicalIBAN(p.CreditorIBAN); err != nil {
			return PaymentPayload{}, fmt.Errorf("%w: creditor_iban: %w", ErrInvalidEvent, err)
		}
	}
	if p.CreditorBIC != "" {
		if err := validateCanonicalBIC(p.CreditorBIC); err != nil {
			return PaymentPayload{}, fmt.Errorf("%w: creditor_bic: %w", ErrInvalidEvent, err)
		}
	}
	switch eventType {
	case EventFundsReserved:
		if p.CreditorIBAN == "" || p.CreditorBIC == "" {
			return PaymentPayload{}, fmt.Errorf("%w: creditor_iban and creditor_bic are required for FundsReserved", ErrInvalidEvent)
		}
	case EventPaymentSettled:
		if p.SettlementAccountID == nil || *p.SettlementAccountID == uuid.Nil || p.CreditorIBAN == "" {
			return PaymentPayload{}, fmt.Errorf("%w: settlement_account_id and creditor_iban are required for PaymentSettled", ErrInvalidEvent)
		}
	}
	return p, nil
}

func validateCanonicalIBAN(raw string) error {
	if raw != iso20022.NormalizeIBAN(raw) {
		return errors.New("must be canonical uppercase without spaces")
	}
	return iso20022.ValidateIBAN(raw)
}

func validateCanonicalBIC(raw string) error {
	if raw != strings.ToUpper(strings.TrimSpace(raw)) {
		return errors.New("must be canonical uppercase without spaces")
	}
	return iso20022.ValidateBIC(raw)
}

// ToKafkaRecord converts a committed PostgreSQL outbox row into a Kafka/Redpanda
// record matching the Debezium Outbox Event Router wire layout (partitioned by
// aggregate_id with id, eventType, aggregateType, and traceparent headers).
func ToKafkaRecord(ev ledger.OutboxEvent) (*kgo.Record, error) {
	if ev.ID == uuid.Nil || strings.TrimSpace(ev.AggregateID) == "" || strings.TrimSpace(ev.AggregateType) == "" {
		return nil, fmt.Errorf("%w: outbox id, aggregate_type, and aggregate_id are required", ErrInvalidEvent)
	}
	if _, err := ParseAndValidate(ev.EventType, ev.Payload); err != nil {
		return nil, err
	}
	headers := []kgo.RecordHeader{
		{Key: HeaderEventID, Value: []byte(ev.ID.String())},
		{Key: HeaderEventType, Value: []byte(ev.EventType)},
		{Key: HeaderAggregateType, Value: []byte(ev.AggregateType)},
	}
	if tp := strings.TrimSpace(ev.TraceParent); tp != "" {
		headers = append(headers, kgo.RecordHeader{Key: HeaderTraceParent, Value: []byte(tp)})
	}
	return &kgo.Record{
		Topic:   TopicPaymentsEvents,
		Key:     []byte(ev.AggregateID),
		Value:   append([]byte(nil), ev.Payload...),
		Headers: headers,
	}, nil
}

// FromKafkaRecord parses and validates a payments.events.v1 Kafka/Redpanda record
// produced by either Debezium Outbox Event Router (schemaless JSON headers) or
// OutboxRelay (raw string headers).
func FromKafkaRecord(rec *kgo.Record) (PaymentEnvelope, error) {
	if rec == nil {
		return PaymentEnvelope{}, fmt.Errorf("%w: nil kafka record", ErrInvalidEvent)
	}
	hdrs := make(map[string]string, len(rec.Headers))
	for _, h := range rec.Headers {
		hdrs[h.Key] = decodeHeaderValue(h.Value)
	}
	evID, err := uuid.Parse(hdrs[HeaderEventID])
	if err != nil {
		return PaymentEnvelope{}, fmt.Errorf("%w: missing or invalid %q header: %w", ErrInvalidEvent, HeaderEventID, err)
	}
	evType := hdrs[HeaderEventType]
	payload, err := ParseAndValidate(evType, rec.Value)
	if err != nil {
		return PaymentEnvelope{}, err
	}
	aggID := decodeHeaderValue(rec.Key)
	if aggID == "" {
		aggID = payload.PaymentID.String()
	} else if aggID != payload.PaymentID.String() {
		return PaymentEnvelope{}, fmt.Errorf("%w: record key %q does not match payment_id %s", ErrInvalidEvent, aggID, payload.PaymentID)
	}
	aggType := hdrs[HeaderAggregateType]
	if aggType == "" {
		aggType = "payment"
	}
	return PaymentEnvelope{
		EventID:       evID,
		EventType:     evType,
		AggregateType: aggType,
		AggregateID:   aggID,
		TraceParent:   hdrs[HeaderTraceParent],
		Payload:       payload,
	}, nil
}

// decodeHeaderValue accepts both raw strings (OutboxRelay / SimpleStringConverter)
// and schemaless JSON string/null values emitted by Debezium's JsonConverter
// (`"<val>"` or `null`).
func decodeHeaderValue(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		var unquoted string
		if err := json.Unmarshal([]byte(s), &unquoted); err == nil {
			return strings.TrimSpace(unquoted)
		}
	}
	return s
}
