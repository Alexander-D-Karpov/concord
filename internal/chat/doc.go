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
//
// # Search
//
// SearchMessages is global by default: with no room_id it covers every channel
// the caller can see, across every guild. Scope is resolved once per search
// (resolveSearchScope) and passed to the query as one channel-id array, because
// "which channels can this user see" is a permission question involving roles and
// per-channel overwrites, not a membership join. A channel the caller cannot see
// is simply absent; asking for one by id returns an empty page rather than
// PermissionDenied, so search is not an existence oracle. Pagination is a real
// keyset over the snowflake id -- see MaxSearchScopeChannels for the cost
// ceiling.
//
// # Link previews
//
// The send and edit paths extract URLs from message content and hand them to an
// unfurler (see SetLinkPreviews); no network work happens on the request path.
// The read paths decorate messages with the previews that have landed, filtered
// by the guild's link_previews_enabled setting -- a flag that was stored and
// never read by anything until now, so turning it off is newly meaningful and
// hides existing previews as well as preventing new ones.
package chat
