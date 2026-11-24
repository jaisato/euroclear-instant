// Package vopclient calls the Rust vop-service (EPC Verification of Payee)
// with a bounded per-request timeout and graceful NOAP degradation when the
// VoP service is unreachable or overloaded (ADR-0004).
package vopclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// DefaultTimeout bounds calls to vop-service so VoP never threatens the 10 s
// SEPA Instant execution budget while remaining slightly above vop-service's
// internal 500 ms per-PSP lookup timeout.
const DefaultTimeout = 800 * time.Millisecond

const maxResponseBytes = 32 << 10 // 32 KiB

// ErrValidation indicates the VoP service rejected the request as malformed
// (HTTP 400 or 422); callers should surface this rather than degrading to NOAP.
var ErrValidation = errors.New("vopclient: validation error")

// PartyType distinguishes individuals from legal entities.
type PartyType string

// Supported EPC VoP party types.
const (
	PartyNaturalPerson PartyType = "natural_person"
	PartyLegalEntity   PartyType = "legal_entity"
)

// Outcome represents the EPC VoP four-letter verification result code.
type Outcome string

// EPC VoP outcome codes.
const (
	OutcomeMatch       Outcome = "MTCH"
	OutcomeCloseMatch  Outcome = "CMTC"
	OutcomeNoMatch     Outcome = "NMTC"
	OutcomeNotPossible Outcome = "NOAP"
)

// VerifyRequest is the JSON body sent to POST /v1/vop/verify.
type VerifyRequest struct {
	IBAN      string    `json:"iban"`
	PartyName string    `json:"party_name"`
	PartyType PartyType `json:"party_type,omitempty"`
	BIC       string    `json:"bic,omitempty"`
}

// VerifyResponse is the EPC VoP verification response returned by vop-service.
type VerifyResponse struct {
	Outcome                 Outcome  `json:"outcome"`
	SuggestedName           string   `json:"suggested_name,omitempty"`
	ReasonCode              string   `json:"reason_code"`
	RequiresAcknowledgement bool     `json:"requires_acknowledgement"`
	Degraded                bool     `json:"degraded"`
	CircuitState            string   `json:"circuit_state,omitempty"`
	Score                   *float64 `json:"score,omitempty"`
	LatencyUS               uint64   `json:"latency_us"`
	RulesVersion            string   `json:"rules_version,omitempty"`
}

// Verifier abstracts Verification of Payee calls for HTTP handlers and tests.
type Verifier interface {
	Verify(ctx context.Context, req VerifyRequest) (VerifyResponse, error)
}

// Client is an HTTP client for vop-service.
type Client struct {
	baseURL string
	http    *http.Client
}

// New constructs a VoP HTTP client targeting baseURL with the given timeout.
// If timeout <= 0, DefaultTimeout is used.
func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:    &http.Client{Timeout: timeout},
	}
}

// Verify calls POST /v1/vop/verify on vop-service.
//
// In accordance with ADR-0004 (degraded VoP mode), transport failures,
// timeouts, 5xx responses and malformed upstream replies degrade cleanly to
// OutcomeNotPossible ("NOAP") with Degraded=true and RequiresAcknowledgement=true,
// preserving the payer warning without breaking payment availability.
// Explicit 4xx validation rejections and caller context cancellation return an
// error instead of degrading.
func (c *Client) Verify(ctx context.Context, req VerifyRequest) (VerifyResponse, error) {
	started := time.Now()
	if req.PartyType == "" {
		req.PartyType = PartyNaturalPerson
	}

	payload, err := json.Marshal(req)
	if err != nil {
		return VerifyResponse{}, fmt.Errorf("vopclient: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/vop/verify", bytes.NewReader(payload))
	if err != nil {
		return VerifyResponse{}, fmt.Errorf("vopclient: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		// Propagate explicit caller cancellation; degrade on timeouts and transport errors.
		if errors.Is(ctx.Err(), context.Canceled) {
			return VerifyResponse{}, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || isTimeout(err) {
			return degradedNOAP("VOP_SERVICE_TIMEOUT", started), nil
		}
		return degradedNOAP("VOP_SERVICE_UNAVAILABLE", started), nil
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return degradedNOAP("VOP_SERVICE_UNAVAILABLE", started), nil
	}

	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnprocessableEntity {
		return VerifyResponse{}, fmt.Errorf("%w: %s", ErrValidation, extractProblemDetail(body, resp.StatusCode))
	}
	if resp.StatusCode != http.StatusOK {
		return degradedNOAP("VOP_SERVICE_UNAVAILABLE", started), nil
	}

	var out VerifyResponse
	if err := json.Unmarshal(body, &out); err != nil || !isKnownOutcome(out.Outcome) {
		return degradedNOAP("VOP_SERVICE_INVALID_RESPONSE", started), nil
	}
	return out, nil
}

func degradedNOAP(reason string, started time.Time) VerifyResponse {
	us := time.Since(started).Microseconds()
	if us < 0 {
		us = 0
	}
	return VerifyResponse{
		Outcome:                 OutcomeNotPossible,
		ReasonCode:              reason,
		RequiresAcknowledgement: true,
		Degraded:                true,
		LatencyUS:               uint64(us),
	}
}

func isTimeout(err error) bool {
	var netErr interface{ Timeout() bool }
	return errors.As(err, &netErr) && netErr.Timeout()
}

func isKnownOutcome(o Outcome) bool {
	switch o {
	case OutcomeMatch, OutcomeCloseMatch, OutcomeNoMatch, OutcomeNotPossible:
		return true
	default:
		return false
	}
}

func extractProblemDetail(body []byte, status int) string {
	var prob struct {
		Detail string `json:"detail"`
	}
	if err := json.Unmarshal(body, &prob); err == nil && strings.TrimSpace(prob.Detail) != "" {
		return prob.Detail
	}
	return fmt.Sprintf("HTTP %d", status)
}
