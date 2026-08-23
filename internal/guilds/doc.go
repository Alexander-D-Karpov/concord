// Package guilds owns the guild — the server container that sits above channels.
//
// It owns the guilds, guild_members, guild_bans, guild_voice_mutes,
// guild_settings, guild_word_filters, guild_onboarding, guild_auto_roles and
// guild_screening_acceptances tables: guild CRUD, discovery, member management
// (nicknames, per-guild avatars, timeouts), bans, voice mutes, per-guild
// settings, and the member-onboarding flow. Channels live in their own package;
// this package never creates them and reads them in exactly one place (verifying
// that a configured welcome channel belongs to this guild), otherwise storing the
// three channel-pointer columns (system/rules/AFK) as opaque ids. Roles
// themselves — guild_roles, role_members, channel_overwrites — belong to the
// roles service, not here; this package only reads role_members to report which
// roles a member holds.
//
// # Onboarding
//
// Everything that happens between "accepted an invite" and "is a participating
// member" hangs off Service.AddMember, the single join path (see onboarding.go):
//
//   - A welcome message is posted to a configured channel, through the injected
//     WelcomeSender, because posting belongs to internal/chat.
//   - Auto-roles are granted, through the injected RoleAuthority, because role
//     hierarchy belongs to internal/roles.
//   - Member screening gates participation. It is a ROLE-BASED gate, not a
//     pending-member state: a guild moves the participation permissions off
//     @everyone and onto a screened role, and accepting the rules grants that
//     role. The consequence is that "has not been screened" needs no new check
//     anywhere — every existing permission gate in the system already answers it,
//     and channel overwrites compose with it for free. A pending-member column
//     would instead have required every consumer (chat, voice, tasks, calendar,
//     …) to learn about it, and every one that forgot would be a hole.
//
// Both role paths borrow the authority of the administrator recorded in
// configured_by, and re-derive it on every grant: a configuration is a request
// to re-exercise authority that must still exist, not a standing grant of it.
//
// require_approval used to live in GuildSettings. It was stored, echoed back and
// audited, and read by no enforcement path at all. Migration 042 drops it; member
// screening is what now expresses the intent behind it.
//
// # Authorization
//
// Every decision goes through a perms.Checker, installed with
// SetPermissionChecker. There is no local rank ladder and no role column left to
// read: guild_members.legacy_role and the membership_role enum were dropped by
// migration 028. A Service with no checker installed denies every gated call
// rather than allowing it — see Service.checker for why that direction is not
// negotiable.
//
// Two operations are deliberately NOT permissions and stay explicit owner checks:
// deleting a guild and transferring it. Neither can be delegated, not even to an
// administrator. The owner is also un-actionable by moderation — the checker
// reports their hierarchy position as math.MaxInt32 — and may not leave their own
// guild, because owner_id is assumed everywhere to name a live member.
//
// Hierarchy is checked separately from permissions and is always STRICT: holding
// KICK_MEMBERS says a member may kick, and outranking the target says whom. Equal
// positions never authorize.
//
// Any committed write that can change somebody's effective permissions — a join, a
// departure, a kick, a ban, an ownership transfer, a guild delete — must call
// Service.bumpEpoch afterwards, or the checker keeps serving its cached answer for
// up to 30 seconds.
//
// Moderation actions — kick, ban, unban, timeout, voice mute/unmute, settings
// update, ownership transfer, guild delete — write an audit record through the
// optional AuditLogger (see audit.go). This package owns the only implementation
// of those actions, so it is also the only place that can record them;
// internal/admin merely reads the trail back.
//
// Caching is active only when built with NewRepositoryWithCache, and covers the
// guild record and its settings. Member reads are deliberately uncached: a Member
// carries the user's live presence (users.status), which a five-minute cache would
// serve stale.
//
// guilds.member_count is maintained by the trg_guild_member_count trigger. Read it;
// never write it.
package guilds
