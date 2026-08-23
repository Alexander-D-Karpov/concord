// Package features is the aggregate "extra messaging features" service: message
// forwards, scheduled messages, bookmarks, drafts, notification overrides, channel
// media, and GIF search.
//
// Aggregator composes the newer per-feature services (polls, slow mode, stickers,
// custom emoji) over this legacy monolithic Service to present one gRPC surface.
//
// # Scheduled delivery
//
// RunScheduler is a long-running background loop that delivers scheduled messages
// using a FOR UPDATE SKIP LOCKED claim (ClaimNextScheduledMessage) for safe
// concurrent delivery, with recovery and failure semantics for stuck rows.
//
// Delivery re-authorizes the author against the destination as it is at delivery
// time, not as it was at schedule time. That is the correctness property this
// loop exists to hold: access can be revoked, a member can be removed, and a DM
// recipient can block the sender in the hours between the two. It fails CLOSED —
// without a permission checker installed (SetPermissionChecker) it refuses to
// deliver rather than falling back to an unchecked insert.
//
// Once authorized, the message is handed to a ScheduledSender (see senders.go),
// which re-enters the live send path so a scheduled message goes through the same
// word filter, mention parsing, push decision and event fan-out as a live one.
// When no sender is installed the loop delivers in-package instead: a reduced but
// still-authorized path, kept so a composition root that has not yet wired the
// adapter delivers rather than stalls.
package features
