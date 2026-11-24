// Package idempotency implements PostgreSQL-backed idempotency key tracking
// scoped by (scope, key) and (scope, end_to_end_id) so retries replay the
// original response while conflicting payloads or duplicate EndToEndIds fail.
package idempotency

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DefaultTTL is how long completed idempotency records are retained.
	DefaultTTL = 24 * time.Hour
	// DefaultStaleAfter is when an incomplete claim (status_code IS NULL) is
	// considered abandoned after a process crash and may be reclaimed.
	DefaultStaleAfter = 2 * time.Minute

	maxClaimAttempts       = 3
	pgErrUniqueViolation   = "23505"
	constraintScopeKey     = "idempotency_keys_pkey"
	constraintScopeEnd2End = "idempotency_keys_scope_end_to_end_id_key"
)

// Sentinel errors returned by Store.
var (
	ErrInvalidInput        = errors.New("idempotency: invalid input")
	ErrKeyConflict         = errors.New("idempotency: key reused with different request payload")
	ErrInProgress          = errors.New("idempotency: request with this key is still in progress")
	ErrDuplicateEndToEndID = errors.New("idempotency: end_to_end_id already used with a different key")
)

// ClaimParams describes an incoming idempotent operation.
type ClaimParams struct {
	Scope       string
	Key         string
	EndToEndID  string
	RequestHash string
	TTL         time.Duration
	StaleAfter  time.Duration
}

// ClaimResult reports whether the caller acquired a new claim or should replay
// an already-completed response.
type ClaimResult struct {
	Replay       bool
	StatusCode   int
	ResponseBody json.RawMessage
	PaymentID    *uuid.UUID
}

// Store persists idempotency keys in PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a Store backed by pool.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// HashRequest returns the hex-encoded SHA-256 hash of a canonical JSON payload.
func HashRequest(canonical []byte) string {
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

// Claim atomically reserves (scope, key, end_to_end_id).
//   - Expired entries and stale incomplete claims are reclaimed automatically.
//   - Fresh key: returns Replay=false; caller must CompleteTx or Abort.
//   - Existing key, same hash, completed: returns Replay=true with stored response.
//   - Existing key, same hash, incomplete: returns ErrInProgress.
//   - Existing key, different hash: returns ErrKeyConflict (HTTP 422).
//   - Different key, same (scope, end_to_end_id): returns ErrDuplicateEndToEndID (HTTP 409).
func (s *Store) Claim(ctx context.Context, p ClaimParams) (ClaimResult, error) {
	scope := strings.TrimSpace(p.Scope)
	key := strings.TrimSpace(p.Key)
	if scope == "" || key == "" || len(key) > 128 || strings.TrimSpace(p.RequestHash) == "" {
		return ClaimResult{}, fmt.Errorf("%w: scope, key (1..128) and request_hash are required", ErrInvalidInput)
	}
	ttl := p.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	staleAfter := p.StaleAfter
	if staleAfter <= 0 {
		staleAfter = DefaultStaleAfter
	}
	var e2e *string
	if trimmed := strings.TrimSpace(p.EndToEndID); trimmed != "" {
		e2e = &trimmed
	}

	for range maxClaimAttempts {
		// Reclaim expired entries or stale incomplete claims for this key/E2EId.
		if _, err := s.pool.Exec(ctx, `
			DELETE FROM idempotency_keys
			 WHERE scope = $1
			   AND (key = $2 OR ($3::text IS NOT NULL AND end_to_end_id = $3))
			   AND (expires_at <= now() OR (status_code IS NULL AND created_at <= now() - make_interval(secs => $4)))
		`, scope, key, e2e, staleAfter.Seconds()); err != nil {
			return ClaimResult{}, fmt.Errorf("idempotency: reclaim stale: %w", err)
		}

		_, err := s.pool.Exec(ctx, `
			INSERT INTO idempotency_keys (scope, key, end_to_end_id, request_hash, expires_at)
			VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))
		`, scope, key, e2e, p.RequestHash, ttl.Seconds())
		if err == nil {
			return ClaimResult{Replay: false}, nil
		}

		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != pgErrUniqueViolation {
			return ClaimResult{}, fmt.Errorf("idempotency: claim: %w", err)
		}
		if pgErr.ConstraintName == constraintScopeEnd2End {
			return ClaimResult{}, fmt.Errorf("%w: %s", ErrDuplicateEndToEndID, p.EndToEndID)
		}
		if pgErr.ConstraintName != constraintScopeKey {
			return ClaimResult{}, fmt.Errorf("idempotency: claim conflict: %w", err)
		}

		var storedHash string
		var statusCode *int
		var respBody json.RawMessage
		var paymentID *uuid.UUID
		err = s.pool.QueryRow(ctx, `
			SELECT request_hash, status_code, response_body, payment_id
			  FROM idempotency_keys
			 WHERE scope = $1 AND key = $2
		`, scope, key).Scan(&storedHash, &statusCode, &respBody, &paymentID)
		if errors.Is(err, pgx.ErrNoRows) {
			// Concurrent Abort deleted the row between our conflict and SELECT; retry.
			continue
		}
		if err != nil {
			return ClaimResult{}, fmt.Errorf("idempotency: load existing key: %w", err)
		}
		if storedHash != p.RequestHash {
			return ClaimResult{}, fmt.Errorf("%w: key=%s", ErrKeyConflict, key)
		}
		if statusCode == nil {
			return ClaimResult{}, fmt.Errorf("%w: key=%s", ErrInProgress, key)
		}
		return ClaimResult{
			Replay:       true,
			StatusCode:   *statusCode,
			ResponseBody: respBody,
			PaymentID:    paymentID,
		}, nil
	}
	return ClaimResult{}, fmt.Errorf("%w: key=%s", ErrInProgress, key)
}

// CompleteTx records the final HTTP response for an active claim inside tx so
// it commits atomically with the ledger postings and payment row.
func CompleteTx(ctx context.Context, tx pgx.Tx, scope, key string, statusCode int, body json.RawMessage, paymentID *uuid.UUID) error {
	tag, err := tx.Exec(ctx, `
		UPDATE idempotency_keys
		   SET status_code = $3, response_body = $4, payment_id = $5
		 WHERE scope = $1 AND key = $2 AND status_code IS NULL
	`, scope, key, statusCode, body, paymentID)
	if err != nil {
		return fmt.Errorf("idempotency: complete: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("idempotency: claim not found or already completed for key=%s", key)
	}
	return nil
}

// Abort removes an unfinished claim (status_code IS NULL) after a rolled-back
// attempt so the caller can fix the issue (e.g. fund the account) and retry.
func (s *Store) Abort(ctx context.Context, scope, key string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM idempotency_keys
		 WHERE scope = $1 AND key = $2 AND status_code IS NULL
	`, scope, key)
	if err != nil {
		return fmt.Errorf("idempotency: abort: %w", err)
	}
	return nil
}
