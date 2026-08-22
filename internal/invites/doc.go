// Package invites owns code-first guild invites: shareable links, invites
// addressed to a single user (the invite inbox), and a guild's vanity URL.
//
// One table backs both flows (see migration 026_guild_invites.sql). A row with
// target_user_id IS NULL is an open link invite; a non-null target_user_id is an
// addressed invite that shows up in that user's inbox. Keeping them in one table
// means accepting an invite is a single conditional UPDATE with a single race
// analysis, instead of two lookups against two tables.
//
// # Boundary with the guilds package
//
// This package deliberately does not import internal/guilds. It knows how to
// mint, list, revoke and *claim* an invite code; it does not know what a guild
// permission is, whether the caller is banned, or how membership is written.
// Everything on the guild side of that line goes through the GuildGateway
// interface, which the composition root in cmd/concord-api implements with a
// small adapter. Concretely:
//
//   - Service.Accept validates and claims the code and returns a Claim. It does
//     not add the member. Handler.AcceptInvite then calls
//     GuildGateway.JoinFromInvite, which is where the ban check and the
//     membership write live.
//   - Permission checks ("may this caller manage this guild's invites?") are
//     delegated to GuildGateway.CanManageInvites rather than re-implemented here.
//
// The gateway is injected with Service.SetGuildGateway. It is required: when it
// is unset, every operation that needs a guild decision fails closed with an
// Internal error naming the setter, because silently skipping an authorization
// check is worse than a loud misconfiguration.
package invites
