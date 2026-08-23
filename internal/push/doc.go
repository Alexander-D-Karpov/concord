// Package push owns device registration, notification policy, and delivery to
// FCM/APNs.
//
// # Layers
//
//   - Repository/Service: push_devices CRUD and the gRPC handler.
//   - Sender (fcm.go, apns.go, noop.go) and Dispatcher: asynchronous delivery,
//     platform routing, and self-healing removal of tokens a provider rejects.
//   - Notifier + NotifyRepository (notifier.go, candidates.go): who a message
//     notifies.
//   - internal/push/notify: the pure predicate that decides it.
//
// # Fan-out
//
// The room path is batched. NotifyRoomMessage costs exactly two queries per
// message regardless of guild size: one indexed metadata lookup, and one query
// that returns every member with their block status, mention flags and full
// override chain already joined. The policy is then applied in Go by
// notify.Decide, which is pure and exhaustively unit tested.
//
// That replaces a per-member loop that issued one notification_overrides query
// per member per message -- 1001 queries for a 1000-member guild -- and which
// could only ever honour the "nothing" level.
//
// Three independent guards bound an @everyone:
//
//  1. permissions.MentionEveryone, enforced upstream in the mention parser, so
//     an unauthorized broad mention never reaches storage.
//  2. NotifyOptions.EveryoneMaxMembers, a guild-size ceiling.
//  3. NotifyOptions.EveryonePerMinute, a per-(channel, author) rate limit.
//
// Guards 2 and 3 downgrade rather than reject: the message and its mention row
// are kept so clients can still render the highlight, only the ping is dropped,
// and every drop is logged at Warn. A drop that is not logged reads as "everyone
// was notified" when they were not.
//
// # Schema coupling to be aware of
//
// Migration 036 makes message_mentions.user_id NULLable so a row can describe a
// role, @everyone or @here instead of a user. Any reader that scans that column
// into a non-pointer type breaks the first time a room contains a broad mention.
// The one such reader is Core.GetMentionsBatch in internal/messaging/message,
// which filters `AND user_id IS NOT NULL` -- keep that filter. It is also what
// keeps Message.Mentions meaning exactly "mentioned users", with role and broad
// mentions surfaced separately rather than smuggled into that list.
package push
