// Package roles administers a guild's role hierarchy and its per-channel
// permission overwrites. It is the only write path into guild_roles,
// role_members and channel_overwrites; internal/perms owns the storage and the
// read path, and internal/permissions owns the bit algebra.
//
// # The hierarchy is the security core
//
// A member's rank is the highest position among the roles they hold, 0 for a
// member with no roles (@everyone is pinned to position 0), and math.MaxInt32
// for the guild owner. perms.Checker.TopRolePosition computes it.
//
//	Create role        ManageRoles, position < rank, newPerms &^ actorPerms == 0
//	Edit role R        ManageRoles, R.position < rank,
//	                   (newPerms ^ R.permissions) &^ actorPerms == 0, !R.managed
//	Delete role R      ManageRoles, R.position < rank, !R.is_default
//	(Un)assign R to M  ManageRoles, R.position < rank   (M's rank is irrelevant)
//	Overwrite for R    ManageRoles, R.position < rank, changed bits held IN THE CHANNEL
//	Overwrite for M    ManageRoles, rank > M.rank,      changed bits held IN THE CHANNEL
//
// Two properties of that table are load-bearing and easy to get wrong:
//
// Comparisons are STRICT. A member whose top role sits at position 5 may act on
// positions 0..4 only, never on 5 — so nobody can edit, delete, reorder or hand
// out their own top role, and two peers at the same rank cannot dismantle each
// other. The owner is the sole exception, and only because MaxInt32 is above
// every legal position.
//
// Administrator does NOT bypass the hierarchy. Resolution expands it to every
// bit (see permissions.guildBase), so an administrator passes every permission
// test — but their rank is still the position of their highest role. Letting
// Administrator skip the rank check would let any administrator delete every
// other administrator's roles, including ones positioned above them.
//
// # "Cannot grant what you lack"
//
// Every permission-changing operation is filtered through the actor's own
// permissions, which is what stops privilege escalation: a moderator with
// ManageRoles but not BanMembers cannot mint a role with BanMembers, cannot add
// BanMembers to an existing role, and cannot allow it in a channel overwrite.
//
// The edit rule compares only the bits that CHANGED — (new ^ old) &^ actorPerms
// — not the whole new value. That distinction is deliberate: a role may legally
// hold permissions the actor lacks (it was created by someone stronger), and the
// actor must still be able to rename it or recolor it. Testing newPerms &^
// actorPerms would forbid touching such a role at all; testing the delta forbids
// exactly the escalation while leaving the harmless edits alone. The same delta
// form applies to overwrites, where clearing a deny grants just as effectively
// as setting an allow.
//
// # Cache invalidation is part of the security boundary
//
// perms answers permission questions from an epoch-stamped Redis cache. Every
// mutation here therefore calls perms.BumpEpoch AFTER its database write commits
// and BEFORE it emits the corresponding event. Bumping before the write would
// let a concurrent reader repopulate the new epoch from the old rows; emitting
// before the bump would let a client that re-resolves on the event read a
// permission set the server has already revoked.
//
// # Wire representation
//
// Permission bitfields cross the wire as DECIMAL STRINGS, never as JSON numbers:
// the field is 63 bits wide and a float64 round-trip silently drops precision
// above 2^53. Parse with permissions.Parse, emit with Bits.String.
//
// # Events
//
// The events Hub has no guild topic — its subscription map is keyed by channel
// id — so guild-scoped events (role created/updated/deleted/reordered, member
// roles updated) are fanned out per member, mirroring guilds.broadcastToGuild.
// Channel-scoped events (overwrite updated) go to the channel topic.
package roles
