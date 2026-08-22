package push

import (
	"context"
	"math/rand"
	"strconv"
	"time"
)

// backoffDelay returns the wait before the next retry attempt. A provider-supplied
// Retry-After wins outright; otherwise it is exponential with jitter, so a fleet of
// devices failing at once does not retry in lockstep.
func backoffDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return retryAfter
	}
	base := time.Duration(1<<uint(attempt-1)) * 250 * time.Millisecond
	if base > 5*time.Second {
		base = 5 * time.Second
	}
	// #nosec G404 -- jitter only needs to decorrelate retries, not be unpredictable.
	return base + time.Duration(rand.Int63n(int64(base/2+1)))
}

// sleepFor waits for d, reporting false if ctx was cancelled first.
func sleepFor(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// parseRetryAfter reads a Retry-After header in delta-seconds form. HTTP-date form
// is not handled: both FCM and APNs send seconds, and guessing wrong is worse than
// falling back to our own backoff.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	secs, err := strconv.Atoi(v)
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// truncate renders a provider response for logging without dumping an unbounded body.
func truncate(b []byte) string {
	const max = 512
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}
