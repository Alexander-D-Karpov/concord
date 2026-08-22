// Package guilds owns the guild — the server container that sits above channels.
//
// It owns the guilds, guild_members, guild_bans, guild_voice_mutes,
// guild_settings, and guild_word_filters tables: guild CRUD, discovery, member
// management (roles, nicknames, per-guild avatars, timeouts), bans, voice mutes,
// and per-guild settings. Channels live in their own package; this package never
// creates or reads them, it only stores the three channel-pointer columns
// (system/rules/AFK) as opaque ids.
//
// Authorization in this phase reads exactly one signal: guild_members.legacy_role,
// one of "member"/"moderator"/"admin". The column is named `legacy_role` because a
// later permission system replaces it wholesale and the name has to stay greppable;
// the Go field is plain `Role`. The guild owner is ranked above every role (see
// rank in service.go) so no admin can act on them, and — because owner_id is
// assumed by later code to always name a live member — the owner may not leave
// their own guild without transferring ownership first.
//
// Moderation actions — kick, ban, unban, timeout, voice mute/unmute, role
// change, settings update, ownership transfer, guild delete — write an audit
// record through the optional AuditLogger (see audit.go). This package owns the
// only implementation of those actions, so it is also the only place that can
// record them; internal/admin merely reads the trail back.
//
// Caching is active only when built with NewRepositoryWithCache, and covers the
// guild record and its settings. Member reads are deliberately uncached: a Member
// carries the user's live presence (users.status), which a five-minute cache would
// serve stale.
//
// guilds.member_count is maintained by the trg_guild_member_count trigger. Read it;
// never write it.
package guilds
