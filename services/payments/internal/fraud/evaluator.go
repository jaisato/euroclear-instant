package fraud

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/jaisato/euroclear-instant/services/payments/internal/events"
)

// maxSafeLuaInt is the largest exact integer in Redis Lua 5.1 IEEE-754 numbers (2^53 - 1).
const maxSafeLuaInt int64 = (1 << 53) - 1

// alertIDNamespace derives deterministic alert UUIDs from (event_id, rule_code)
// so retries after partial Postgres/Kafka failures emit identical alert IDs.
var alertIDNamespace = uuid.MustParse("9f3b8c2a-6d41-4a7e-9c12-3b8f4e21a501")

// slidingWindowScript implements a 2-state idempotent sliding-window evaluator:
//   - If dedup_key == "done": event was fully persisted and published -> return {1, 0, 0}.
//   - If dedup_key == "pending:<count>:<sum>": event already mutated win_key during an
//     earlier attempt that failed before MarkCompleted -> return {0, count, sum} WITHOUT
//     mutating win_key again so retries re-emit identical alerts without double-counting.
//   - Otherwise: evict expired ZSET entries, ZADD NX, PEXPIRE, compute count & sum,
//     record "pending:<count>:<sum>" with PX dedup_ttl, and return {0, count, total}.
//
// KEYS[1]: fraud:dedup:{<debtor_account_id>}:<event_id>
// KEYS[2]: fraud:win:{<debtor_account_id>}
// ARGV[1]: event_ms (integer)
// ARGV[2]: window_ms (integer)
// ARGV[3]: dedup_ttl_ms (integer)
// ARGV[4]: member ("<event_id>:<amount_minor>")
var slidingWindowScript = redis.NewScript(`
local dedup_key = KEYS[1]
local win_key   = KEYS[2]
local event_ms  = tonumber(ARGV[1])
local window_ms = tonumber(ARGV[2])
local dedup_ttl = tonumber(ARGV[3])
local member    = ARGV[4]

local state = redis.call("GET", dedup_key)
if state == "done" then
	return {1, 0, 0}
end
if state and string.sub(state, 1, 8) == "pending:" then
	local rest = string.sub(state, 9)
	local sep = string.find(rest, ":", 1, true)
	if sep then
		local prev_count = tonumber(string.sub(rest, 1, sep - 1)) or 0
		local prev_sum   = tonumber(string.sub(rest, sep + 1)) or 0
		return {0, prev_count, prev_sum}
	end
end

local cutoff = event_ms - window_ms
redis.call("ZREMRANGEBYSCORE", win_key, "-inf", cutoff)
redis.call("ZADD", win_key, "NX", event_ms, member)
redis.call("PEXPIRE", win_key, window_ms + 60000)

local members = redis.call("ZRANGE", win_key, 0, -1)
local count = #members
local total = 0
for _, entry in ipairs(members) do
	local sep = string.find(entry, ":", 1, true)
	if sep then
		local amt = tonumber(string.sub(entry, sep + 1))
		if amt then
			total = total + amt
		end
	end
end

redis.call("SET", dedup_key, "pending:" .. tostring(count) .. ":" .. tostring(total), "PX", dedup_ttl)
return {0, count, total}
`)

// Evaluator runs atomic Redis Lua sliding-window fraud checks on payment events.
type Evaluator struct {
	rdb   redis.UniversalClient
	rules Rules
	now   func() time.Time
}

// NewEvaluator creates a Redis-backed fraud Evaluator.
func NewEvaluator(rdb redis.UniversalClient, rules Rules) *Evaluator {
	return &Evaluator{
		rdb:   rdb,
		rules: rules.withDefaults(),
		now:   func() time.Time { return time.Now().UTC() },
	}
}

// WithClock overrides the evaluator clock for deterministic window expiry tests.
func (e *Evaluator) WithClock(fn func() time.Time) *Evaluator {
	if fn != nil {
		e.now = fn
	}
	return e
}

// Evaluate checks env using the evaluator clock.
func (e *Evaluator) Evaluate(ctx context.Context, env events.PaymentEnvelope) (Decision, error) {
	return e.EvaluateAt(ctx, env, time.Time{})
}

