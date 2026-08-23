package automod

import (
	"context"
	"fmt"
	"hash/fnv"
	"strconv"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// windowScript increments a fixed-window counter and returns the new count,
// setting the key's TTL only on the first increment of a window.
//
// # Why this is not internal/ratelimit.Limiter
//
// The obvious move is to reuse the existing token bucket, and it does not fit
// for two reasons that are both structural rather than stylistic. First, the
// Limiter's thresholds live in a process-global map keyed by Category, whose
// SetLimit is documented as unsafe to call concurrently with request handling —
// automod's thresholds are per RULE, set by guild operators at runtime, so they
// cannot be entries in that table. Second, a token bucket answers a boolean
// ("may this proceed"), and automod needs the COUNT: the number that tripped a
// rule goes into the audit record and the review queue, and "it was over the
// limit" is not a reviewable fact.
//
// What is reused is the shape: one Lua script, one round trip, atomic
// read-modify-write, the same *cache.Cache the rest of the system holds.
//
// # Accepted imprecision
//
// This is a fixed window, not a sliding one. An author can send `threshold-1`
// messages at the end of one window and `threshold-1` at the start of the next
// without tripping — up to twice the configured rate across a window boundary.
// A sliding window costs a sorted set, a ZREMRANGEBYSCORE and unbounded member
// storage per author; for a spam heuristic whose thresholds are guesses anyway,
// paying that to close a 2x edge case is the wrong trade. The window floor of
// ten seconds in migration 040 exists so the edge cannot dominate the window.
var windowScript = redis.NewScript(`
local key = KEYS[1]
local ttl = tonumber(ARGV[1])
local count = redis.call("incr", key)
if count == 1 then
  redis.call("expire", key, ttl)
end
return count
`)

// windowCounter is the one operation spam detection and raid detection need: an
// atomic "increment this key and tell me the count, expiring the window".
//
// It is an interface so that tests can drive the two spam triggers and the join
// detector deterministically, without a Redis and without sleeping through real
// windows. Those behaviours are the ones most worth testing and the ones a real
// Redis makes hardest to test.
type windowCounter interface {
	count(ctx context.Context, key string, window time.Duration) (int64, error)
}

// counters is the Redis-backed windowCounter. A nil *cache.Cache is supported
// and makes every count fail, which the evaluator treats as "skip the spam
// rules" rather than as an error — see Service.evaluate.
type counters struct {
	cache *cache.Cache
}

// Compile-time proof that the Redis counter satisfies the interface the service
// holds.
var _ windowCounter = (*counters)(nil)

// count increments the window counter under key and returns the new value.
func (c *counters) count(ctx context.Context, key string, window time.Duration) (int64, error) {
	if c == nil || c.cache == nil {
		return 0, errNoCounter
	}
	secs := int(window / time.Second)
	if secs < 1 {
		secs = 1
	}
	n, err := windowScript.Run(ctx, c.cache.Client(), []string{key}, secs).Int64()
	if err != nil {
		return 0, err
	}
	return n, nil
}

// errNoCounter reports that no counter backend is configured. It is a sentinel
// rather than a formatted error so the evaluator can distinguish "Redis is not
// wired up in this deployment" (expected, silent) from "Redis returned an error"
// (worth logging).
var errNoCounter = fmt.Errorf("automod: no counter backend configured")

// rateKey is the per-author message counter for a TriggerSpamRate rule.
//
// The rule id is part of the key so two rate rules with different windows do not
// share a counter. The guild id is redundant given the rule id but is kept for
// the same reason every other key in this system carries it: an operator
// debugging with redis-cli can scope a scan to one guild.
func rateKey(guildID, ruleID, authorID uuid.UUID) string {
	return "automod:rate:" + guildID.String() + ":" + ruleID.String() + ":" + authorID.String()
}

// dupKey is the per-author, per-content counter for a TriggerSpamRepeat rule.
//
// Content is reduced to a 64-bit FNV-1a hash rather than stored: the key must not
// contain message text (Redis keys end up in slow logs, in `MONITOR` output and
// in operator terminals), and a collision costs at worst one spurious repeat
// count against an author who was already posting near the threshold.
func dupKey(guildID, ruleID, authorID uuid.UUID, content string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(normalizeForRepeat(content)))
	return "automod:dup:" + guildID.String() + ":" + ruleID.String() + ":" +
		authorID.String() + ":" + strconv.FormatUint(h.Sum64(), 36)
}

// auditDedupeKey guards against a spam flood turning into an audit-row flood.
// See Service.recordHit.
func auditDedupeKey(guildID, ruleID, authorID uuid.UUID) string {
	return "automod:audited:" + guildID.String() + ":" + ruleID.String() + ":" + authorID.String()
}

// joinKey counts joins for the anti-raid detector. There is one counter per
// guild, not per rule, because there is one raid configuration per guild.
func joinKey(guildID uuid.UUID) string {
	return "automod:joins:" + guildID.String()
}
