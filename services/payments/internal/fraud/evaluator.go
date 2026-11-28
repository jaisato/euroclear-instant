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

// slidingWindowScript atomically deduplicates event_id, evicts expired ZSET
// entries outside the sliding window, records the new payment, and computes
// both transaction count and cumulative amount in minor units in a single
// Redis server-side transaction.
//
// KEYS[1]: fraud:dedup:{<debtor_account_id>}:<event_id>
// KEYS[2]: fraud:win:{<debtor_account_id>}
// ARGV[1]: now_ms (integer)
// ARGV[2]: window_ms (integer)
// ARGV[3]: dedup_ttl_ms (integer)
// ARGV[4]: member ("<event_id>:<amount_minor>")
//
// Returns: {duplicate (0|1), window_count, window_sum_minor}
var slidingWindowScript = redis.NewScript(`
local dedup_key = KEYS[1]
local win_key   = KEYS[2]
local now_ms    = tonumber(ARGV[1])
local window_ms = tonumber(ARGV[2])
local dedup_ttl = tonumber(ARGV[3])
local member    = ARGV[4]

if not redis.call("SET", dedup_key, "1", "NX", "PX", dedup_ttl) then
	return {1, 0, 0}
end

local cutoff = now_ms - window_ms
redis.call("ZREMRANGEBYSCORE", win_key, "-inf", cutoff)
redis.call("ZADD", win_key, now_ms, member)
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

// Evaluate checks an incoming payments.events.v1 envelope against the sliding
// window and high-value rules. Only FundsReserved events mutate the velocity
// window so later settlement/reversion events for the same transfer do not
// double-count velocity.
func (e *Evaluator) Evaluate(ctx context.Context, env events.PaymentEnvelope) (Decision, error) {
	if e == nil || e.rdb == nil {
		return Decision{}, errors.New("fraud: redis client not configured")
	}
	if env.EventType != events.EventFundsReserved {
		return Decision{Skipped: true}, nil
	}

	now := e.now()
	acct := env.Payload.DebtorAccountID.String()
	dedupKey := fmt.Sprintf("fraud:dedup:{%s}:%s", acct, env.EventID.String())
	winKey := fmt.Sprintf("fraud:win:{%s}", acct)
	member := fmt.Sprintf("%s:%d", env.EventID.String(), env.Payload.AmountMinor)

	raw, err := slidingWindowScript.Run(ctx, e.rdb, []string{dedupKey, winKey},
		now.UnixMilli(),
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
			ID:              uuid.New(),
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
			CreatedAt:       now,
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
