// Package admin serves the audit trail: it is the read side of the record that
// moderation leaves behind, and it has no other responsibility.
//
// It used to implement kick, ban, unban, mute, the ban/mute listings and the
// per-room settings as well, against the flat room model. All of that moved to
// internal/guilds with the guild/channel data model, and none of it was kept
// here: two independent ban paths, each with its own authorization rules and its
// own idea of what a ban is, is a defect waiting to be found in production.
//
// What is left is ListAuditLog. Authorization is delegated — the caller must hold
// at least moderator rank in the guild, which is decided by the guilds service
// through the GuildAuthorizer interface, so the rank ladder (member < moderator <
// admin < owner) is defined in exactly one place. Reads are filterable by action,
// by actor and by time range, and expose the ip_address, user_agent and metadata
// that the table has always stored.
//
// The package layering is unchanged: handler.go translates proto to domain and
// back, service.go holds the authorization decision and the query shaping, and
// the storage itself belongs to internal/audit.
package admin
