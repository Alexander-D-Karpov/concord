// Package chat implements room (channel) text messaging: send, edit, delete,
// reactions, pins, threads, search, and mentions.
//
// It follows the repository/service/handler split (its handler file is
// handlers.go). Message IDs are int64 Snowflakes, not UUIDs.
//
// # Authorization
//
// SendMessage resolves the author's effective permissions in the channel exactly
// once (perms.Checker.Channel) and uses that one answer twice: SEND_MESSAGES
// decides whether the send is allowed at all, and the same bits decide the
// slow-mode exemption in slowmode.CheckAndStamp. Resolving twice would cost twice
// and could return two different answers for one message. The resolver clears
// SEND_MESSAGES when VIEW_CHANNEL is absent, so this single check also refuses
// posts to channels the author cannot see.
//
// Editing is author-only, with no permission override. Deleting allows the author
// or a caller holding MANAGE_MESSAGES: moderation suppresses a message, it never
// rewrites one.
//
// A Service with no checker installed (see SetPermissionChecker) refuses to send
// or moderate rather than allowing it.
//
// Sending also parses mentions and broadcasts mention notifications as a side
// effect; edit-history recording happens inside the repository's core edit
// transaction (via the RecordEdit hook wired in NewRepository), not in the
// service.
package chat
