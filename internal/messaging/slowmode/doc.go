// Package slowmode enforces per-channel slow mode by storing the interval and
// rate-limiting senders.
//
// CheckAndStamp both checks the cooldown and records the send timestamp, so
// calling it twice for one message double-stamps; it returns the remaining seconds
// when a send is blocked. A caller holding permissions.BypassSlowMode is exempt —
// the exemption is a permission bit resolved by internal/perms, so slow mode has
// no authorization vocabulary of its own to keep in step with the rest of the
// system. The interval is cached via the cache-aside pattern and invalidated on
// Set.
//
// Enforcement needs the cache: the per-user last-sent timestamps live nowhere
// else, so a Service built with a nil cache-aside lets every send through. That is
// a deliberate degraded mode (Redis is optional in this deployment), not a
// fallback to some database path — there is none.
package slowmode
