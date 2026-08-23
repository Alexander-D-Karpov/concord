package push

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// localBucketTTL is how long an idle key's bucket is kept before the next sweep
// reclaims it. It is generous relative to the per-minute rate so a member who
// pings once a minute keeps their bucket, but bounded so the map cannot grow
// with every (channel, user) pair the server has ever seen.
const localBucketTTL = 15 * time.Minute

// localBucket is one key's token bucket plus the last time it was consulted.
type localBucket struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// localEveryoneLimiter is an in-process token bucket per key.
//
// It is the default EveryoneLimiter so the broad-mention guard is always on. Its
// limitation is real and worth stating: with N API nodes the effective ceiling
// is N times the configured rate, because each node keeps its own buckets. That
// is still a bound, and it is a much better failure mode than an unconfigured
// nil limiter that permits everything. Swap in a Redis-backed implementation via
// Notifier.SetEveryoneLimiter for a cluster-wide limit.
type localEveryoneLimiter struct {
	mu        sync.Mutex
	perMinute int
	buckets   map[string]*localBucket
	lastSweep time.Time
}

// NewLocalEveryoneLimiter builds an in-process limiter allowing perMinute broad
// mentions per key, with a burst of one so a burst cannot deliver several
// guild-wide pings back to back.
func NewLocalEveryoneLimiter(perMinute int) EveryoneLimiter {
	if perMinute <= 0 {
		perMinute = defaultEveryonePerMinute
	}
	return &localEveryoneLimiter{
		perMinute: perMinute,
		buckets:   make(map[string]*localBucket),
		lastSweep: time.Now(),
	}
}

// Allow consumes one token for key, reporting whether one was available. The
// error is always nil; the signature matches EveryoneLimiter so a networked
// implementation can report transport failures.
func (l *localEveryoneLimiter) Allow(_ context.Context, key string) (bool, error) {
	now := time.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	l.sweepLocked(now)

	b, ok := l.buckets[key]
	if !ok {
		b = &localBucket{limiter: rate.NewLimiter(rate.Limit(float64(l.perMinute)/60.0), 1)}
		l.buckets[key] = b
	}
	b.lastSeen = now
	return b.limiter.Allow(), nil
}

// sweepLocked drops idle buckets, at most once per TTL. Sweeping inline rather
// than from a goroutine keeps the limiter free of a Close/lifecycle contract:
// nothing has to remember to stop it.
func (l *localEveryoneLimiter) sweepLocked(now time.Time) {
	if now.Sub(l.lastSweep) < localBucketTTL {
		return
	}
	l.lastSweep = now
	for k, b := range l.buckets {
		if now.Sub(b.lastSeen) > localBucketTTL {
			delete(l.buckets, k)
		}
	}
}
