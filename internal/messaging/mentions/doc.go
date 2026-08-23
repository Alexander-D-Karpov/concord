// Package mentions parses @-mentions out of message content and resolves them
// to notification targets: users, guild roles, @everyone and @here.
//
// # Two stages
//
// Scan first masks every span in which an @ must not be read as a mention --
// fenced code blocks, inline code spans, block quotes, and backslash escapes --
// and only then matches. The order is a correctness requirement, not a nicety:
// without it a message that merely quotes "@everyone" inside a code sample pings
// the whole guild, and there is no way to document the syntax without firing it.
//
// Parser.ParseMentions then resolves the refs against the database and applies
// the permission gate in one place:
//
//   - @everyone / @here require permissions.MentionEveryone in the channel.
//   - A role mention requires guild_roles.mentionable, or MentionEveryone.
//
// A gate failure strips the ref and records it in Result.DroppedBroad /
// DroppedRoles. It is never an error: the message still sends. Rejecting the
// whole send would both lose a user's message because they typed "@everyone
// lunch?" and leak the permission map to them.
//
// # Storage
//
// Parser.Store writes the resolved set to message_mentions in one batch, with a
// mention_type per row (migration 036). Callers should use it instead of writing
// mention rows themselves, or role and broad mentions are parsed and then
// discarded and the notification fan-out has nothing to read.
//
// Result.Users is what the generic message read path surfaces as
// Message.Mentions, so that field keeps meaning exactly "mentioned users". Roles
// and broad mentions stay separate because they resolve to recipients at notify
// time; a stored expansion would go stale as role membership changes.
//
// There is one *Parser in the process, shared by the room and DM services, so
// the surface travels with each call in a Scope rather than living on the
// Parser. A zero Scope (ChannelID == uuid.Nil) is the DM surface: roles,
// @everyone and @here are meaningless between two people and are dropped.
package mentions
