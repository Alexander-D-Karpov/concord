package features

import (
	"context"

	"github.com/google/uuid"
)

// ScheduledSend is one due scheduled message rendered as a send request.
//
// It exists so the scheduler can hand a message to the live send path without
// this package importing internal/chat or internal/dm. That import is not merely
// undesirable, it is impossible: internal/push imports internal/features (for
// notification overrides) and internal/chat imports internal/push, so a features
// → chat edge would close a cycle. The adapter that turns a ScheduledSend into
// chat.SendMessageParams therefore lives in the composition root
// (cmd/concord-api), alongside newGuildGateway, which exists for the same reason.
type ScheduledSend struct {
	// MessageID is the snowflake reserved for this delivery by
	// GetOrSetScheduledMessageID. The sender MUST use it verbatim rather than
	// generating one: it is what makes a retry after a crash between insert and
	// MarkScheduledSent idempotent instead of a duplicate post.
	MessageID int64

	// ActorID is the scheduling author. There is no ambient identity in the
	// scheduler's context, so the sender must take the actor from here and not
	// from interceptor.GetUserID. Forging a context was rejected: it hides the
	// privileged path, and every other interceptor-derived value (roles,
	// request id, client IP) would be silently wrong.
	ActorID uuid.UUID

	// Exactly one of RoomID and ChannelID is set, matching the CHECK on
	// scheduled_messages.
	RoomID    uuid.UUID
	ChannelID uuid.UUID

	Content     string
	ReplyToID   *int64
	MentionIDs  []uuid.UUID
	Attachments []SendAttachment
	StickerID   *uuid.UUID
}

// ScheduledSender delivers a due scheduled message through the same code path a
// live send takes — permission resolution, word filter, mention parsing,
// attachments, push notification and stream fan-out — instead of the stripped
// insert the scheduler used to do itself.
//
// Both methods must treat the send as slow-mode exempt. A scheduled message has
// already waited; enforcing the cooldown would either drop it or, if it were
// rescheduled by the interval, loop forever.
//
// A permanent rejection (the author lost SEND_MESSAGES, was blocked, the channel
// is gone) must come back as an error carrying gRPC PermissionDenied,
// InvalidArgument or NotFound. The scheduler treats those as final and does not
// retry; anything else is retried up to scheduledMaxAttempts.
type ScheduledSender interface {
	// SendScheduledRoomMessage delivers s into s.RoomID.
	SendScheduledRoomMessage(ctx context.Context, s ScheduledSend) error
	// SendScheduledDirectMessage delivers s into s.ChannelID.
	SendScheduledDirectMessage(ctx context.Context, s ScheduledSend) error
}
