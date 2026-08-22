// Package perms resolves a user's effective permissions against the database and
// enforces them.
//
// It is the stateful half of the permission system. The pure half lives in
// internal/permissions, which owns the bit allocations and the resolution
// algebra (Base, InChannel, Missing) and has no I/O. This package loads a
// permissions.Snapshot out of Postgres, hands it to that algebra, caches the
// answer, and turns "not allowed" into a typed gRPC error.
//
// # Layout
//
//   - Repository (repository.go) — CRUD over guild_roles, role_members and
//     channel_overwrites. Used by the roles service to administer the tables.
//   - Service (service.go) — implements Checker: snapshot loading, caching and
//     the Require* enforcement helpers.
//
// # Cache design
//
// Every authorization decision is a read against three tables, so it has to be
// cached, and a permission cache that can serve a stale ALLOW is a security bug
// rather than a performance regression. The scheme below is built around that
// asymmetry.
//
// Keys are epoch-stamped:
//
//	permepoch:<guild_id>                       monotonic counter, no TTL
//	perm:<epoch>:g:<guild_id>:<user_id>        guild-level bits,   TTL 30s
//	perm:<epoch>:c:<channel_id>:<user_id>      channel-level bits, TTL 30s
//
// Invalidating a whole guild is therefore a single atomic INCR of the epoch: the
// old value keys become unreachable because no reader will ever construct their
// names again, and Redis reclaims them when their TTL lapses. No key has to be
// found, enumerated or deleted.
//
// The cost is that a cache read is TWO sequential round trips, not one: the
// value key embeds the epoch, so the epoch GET must return before the value key
// can even be spelled. That is deliberate and must stay that way. Caching the
// epoch in a process-local variable would collapse the read to one round trip
// and reintroduce exactly the bug this design exists to prevent — a replica
// holding a stale epoch keeps serving pre-revocation ALLOWs, and unlike a stale
// value key there is no TTL bounding how long it does so.
//
// A missing epoch key is seeded with SetNX to 1 and the read proceeds at epoch
// 1. Note that Cache.SetNX JSON-encodes its argument and Cache.Get JSON-decodes,
// so seeding the integer 1 writes the bytes "1" — which INCR happily parses and
// rewrites as "2", still valid JSON on the way back out. Seeding it as a Go
// string would write the bytes "\"1\"" and INCR would fail forever.
//
// Cached values hold the bitfield as a DECIMAL STRING, not as a JSON number.
// The field is 63 bits wide; a JSON number decoded through interface{} becomes a
// float64 and silently loses precision above 2^53. In an authorization path a
// silently-wrong number is far worse than a loud failure, so the value never
// exists as a float at any point.
//
// # Why not cache.AsidePattern
//
// AsidePattern is the house cache-aside helper, and it is the wrong tool here on
// three counts. It decodes into interface{}, which is the float64 lossiness
// above. It does not dedupe concurrent loads, so a hot key expiring under load
// stampedes the database with identical permission queries. And it exposes
// neither Incr nor SetNX, which this scheme is built on. This package therefore
// uses *cache.Cache directly.
//
// # Rejected alternatives
//
// DeletePattern("perm:*:g:<guild>:*"). Rejected: it is a non-atomic SCAN
// followed by a pipelined DEL. A partial failure — a dropped connection
// mid-scan, a cursor that misses a rehashed key — leaves some value keys alive.
// Those surviving keys are the pre-revocation ALLOW, which is precisely the
// outcome that must not be reachable. An INCR either happens or does not.
//
// A per-user epoch (permepoch:<guild>:<user>). Rejected: it would halve the
// blast radius of a role edit, but it doubles the round trips on the read path
// (guild epoch AND user epoch) and creates a two-epoch consistency matrix in
// which a guild-wide change and a user-specific change can interleave. Guilds
// change roles rarely; the extra invalidation is cheap and the reasoning is
// simple.
//
// # Accepted staleness window
//
// BumpEpoch runs AFTER the Postgres transaction commits, so a reader can never
// observe a bumped epoch while the old rows are still visible. If the INCR
// itself fails, BumpEpoch deletes the epoch key so the next reader misses and
// re-seeds; every key stamped with an epoch above the reseed value is thereby
// orphaned. Note that reseeding restarts at 1, so value keys written under epoch
// 1 can still be read for the remainder of their TTL. If BOTH the INCR and the
// DEL fail — Redis is down or partitioned — nothing invalidates anything.
//
// In every one of those degraded cases the 30-second TTL on the value keys is
// the correctness backstop, and 30 seconds is the single accepted window during
// which a revoked permission may still be honored. Nothing else in this package
// may widen it.
//
// # Degraded mode
//
// A nil *cache.Cache is fully supported: every call resolves from Postgres.
// Redis is optional in this deployment, and permissions must not become a
// availability dependency on it.
package perms
