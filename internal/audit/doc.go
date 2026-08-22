// Package audit records audit events — chiefly guild moderation actions — to the
// audit_log table.
//
// Logger.Log persists one row (assigning an ID and timestamp when unset) and also
// emits a structured zap line; List and ListFiltered read events back scoped to a
// guild, newest first, with optional action/actor/time-range filters.
// RequestContext lifts the caller's IP and user agent off a gRPC context so an
// entry can record where the action came from.
//
// Two column-level facts are worth knowing before reading the SQL. IDs are stored
// as TEXT and carry no foreign keys, so audit history survives deletion of the
// guild or user it names — that is the whole point of an audit trail. And the
// scope column is still called room_id, from before guilds existed; Event.GuildID
// maps onto it, and nothing was renamed because a rename would buy nothing and
// cost a migration over history rows.
//
// The package is deliberately a leaf: it writes and reads rows and knows nothing
// about who is allowed to see them. Authorization for reads lives in
// internal/admin; the writers are the domain services themselves.
package audit
