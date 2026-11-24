// Package sanctions performs sub-millisecond O(1) lookups against the
// pre-screened EU Consolidated Financial Sanctions directory published to
// Redis by the Rust sanctions-screener batch job (Regulation (EU) 2024/886 Art. 5d).
package sanctions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
)

// KeyPrefix matches the Rust sanctions-screener Redis namespace (`sanc:{iban_hash}`).
const KeyPrefix = "sanc:"

// DefaultLookupTimeout caps any single Redis GET on the payment hot path.
const DefaultLookupTimeout = 50 * time.Millisecond

// ErrUnavailable indicates the sanctions directory could not be read or parsed
// when operating in fail-closed mode.
var ErrUnavailable = errors.New("sanctions: directory unavailable")

// Decision represents the compliance outcome stored for a pre-screened IBAN.
type Decision string

// Supported sanctions decisions.
const (
	DecisionClear   Decision = "CLEAR"
	DecisionReview  Decision = "REVIEW"
	DecisionBlocked Decision = "BLOCKED"
)

// Record matches the JSON payload written by sanctions-screener to Redis.
type Record struct {
	Decision       Decision `json:"decision"`
	RunID          string   `json:"run_id"`
	MatchedEntryID string   `json:"matched_entry_id,omitempty"`
	ScreenedAtUnix uint64   `json:"screened_at_unix"`
}

// Result is returned by Checker.CheckIBAN.
type Result struct {
	Decision       Decision
	RunID          string
	MatchedEntryID string
	Hit            bool
	LatencyUS      int64
}

// Checker abstracts payment-path sanctions directory lookups.
type Checker interface {
	CheckIBAN(ctx context.Context, iban string) (Result, error)
}

// Directory queries a Redis-backed pre-screened sanctions directory.
type Directory struct {
	client          *redis.Client
	lookupTimeout   time.Duration
	failOpenOnError bool
}

// Options configures Directory behaviour.
type Options struct {
	LookupTimeout   time.Duration
	FailOpenOnError bool
}

// NewDirectory wraps an existing go-redis client.
func NewDirectory(client *redis.Client, opts Options) *Directory {
	timeout := opts.LookupTimeout
	if timeout <= 0 {
		timeout = DefaultLookupTimeout
	}
	return &Directory{
		client:          client,
		lookupTimeout:   timeout,
		failOpenOnError: opts.FailOpenOnError,
	}
}

// NewDirectoryFromURL parses a redis:// or rediss:// URL and returns a
// connected Directory (caller must call Close on shutdown).
func NewDirectoryFromURL(redisURL string, opts Options) (*Directory, error) {
	parsed, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("sanctions: parse redis url: %w", err)
	}
	if opts.LookupTimeout > 0 {
		parsed.ReadTimeout = opts.LookupTimeout
		parsed.WriteTimeout = opts.LookupTimeout
	} else {
		parsed.ReadTimeout = DefaultLookupTimeout
		parsed.WriteTimeout = DefaultLookupTimeout
	}
	return NewDirectory(redis.NewClient(parsed), opts), nil
}

// Close closes the underlying Redis client.
func (d *Directory) Close() error {
	return d.client.Close()
}

// Ping verifies Redis connectivity (suitable for /readyz).
func (d *Directory) Ping(ctx context.Context) error {
	return d.client.Ping(ctx).Err()
}

// HashIBAN canonicalises raw (strip whitespace, uppercase) and returns its
// lowercase 64-character hex SHA-256 digest — bit-for-bit identical to Rust
// sanctions_screener::engine::hash_iban.
func HashIBAN(raw string) string {
	canonical := iso20022.NormalizeIBAN(raw)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// Key returns the Redis key (`sanc:{sha256(canonical_iban)}`) for raw.
func Key(raw string) string {
	return KeyPrefix + HashIBAN(raw)
}

// CheckIBAN performs a single O(1) Redis GET for the canonical hashed IBAN.
//
//   - Cache hit (`CLEAR`, `REVIEW`, `BLOCKED`): returns the stored decision.
//   - Cache miss (`redis.Nil`, e.g. unscreened external creditor IBAN): returns
//     DecisionClear with Hit=false.
//   - Redis/corrupt-payload error: returns ErrUnavailable by default (fail-closed)
//     unless FailOpenOnError is enabled.
func (d *Directory) CheckIBAN(ctx context.Context, iban string) (Result, error) {
	started := time.Now()
	lookupCtx, cancel := context.WithTimeout(ctx, d.lookupTimeout)
	defer cancel()

	raw, err := d.client.Get(lookupCtx, Key(iban)).Bytes()
	elapsedUS := time.Since(started).Microseconds()

	if errors.Is(err, redis.Nil) {
		return Result{
			Decision:  DecisionClear,
			Hit:       false,
			LatencyUS: elapsedUS,
		}, nil
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return Result{}, ctx.Err()
		}
		if d.failOpenOnError {
			return Result{Decision: DecisionClear, Hit: false, LatencyUS: elapsedUS}, nil
		}
		return Result{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil || !isValidDecision(rec.Decision) {
		if d.failOpenOnError {
			return Result{Decision: DecisionClear, Hit: false, LatencyUS: elapsedUS}, nil
		}
		return Result{}, fmt.Errorf("%w: invalid sanctions record payload", ErrUnavailable)
	}

	return Result{
		Decision:       rec.Decision,
		RunID:          rec.RunID,
		MatchedEntryID: rec.MatchedEntryID,
		Hit:            true,
		LatencyUS:      elapsedUS,
	}, nil
}

func isValidDecision(d Decision) bool {
	switch d {
	case DecisionClear, DecisionReview, DecisionBlocked:
		return true
	default:
		return false
	}
}