// EvaluateAt checks an incoming payments.events.v1 envelope using eventTime
// (falling back to e.now() when zero) so consumer backlog replays do not
// compress historical traffic into a false-positive velocity storm.
func (e *Evaluator) EvaluateAt(ctx context.Context, env events.PaymentEnvelope, eventTime time.Time) (Decision, error) {
	if e == nil || e.rdb == nil {
		return Decision{}, errors.New("fraud: redis client not configured")
	}
	if env.EventType != events.EventFundsReserved {
		return Decision{Skipped: true}, nil
	}
	if env.EventID == uuid.Nil || env.Payload.DebtorAccountID == uuid.Nil {
		return Decision{}, errors.New("fraud: event_id and debtor_account_id are required")
	}
	if env.Payload.AmountMinor <= 0 || env.Payload.AmountMinor > maxSafeLuaInt {
		return Decision{}, fmt.Errorf("fraud: amount_minor %d out of safe range", env.Payload.AmountMinor)
	}

	ts := eventTime.UTC()
	if ts.IsZero() {
		ts = e.now()
	}
	acct := env.Payload.DebtorAccountID.String()
	dedupKey := dedupKeyFor(acct, env.EventID)
	winKey := fmt.Sprintf("fraud:win:{%s}", acct)
	member := fmt.Sprintf("%s:%d", env.EventID.String(), env.Payload.AmountMinor)

	raw, err := slidingWindowScript.Run(ctx, e.rdb, []string{dedupKey, winKey},
		ts.UnixMilli(),
		e.rules.WindowDuration.Milliseconds(),
		e.rules.DedupTTL.Milliseconds(),
		member,
	).Int64Slice()
	if err != nil {
		return Decision{}, fmt.Errorf("fraud: run sliding window lua: %w", err)
	}
	if len(raw) != 3 {
		return Decision{}, fmt.Errorf("fraud: unexpected lua result length %d", len(raw))
	}
	if raw[0] == 1 {
		return Decision{Duplicate: true}, nil
	}

	count := raw[1]
	sumMinor := raw[2]
	dec := Decision{
		WindowCount:    count,
		WindowSumMinor: sumMinor,
	}

	newAlert := func(code, severity string, details map[string]any) Alert {
		return Alert{
			ID:              uuid.NewSHA1(alertIDNamespace, []byte(env.EventID.String()+":"+code)),
			EventID:         env.EventID,
			PaymentID:       env.Payload.PaymentID,
			DebtorAccountID: env.Payload.DebtorAccountID,
			CreditorIBAN:    env.Payload.CreditorIBAN,
			RuleCode:        code,
			Severity:        severity,
			AmountMinor:     env.Payload.AmountMinor,
			WindowCount:     count,
			WindowSumMinor:  sumMinor,
			TraceParent:     env.TraceParent,
			Details:         details,
			CreatedAt:       ts,
		}
	}

	if count > e.rules.MaxTxPerWindow {
		dec.Alerts = append(dec.Alerts, newAlert(RuleVelocityCount, SeverityHigh, map[string]any{
			"threshold_count": e.rules.MaxTxPerWindow,
			"window_seconds":  int64(e.rules.WindowDuration.Seconds()),
		}))
	}
	if sumMinor > e.rules.MaxAmountPerWindowMinor {
		dec.Alerts = append(dec.Alerts, newAlert(RuleVelocityAmount, SeverityCritical, map[string]any{
			"threshold_minor": e.rules.MaxAmountPerWindowMinor,
			"window_seconds":  int64(e.rules.WindowDuration.Seconds()),
		}))
	}
	if env.Payload.AmountMinor >= e.rules.HighValueThresholdMinor {
		dec.Alerts = append(dec.Alerts, newAlert(RuleHighValueTransfer, SeverityMedium, map[string]any{
			"threshold_minor": e.rules.HighValueThresholdMinor,
		}))
	}

	return dec, nil
}

// MarkCompleted transitions env's dedup state from "pending:..." to "done"
// once downstream Postgres persistence and Kafka publishing have succeeded.
func (e *Evaluator) MarkCompleted(ctx context.Context, env events.PaymentEnvelope) error {
	if e == nil || e.rdb == nil {
		return errors.New("fraud: redis client not configured")
	}
	dedupKey := dedupKeyFor(env.Payload.DebtorAccountID.String(), env.EventID)
	if err := e.rdb.Set(ctx, dedupKey, "done", e.rules.DedupTTL).Err(); err != nil {
		return fmt.Errorf("fraud: mark completed: %w", err)
	}
	return nil
}

func dedupKeyFor(debtorAccountID string, eventID uuid.UUID) string {
	return fmt.Sprintf("fraud:dedup:{%s}:%s", debtorAccountID, eventID.String())
}
