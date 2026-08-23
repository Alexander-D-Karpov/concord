package chat

import (
	"context"
	"fmt"
	"strconv"
	"time"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/automod"
	"github.com/Alexander-D-Karpov/concord/internal/channels"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/editing"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/mentions"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/slowmode"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/push"
	"github.com/Alexander-D-Karpov/concord/internal/social/blocks"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// MessagePusher notifies a room member of a new message (nil-safe; injected).
type MessagePusher interface {
	// NotifyRoomMessage computes the notify set for one room message in a single
	// query and returns the recipients it pushed to.
	//
	// Returning the set is the point: the stream fan-out below must address
	// exactly the same people. Deciding twice -- once for push, once for events --
	// lets a blocked or muted user still receive the stream event.
	NotifyRoomMessage(ctx context.Context, m push.RoomMessage) []uuid.UUID
}

// Service holds the room-messaging business logic: it enforces membership and
// slow mode, coordinates the repository with mention parsing and edit-history
// recording, caches membership/messages/pins, and broadcasts stream events via
// the hub. cache may be nil, in which case every path falls back to the repo.
type Service struct {
	repo          *Repository
	hub           *events.Hub
	channels      *channels.Repository
	guilds        *guilds.Repository
	cache         *cache.AsidePattern
	slowmode      *slowmode.Service
	mentions      *mentions.Parser
	recorder      *editing.Recorder
	editReader    *editing.Reader
	push          MessagePusher
	perms         perms.Checker
	blocks        *blocks.Service
	reactionRoles ReactionRoleDispatcher
	automod       automod.Evaluator

	previewQueue PreviewEnqueuer
	previewStore PreviewStore
}

// SetPusher installs the push notifier used to notify room members of new messages.
func (s *Service) SetPusher(p MessagePusher) { s.push = p }

// SetAutoMod installs the automod evaluator run on every send. Until it is set,
// no automod rule is evaluated; the rest of the send path is unchanged.
func (s *Service) SetAutoMod(a automod.Evaluator) { s.automod = a }

// SetBlocks installs the block service used by BlockedUserIDs.
//
// Room chat does not refuse a send because of a block -- a block is a two-party
// relation and a channel is not -- so this is a read-side helper only. Until it is
// set, BlockedUserIDs reports an empty set.
func (s *Service) SetBlocks(b *blocks.Service) { s.blocks = b }

// BlockedUserIDs returns the caller's symmetric block set: everyone they have
// blocked plus everyone who has blocked them.
//
// Room message reads deliberately do not filter blocked authors server-side.
// Anti-joining blocked_users into all eight message read paths would cost a join
// per page, destroy reply and thread context (a reply to a hidden message becomes
// an orphan), and still not be what most clients want. This returns the whole set
// in one cached lookup so a client can collapse or grey out locally -- the cheap
// correct primitive, rather than a block check per message.
func (s *Service) BlockedUserIDs(ctx context.Context) ([]string, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}
	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}
	if s.blocks == nil {
		return nil, nil
	}
	rel, err := s.blocks.RelationFor(ctx, userUUID)
	if err != nil {
		return nil, errors.Internal("failed to load block relation", err)
	}
	out := make([]string, 0, len(rel.Outgoing)+len(rel.Incoming))
	for id := range rel.ExcludedIDs() {
		out = append(out, id)
	}
	return out, nil
}

// SetPermissionChecker installs the permission checker used to authorize sending
// and moderating messages. The composition root must call it.
func (s *Service) SetPermissionChecker(c perms.Checker) { s.perms = c }

// checker returns the installed permission checker, or an error if there is none.
//
// Like every other service in this system it fails closed: an unwired checker
// refuses sends rather than allowing them. A chat service that let anyone post
// anywhere because a constructor line was missing would look perfectly healthy
// from the outside.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// NewService assembles the room-messaging Service from its collaborators. A nil
// aside disables caching; a nil slowmode, mentions, hub, or editReader disables
// the corresponding feature at call time.
func NewService(repo *Repository, channelsRepo *channels.Repository, guildsRepo *guilds.Repository, hub *events.Hub, aside *cache.AsidePattern, sm *slowmode.Service, mp *mentions.Parser, rec *editing.Recorder, er *editing.Reader) *Service {
	return &Service{
		repo:       repo,
		hub:        hub,
		channels:   channelsRepo,
		guilds:     guildsRepo,
		cache:      aside,
		slowmode:   sm,
		mentions:   mp,
		recorder:   rec,
		editReader: er,
	}
}

// SendMessageParams is the input to SendMessage. Beyond RoomID/Content it
// carries optional reply, mention-hint, attachment, forward, and media-group
// data; the Forward* fields together describe a forwarded message's origin.
type SendMessageParams struct {
	RoomID  string
	Content string

	ReplyToID   *int64
	MentionIDs  []uuid.UUID
	Attachments []Attachment

	ForwardFromUserID   *uuid.UUID
	ForwardFromUserName *string
	ForwardFromRoomID   *uuid.UUID
	ForwardFromMsgID    *int64
	ForwardOriginalTS   *time.Time

	MediaGroupID       *string
	ReplyQuotedContent *string
	ReplyMentionAuthor bool

	// The three fields below exist so a due scheduled message can be delivered
	// through this exact path rather than a stripped-down insert. They are unset
	// for a live send.

	// ActorID overrides the ambient authenticated identity. The scheduler has no
	// interceptor context, and forging one was rejected: it hides the privileged
	// path and would leave every other context-derived value silently wrong.
	ActorID uuid.UUID

	// BypassSlowMode skips the cooldown. A scheduled message has already waited;
	// enforcing the cooldown would either drop it or, if rescheduled by the
	// interval, loop forever.
	BypassSlowMode bool

	// PresetID reuses the snowflake reserved at scheduling time. Reusing it is
	// what makes a retry after a crash between insert and mark-sent idempotent
	// rather than a duplicate post.
	PresetID int64

	// StickerID attaches a sticker instead of, or alongside, text.
	StickerID *uuid.UUID
}

const (
	// MaxMessageContentLength is the upper bound on message text; longer content
	// is rejected with BadRequest.
	MaxMessageContentLength = 10000
	// MaxAttachmentsPerMessage caps attachments per message (also mirrored into
	// the repository's TableSpec).
	MaxAttachmentsPerMessage = 10
	// membershipCacheTTL is how long a room-membership result is cached.
	membershipCacheTTL = 30 * time.Second
	// messageCacheTTL is how long a single fetched message is cached.
	messageCacheTTL = 5 * time.Minute
	// pinnedTTL is how long a room's pinned-message list is cached.
	pinnedTTL = 10 * time.Minute
)

// isMember reports whether userID belongs to roomID, caching the boolean under
// "m:<room>:<user>" for membershipCacheTTL. A missing membership is cached as
// false (not an error); on any cache failure it falls through to a direct repo
// lookup so correctness never depends on the cache.
func (s *Service) isMember(ctx context.Context, roomID, userID uuid.UUID) (bool, error) {
	key := fmt.Sprintf("m:%s:%s", roomID.String(), userID.String())

	loader := func() (interface{}, error) {
		_, err := s.channels.GetMember(ctx, roomID, userID)
		if err != nil {
			if errors.IsNotFound(err) {
				return false, nil
			}
			return nil, err
		}
		return true, nil
	}

	if s.cache != nil {
		v, err := s.cache.GetOrLoad(ctx, key, membershipCacheTTL, loader)
		if err == nil {
			if b, ok := v.(bool); ok {
				return b, nil
			}
		}
	}

	_, err := s.channels.GetMember(ctx, roomID, userID)
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SendMessage validates and persists a new room message, then fans out events.
//
// Authorization is a single permission resolution against the channel: the caller
// must hold SEND_MESSAGES there, and the same resolved bits decide the slow-mode
// exemption. One resolution, not two, because two could disagree — and because the
// resolver already clears SEND_MESSAGES when VIEW_CHANNEL is missing, so this one
// check also covers "cannot post in a channel you cannot see".
//
// It enforces the content and attachment size limits, and applies slow mode via
// slowmode.CheckAndStamp (returning BadRequest with the remaining wait when the
// user is rate-limited).
// After insert it resolves mentions (parsing content plus the caller's hints),
// persists mention rows, bumps the parent reply count for replies, then
// asynchronously broadcasts MessageCreated to the room and per-user mention
// notifications. Broadcasts run in a goroutine, so a returned message does not
// guarantee delivery.
func (s *Service) SendMessage(ctx context.Context, params SendMessageParams) (*Message, error) {
	userID := interceptor.GetUserID(ctx)
	if params.ActorID != uuid.Nil {
		userID = params.ActorID.String()
	}
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}

	if len(params.Content) > MaxMessageContentLength {
		return nil, errors.BadRequest("message content too large")
	}
	if len(params.Attachments) > MaxAttachmentsPerMessage {
		return nil, errors.BadRequest("too many attachments")
	}

	roomUUID, err := uuid.Parse(params.RoomID)
	if err != nil {
		return nil, errors.BadRequest("invalid room id")
	}
	authorUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	pc, err := s.checker()
	if err != nil {
		return nil, err
	}

	// One resolution answers both questions below: may they post here, and are
	// they exempt from this channel's cooldown.
	authorPerms, err := pc.Channel(ctx, roomUUID, authorUUID)
	if err != nil {
		return nil, err
	}
	if !authorPerms.Has(permissions.SendMessages) {
		return nil, errors.Forbidden("missing permission: SEND_MESSAGES")
	}

	// Settings are guild-scoped, so resolve the channel's guild first. The word
	// filter and the timeout check both read from here.
	guildID, settings, err := s.guildSettingsForChannel(ctx, roomUUID)
	if err != nil {
		return nil, err
	}

	// Before slow mode, which has a side effect. See requireNotTimedOut.
	if err := s.requireNotTimedOut(ctx, guildID, authorUUID); err != nil {
		return nil, err
	}

	// AutoMod runs before the word filter and before slow mode. Before the filter
	// because it decides on what the author actually wrote, not on a masked copy;
	// before slow mode because a rejected message must not consume the cooldown
	// stamp, for the same reason the timeout check sits above.
	//
	// EvaluateMessage cannot fail -- it returns no error at all -- so automod being
	// unreachable degrades to an unfiltered message rather than a refused one. That
	// is deliberate: the authorization checks above already ran and already failed
	// closed, and a platform that stops accepting messages when a cache blips is a
	// worse outcome than a filter gap.
	if s.automod != nil {
		if d := s.automod.EvaluateMessage(ctx, automod.Message{
			GuildID: guildID, ChannelID: roomUUID, AuthorID: authorUUID, Content: params.Content,
		}); d.Blocked() {
			return nil, errors.BadRequest("message blocked by automod rule: " + d.BlockReason())
		}
	}

	// Mask any configured filter words before the message is persisted or parsed.
	if len(settings.WordFilters) > 0 {
		params.Content = censorWords(params.Content, settings.WordFilters)
	}

	if s.slowmode != nil && !params.BypassSlowMode {
		if remaining, err := s.slowmode.CheckAndStamp(ctx, roomUUID, authorUUID, authorPerms); err != nil {
			return nil, errors.Internal("slowmode check failed", err)
		} else if remaining > 0 {
			return nil, errors.BadRequest(fmt.Sprintf("slow mode: wait %d seconds", remaining))
		}
	}

	msg := &Message{
		RoomID:              roomUUID,
		AuthorID:            authorUUID,
		Content:             params.Content,
		Attachments:         params.Attachments,
		ReplyToID:           params.ReplyToID,
		ForwardFromUserID:   params.ForwardFromUserID,
		ForwardFromUserName: params.ForwardFromUserName,
		ForwardFromRoomID:   params.ForwardFromRoomID,
		ForwardFromMsgID:    params.ForwardFromMsgID,
		ForwardOriginalTS:   params.ForwardOriginalTS,
		MediaGroupID:        params.MediaGroupID,
		ReplyQuotedContent:  params.ReplyQuotedContent,
		ReplyMentionAuthor:  params.ReplyMentionAuthor,
	}
	// Reuse the snowflake reserved at scheduling time, so a retry after a crash
	// between insert and mark-sent is idempotent. Create only generates an id
	// when this is zero.
	if params.PresetID != 0 {
		msg.ID = params.PresetID
	}

	if err := s.repo.Create(ctx, msg); err != nil {
		return nil, errors.Internal("failed to create message", err)
	}

	// Link previews are handed off here and never awaited. queuePreviews does a
	// regexp scan and a non-blocking channel send; the HTTP fetch happens on a
	// worker. Nothing below this line, and nothing the caller sees, depends on it.
	s.queuePreviews(roomUUID, msg.ID, msg.Content, settings.LinkPreviewsEnabled)

	// Mentions are resolved against the author's already-resolved permissions, so
	// @everyone/@here and role pings are gated without a second permission query
	// that could disagree with the one that authorized the send.
	//
	// A ping the author may not send is stripped, never rejected: losing a message
	// because it happened to contain "@everyone lunch?" is worse than a downgraded
	// ping, and refusing would leak the permission map back to the sender.
	resolved := params.MentionIDs
	var mentionResult mentions.Result
	if s.mentions != nil {
		r, err := s.mentions.ParseMentions(ctx,
			mentions.Scope{ChannelID: roomUUID, AuthorPerms: authorPerms},
			params.Content, params.MentionIDs)
		if err != nil {
			s.hub.Logger().Warn("mention parse failed", zap.Error(err))
		}
		mentionResult = r
		resolved = r.Users
		if r.DroppedBroad || r.DroppedRoles > 0 {
			s.hub.Logger().Info("stripped mentions the author may not send",
				zap.String("message_id", strconv.FormatInt(msg.ID, 10)),
				zap.Bool("broad", r.DroppedBroad),
				zap.Int("roles", r.DroppedRoles))
		}
	}
	if !mentionResult.Empty() {
		if err := s.mentions.Store(ctx, msg.ID, mentionResult); err != nil {
			return nil, errors.Internal("failed to create mentions", err)
		}
		msg.Mentions = resolved
	}

	if msg.ReplyToID != nil {
		if err := s.repo.IncrementReplyCount(ctx, *msg.ReplyToID); err != nil {
			return nil, errors.Internal("failed to increment reply count", err)
		}
	}

	// One decision for the whole channel, computed before the fan-out below: an
	// @everyone in a large guild used to mean a query per recipient, and deciding
	// separately for push and for stream events let a blocked or muted user still
	// receive the event.
	var notified []uuid.UUID
	if s.push != nil {
		notified = s.push.NotifyRoomMessage(ctx, push.RoomMessage{
			ChannelID: roomUUID,
			MessageID: msg.ID,
			AuthorID:  authorUUID,
			Everyone:  mentionResult.Everyone,
			Here:      mentionResult.Here,
		})
	} else {
		notified = resolved
	}

	if s.hub != nil {
		go s.hub.BroadcastToRoom(params.RoomID, &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageCreated{
				MessageCreated: &streamv1.MessageCreated{Message: toProtoMessage(msg)},
			},
		})
		if len(notified) > 0 {
			s.broadcastMentionNotifications(ctx, msg, notified, authorUUID)
		}
	}

	return msg, nil
}

// broadcastMentionNotifications sends a per-user MessageCreated event to each
// mentioned user (with Mentions narrowed to just that user), skipping the author
// so self-mentions don't notify. It is a no-op when no hub is configured.
func (s *Service) broadcastMentionNotifications(ctx context.Context, msg *Message, mentionIDs []uuid.UUID, authorID uuid.UUID) {
	if s.hub == nil {
		return
	}

	for _, mentionedUserID := range mentionIDs {
		if mentionedUserID == authorID {
			continue
		}

		s.hub.BroadcastToUser(mentionedUserID.String(), &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageCreated{
				MessageCreated: &streamv1.MessageCreated{
					Message: &commonv1.Message{
						Id:        strconv.FormatInt(msg.ID, 10),
						RoomId:    msg.RoomID.String(),
						AuthorId:  msg.AuthorID.String(),
						Content:   msg.Content,
						CreatedAt: timestamppb.New(msg.CreatedAt),
						Mentions:  []string{mentionedUserID.String()},
					},
				},
			},
		})
	}
}

// GetMessage returns a single message after verifying the caller is a member of
// roomID. It serves from the "msg:<id>" cache when present, but a cached message
// whose RoomID differs from roomID is treated as NotFound so cross-room reads
// leak nothing; on a miss it loads from the repo and back-fills the cache.
func (s *Service) GetMessage(ctx context.Context, roomID string, messageID int64) (*Message, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}

	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return nil, errors.BadRequest("invalid room id")
	}

	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	ok, err := s.isMember(ctx, roomUUID, userUUID)
	if err != nil {
		return nil, errors.Internal("membership check failed", err)
	}
	if !ok {
		return nil, errors.Forbidden("not a room member")
	}

	cacheKey := fmt.Sprintf("msg:%d", messageID)

	if s.cache != nil {
		var cached Message
		err := s.cache.Get(ctx, cacheKey, &cached)
		if err == nil {
			if cached.RoomID != roomUUID {
				return nil, errors.NotFound("message not found in this room")
			}
			s.attachPreviews(ctx, s.previewsEnabledFor(ctx, roomUUID), &cached)
			return &cached, nil
		}
		if err != nil && err != cache.ErrCacheMiss {
			return nil, errors.Internal("cache read failed", err)
		}
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return nil, err
	}

	if msg.RoomID != roomUUID {
		return nil, errors.NotFound("message not found in this room")
	}

	// Cache the undecorated message, then decorate the copy that is returned. A
	// message is cached the moment it is first read, which for a fresh send is
	// before its previews have landed; storing the decorated object would freeze
	// that empty list for the whole TTL.
	if s.cache != nil {
		_ = s.cache.Set(ctx, cacheKey, msg, messageCacheTTL)
	}
	s.attachPreviews(ctx, s.previewsEnabledFor(ctx, roomUUID), msg)

	return msg, nil
}

// EditMessage replaces a message's content. Only the original author may edit
// (Forbidden otherwise), and the message must belong to roomID (NotFound
// otherwise). On success it invalidates the message cache and asynchronously
// broadcasts MessageEdited to the room.
//
// There is no permission that overrides authorship here, and MANAGE_MESSAGES
// deliberately does not grant one: moderation removes a message (see
// DeleteMessage), it does not rewrite it.
func (s *Service) EditMessage(ctx context.Context, roomID string, messageID int64, content string) (*Message, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return nil, err
	}

	if msg.RoomID.String() != roomID {
		return nil, errors.NotFound("message not found in this room")
	}

	if msg.AuthorID.String() != userID {
		return nil, errors.Forbidden("can only edit own messages")
	}

	// Apply the guild's word filter to edited content too, so an edit cannot bypass it.
	guildID, settings, err := s.guildSettingsForChannel(ctx, msg.RoomID)
	if err != nil {
		return nil, err
	}

	// A timeout must cover edits, not just sends: otherwise a silenced member simply
	// rewrites one of their old messages into whatever they wanted to say next, and
	// the timeout is decorative.
	authorUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}
	if err := s.requireNotTimedOut(ctx, guildID, authorUUID); err != nil {
		return nil, err
	}

	content = censorWords(content, settings.WordFilters)

	msg.Content = content
	if err := s.repo.Update(ctx, msg, s.recorder); err != nil {
		return nil, err
	}

	if s.cache != nil {
		cacheKey := fmt.Sprintf("msg:%d", messageID)
		_ = s.cache.Invalidate(ctx, cacheKey)
	}

	// The edited text may have gained, lost or changed links, so the old previews
	// are dropped and the new content is re-extracted. Same handoff as the send
	// path: no network work happens here.
	s.requeuePreviewsAfterEdit(ctx, msg.RoomID, messageID, msg.Content, settings.LinkPreviewsEnabled)

	if s.hub != nil {
		go s.hub.BroadcastToRoom(roomID, &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageEdited{
				MessageEdited: &streamv1.MessageEdited{
					Message: &commonv1.Message{
						Id:        strconv.FormatInt(messageID, 10),
						RoomId:    msg.RoomID.String(),
						AuthorId:  msg.AuthorID.String(),
						Content:   msg.Content,
						CreatedAt: timestamppb.New(msg.CreatedAt),
						EditedAt:  timestamppb.New(*msg.EditedAt),
					},
				},
			},
		})
	}

	return msg, nil
}

// DeleteMessage soft-deletes a message. The author may always delete their own;
// anyone else needs MANAGE_MESSAGES in the channel. The message must belong to
// roomID. On success it invalidates the cache and asynchronously broadcasts
// MessageDeleted to the room.
//
// Note the asymmetry with EditMessage, which stays author-only however much
// authority the caller holds. A moderator may take a message down — that is
// visible, and the audit trail and edit history both survive it — but must never
// be able to put different words in someone else's mouth.
func (s *Service) DeleteMessage(ctx context.Context, roomID string, messageID int64) error {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return errors.Unauthorized("user not authenticated")
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return err
	}

	if msg.RoomID.String() != roomID {
		return errors.NotFound("message not found in this room")
	}

	if msg.AuthorID.String() != userID {
		userUUID, err := uuid.Parse(userID)
		if err != nil {
			return errors.BadRequest("invalid user id")
		}
		pc, err := s.checker()
		if err != nil {
			return err
		}
		if err := pc.RequireChannel(ctx, msg.RoomID, userUUID, permissions.ManageMessages); err != nil {
			return err
		}
	}

	if err := s.repo.SoftDelete(ctx, messageID); err != nil {
		return err
	}

	if s.cache != nil {
		cacheKey := fmt.Sprintf("msg:%d", messageID)
		_ = s.cache.Invalidate(ctx, cacheKey)
	}

	if s.hub != nil {
		go s.hub.BroadcastToRoom(roomID, &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageDeleted{
				MessageDeleted: &streamv1.MessageDeleted{
					MessageId: strconv.FormatInt(messageID, 10),
					RoomId:    roomID,
				},
			},
		})
	}

	return nil
}

// ListMessages returns a page of a room's messages for a member of that room.
// It over-fetches by one (limit+1) to compute the hasMore flag, trimming the
// extra element before returning.
func (s *Service) ListMessages(ctx context.Context, roomID string, beforeID, afterID *int64, limit int) ([]*Message, bool, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, false, errors.Unauthorized("user not authenticated")
	}

	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return nil, false, errors.BadRequest("invalid room id")
	}

	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, false, errors.BadRequest("invalid user id")
	}

	ok, err := s.isMember(ctx, roomUUID, userUUID)
	if err != nil {
		return nil, false, errors.Internal("membership check failed", err)
	}
	if !ok {
		return nil, false, errors.Forbidden("not a room member")
	}

	if limit <= 0 || limit > 100 {
		limit = 50
	}

	messages, err := s.repo.ListByRoom(ctx, roomUUID, beforeID, afterID, limit+1)
	if err != nil {
		return nil, false, err
	}

	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}

	s.attachPreviews(ctx, s.previewsEnabledFor(ctx, roomUUID), messages...)

	return messages, hasMore, nil
}

// AddReaction adds the caller's emoji reaction to a message in roomID. It
// verifies the message belongs to the room, invalidates the message cache, and
// asynchronously broadcasts MessageReactionAdded. Note it does not re-check room
// membership here beyond the room-match check.
func (s *Service) AddReaction(ctx context.Context, roomID string, messageID int64, emoji string) (*Reaction, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}

	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return nil, err
	}

	if msg.RoomID.String() != roomID {
		return nil, errors.NotFound("message not found in this room")
	}

	reaction, err := s.repo.AddReaction(ctx, messageID, userUUID, emoji)
	if err != nil {
		return nil, err
	}

	if s.cache != nil {
		cacheKey := fmt.Sprintf("msg:%d", messageID)
		_ = s.cache.Invalidate(ctx, cacheKey)
	}

	if s.hub != nil {
		go s.hub.BroadcastToRoom(roomID, &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageReactionAdded{
				MessageReactionAdded: &streamv1.MessageReactionAdded{
					MessageId: strconv.FormatInt(messageID, 10),
					RoomId:    roomID,
					Reaction: &commonv1.MessageReaction{
						Id:        reaction.ID.String(),
						MessageId: strconv.FormatInt(messageID, 10),
						UserId:    userID,
						Emoji:     emoji,
						CreatedAt: timestamppb.New(reaction.CreatedAt),
					},
				},
			},
		})
	}

	s.dispatchReactionRole(ctx, msg.RoomID, messageID, userUUID, emoji, true)

	return reaction, nil
}

// RemoveReaction removes the caller's emoji reaction from a message in roomID,
// invalidates the message cache, and asynchronously broadcasts
// MessageReactionRemoved with the removed reaction's ID.
func (s *Service) RemoveReaction(ctx context.Context, roomID string, messageID int64, emoji string) error {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return errors.Unauthorized("user not authenticated")
	}

	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return errors.BadRequest("invalid user id")
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return err
	}

	if msg.RoomID.String() != roomID {
		return errors.NotFound("message not found in this room")
	}

	reactionID, err := s.repo.RemoveReaction(ctx, messageID, userUUID, emoji)
	if err != nil {
		return err
	}

	if s.cache != nil {
		cacheKey := fmt.Sprintf("msg:%d", messageID)
		_ = s.cache.Invalidate(ctx, cacheKey)
	}

	if s.hub != nil {
		go s.hub.BroadcastToRoom(roomID, &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageReactionRemoved{
				MessageReactionRemoved: &streamv1.MessageReactionRemoved{
					MessageId:  strconv.FormatInt(messageID, 10),
					RoomId:     roomID,
					ReactionId: reactionID.String(),
					UserId:     userID,
				},
			},
		})
	}

	if roomUUID, err := uuid.Parse(roomID); err == nil {
		s.dispatchReactionRole(ctx, roomUUID, messageID, userUUID, emoji, false)
	}

	return nil
}

// PinMessage pins a message in roomID on behalf of the caller (recorded as the
// pinner), verifying the message belongs to the room. On success it invalidates
// the message cache and asynchronously broadcasts MessagePinned.
func (s *Service) PinMessage(ctx context.Context, roomID string, messageID int64) error {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return errors.Unauthorized("user not authenticated")
	}

	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return errors.BadRequest("invalid room id")
	}

	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return errors.BadRequest("invalid user id")
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return err
	}

	if msg.RoomID != roomUUID {
		return errors.NotFound("message not found in this room")
	}

	if err := s.repo.PinMessage(ctx, roomUUID, messageID, userUUID); err != nil {
		return err
	}

	if s.cache != nil {
		cacheKey := fmt.Sprintf("msg:%d", messageID)
		_ = s.cache.Invalidate(ctx, cacheKey)
	}

	if s.hub != nil {
		go s.hub.BroadcastToRoom(roomID, &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessagePinned{
				MessagePinned: &streamv1.MessagePinned{
					MessageId: strconv.FormatInt(messageID, 10),
					RoomId:    roomID,
					PinnedBy:  userID,
				},
			},
		})
	}

	return nil
}

// UnpinMessage removes a room's pin for the message, verifying it belongs to the
// room, invalidates the message cache, and asynchronously broadcasts
// MessageUnpinned.
func (s *Service) UnpinMessage(ctx context.Context, roomID string, messageID int64) error {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return errors.Unauthorized("user not authenticated")
	}

	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return errors.BadRequest("invalid room id")
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return err
	}

	if msg.RoomID != roomUUID {
		return errors.NotFound("message not found in this room")
	}

	if err := s.repo.UnpinMessage(ctx, roomUUID, messageID); err != nil {
		return err
	}

	if s.cache != nil {
		cacheKey := fmt.Sprintf("msg:%d", messageID)
		_ = s.cache.Invalidate(ctx, cacheKey)
	}

	if s.hub != nil {
		go s.hub.BroadcastToRoom(roomID, &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageUnpinned{
				MessageUnpinned: &streamv1.MessageUnpinned{
					MessageId: strconv.FormatInt(messageID, 10),
					RoomId:    roomID,
				},
			},
		})
	}

	return nil
}

// ListPinnedMessages returns a room's pinned messages for a member of the room,
// read-through cached under "room:pinned:<room>" for pinnedTTL.
func (s *Service) ListPinnedMessages(ctx context.Context, roomID string) ([]*Message, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}
	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return nil, errors.BadRequest("invalid room id")
	}
	userUUID, _ := uuid.Parse(userID)
	ok, err := s.isMember(ctx, roomUUID, userUUID)
	if err != nil || !ok {
		if err != nil {
			return nil, errors.Internal("membership check failed", err)
		}
		return nil, errors.Forbidden("not a room member")
	}

	previews := s.previewsEnabledFor(ctx, roomUUID)

	if s.cache != nil {
		key := fmt.Sprintf("room:pinned:%s", roomID)
		var cached []*Message
		if err := s.cache.Get(ctx, key, &cached); err == nil {
			s.attachPreviews(ctx, previews, cached...)
			return cached, nil
		}
		msgs, err := s.repo.ListPinnedMessages(ctx, roomUUID)
		if err != nil {
			return nil, err
		}
		_ = s.cache.Set(ctx, key, msgs, pinnedTTL)
		s.attachPreviews(ctx, previews, msgs...)
		return msgs, nil
	}
	msgs, err := s.repo.ListPinnedMessages(ctx, roomUUID)
	if err != nil {
		return nil, err
	}
	s.attachPreviews(ctx, previews, msgs...)
	return msgs, nil
}

// GetThread returns a parent message and a page of its replies for a room
// member. Despite the name, beforeID is used as a numeric OFFSET into the reply
// list, not as a message-ID cursor. It over-fetches by one to compute hasMore.
func (s *Service) GetThread(ctx context.Context, roomID string, parentMessageID int64, beforeID *int64, limit int) (*Message, []*Message, bool, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, nil, false, errors.Unauthorized("user not authenticated")
	}

	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return nil, nil, false, errors.BadRequest("invalid room id")
	}

	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, nil, false, errors.BadRequest("invalid user id")
	}

	ok, err := s.isMember(ctx, roomUUID, userUUID)
	if err != nil {
		return nil, nil, false, errors.Internal("membership check failed", err)
	}
	if !ok {
		return nil, nil, false, errors.Forbidden("not a room member")
	}

	parent, err := s.repo.GetByID(ctx, parentMessageID)
	if err != nil {
		return nil, nil, false, err
	}

	if parent.RoomID != roomUUID {
		return nil, nil, false, errors.NotFound("message not found in this room")
	}

	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var offset int
	if beforeID != nil {
		offset = int(*beforeID)
	}

	replies, err := s.repo.GetThreadReplies(ctx, parentMessageID, limit+1, offset)
	if err != nil {
		return nil, nil, false, err
	}

	hasMore := len(replies) > limit
	if hasMore {
		replies = replies[:limit]
	}

	// One batch for the parent and its replies. The slice is built fresh rather
	// than appended to replies, whose backing array still has room for the
	// over-fetched element that was just trimmed off.
	page := make([]*Message, 0, len(replies)+1)
	page = append(page, parent)
	page = append(page, replies...)
	s.attachPreviews(ctx, s.previewsEnabledFor(ctx, roomUUID), page...)

	return parent, replies, hasMore, nil
}

// SearchParams is the input to SearchMessages. Every field except Query is
// optional; a bare Query searches everything the caller can see.
type SearchParams struct {
	// RoomID limits the search to one channel. Empty searches every channel the
	// caller can see, across every guild they belong to.
	RoomID string
	// Query is the full-text query. It still honours a "from:<handle>" token,
	// which AuthorID overrides when both are given.
	Query string
	// AuthorID restricts results to one author.
	AuthorID string
	// HasAttachment restricts results to messages with at least one attachment.
	HasAttachment bool
	// SentAfter / SentBefore bound the message timestamp: inclusive lower,
	// exclusive upper.
	SentAfter  *time.Time
	SentBefore *time.Time
	// Cursor is an opaque page token from a previous SearchResult.NextCursor.
	Cursor string
	// Limit is clamped to (0,100] and defaults to 50.
	Limit int
}

// SearchResult is one page of search hits plus the token for the next one.
type SearchResult struct {
	Messages   []*Message
	HasMore    bool
	NextCursor string
}

// SearchMessages runs a full-text search over the messages the caller can
// actually read.
//
// Scope is a permission question, not a membership question, and it is answered
// exactly once per search: resolveSearchScope turns the caller's guilds into the
// set of channels where they hold VIEW_CHANNEL, and that set goes into the query
// as a single `room_id = ANY(...)`. Resolving per result row would be both slower
// and wrong-shaped -- the set has to be known before the rows are chosen, or the
// keyset cursor cannot be applied to it. See MaxSearchScopeChannels for the cost
// ceiling.
//
// A channel the caller cannot see is absent from the results; asking for one by
// id returns an empty page rather than PermissionDenied, so search cannot be used
// to probe whether a private channel exists.
//
// Pagination is a real keyset over the snowflake id. The previous implementation
// accepted a `before` cursor and passed it to a repository method that had no
// cursor parameter at all, so every page of a paginated search returned page one.
func (s *Service) SearchMessages(ctx context.Context, p SearchParams) (*SearchResult, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}
	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	limit := p.Limit
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	filter := SearchFilter{
		HasAttachment: p.HasAttachment,
		SentAfter:     p.SentAfter,
		SentBefore:    p.SentBefore,
	}
	if p.AuthorID != "" {
		authorUUID, err := uuid.Parse(p.AuthorID)
		if err != nil {
			return nil, errors.BadRequest("invalid author id")
		}
		filter.AuthorID = &authorUUID
	}
	if p.Cursor != "" {
		beforeID, err := decodeSearchCursor(p.Cursor)
		if err != nil {
			return nil, err
		}
		filter.BeforeID = &beforeID
	}

	scope, err := s.searchScope(ctx, userUUID, p.RoomID)
	if err != nil {
		return nil, err
	}
	if len(scope) == 0 {
		return &SearchResult{}, nil
	}

	messages, err := s.repo.SearchGlobal(ctx, scope, p.Query, filter, limit+1)
	if err != nil {
		return nil, errors.Internal("search failed", err)
	}

	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}

	s.attachPreviewsAcrossRooms(ctx, messages)

	out := &SearchResult{Messages: messages, HasMore: hasMore}
	if hasMore && len(messages) > 0 {
		out.NextCursor = encodeSearchCursor(messages[len(messages)-1].ID)
	}
	return out, nil
}

// searchScope resolves the channel set one search runs over: either the single
// requested channel (when the caller can see it) or every channel they can see.
//
// The single-channel case skips resolveSearchScope entirely. Enumerating every
// guild the caller belongs to in order to answer a question about one known
// channel would be strictly more work for the same answer.
func (s *Service) searchScope(ctx context.Context, userID uuid.UUID, roomID string) ([]uuid.UUID, error) {
	if roomID == "" {
		return s.resolveSearchScope(ctx, userID)
	}

	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return nil, errors.BadRequest("invalid room id")
	}
	pc, err := s.checker()
	if err != nil {
		return nil, err
	}
	bits, err := pc.Channel(ctx, roomUUID, userID)
	if err != nil {
		// NotFound for a channel that does not exist, which is indistinguishable
		// from one the caller may not know about: both are an empty page.
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !bits.Has(permissions.ViewChannel) {
		return nil, nil
	}
	return []uuid.UUID{roomUUID}, nil
}

// attachPreviewsAcrossRooms decorates search hits, which unlike every other read
// path may span several guilds and therefore several link_previews_enabled
// settings.
//
// The per-channel setting lookup is memoized within the call, so a page of 50
// hits from three channels costs three lookups (each itself a cached read), not
// fifty.
func (s *Service) attachPreviewsAcrossRooms(ctx context.Context, messages []*Message) {
	if s.previewStore == nil || len(messages) == 0 {
		return
	}
	byRoom := make(map[uuid.UUID][]*Message, 4)
	for _, m := range messages {
		byRoom[m.RoomID] = append(byRoom[m.RoomID], m)
	}
	for roomID, msgs := range byRoom {
		s.attachPreviews(ctx, s.previewsEnabledFor(ctx, roomID), msgs...)
	}
}

// GetEditHistory returns the recorded prior versions of a message for a room
// member. It returns Internal when no edit reader is configured and NotFound
// when the message does not belong to roomID.
func (s *Service) GetEditHistory(ctx context.Context, roomID string, messageID int64) ([]editing.Entry, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}
	roomUUID, err := uuid.Parse(roomID)
	if err != nil {
		return nil, errors.BadRequest("invalid room id")
	}
	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}
	ok, err := s.isMember(ctx, roomUUID, userUUID)
	if err != nil {
		return nil, errors.Internal("membership check failed", err)
	}
	if !ok {
		return nil, errors.Forbidden("not a room member")
	}

	msg, err := s.repo.GetByID(ctx, messageID)
	if err != nil {
		return nil, err
	}
	if msg.RoomID != roomUUID {
		return nil, errors.NotFound("message not found in this room")
	}
	if s.editReader == nil {
		return nil, errors.Internal("edit history not available", nil)
	}
	return s.editReader.ListRoom(ctx, messageID)
}

// requireNotTimedOut refuses a write by a member who is currently timed out in the
// guild owning channelID.
//
// This is the chat half of "mutes are unenforced", and TimeoutUntil is the right
// mechanism for it -- not guild_voice_mutes. See the comment on
// guilds.Repository.IsVoiceMuted for why those two are separate concepts. A timeout
// is granted by MODERATE_MEMBERS and is explicitly "silence this member for a
// while"; it was already stored by TimeoutMember and then never read by anything,
// so a moderator could time a user out and watch them keep posting.
//
// Placement is load-bearing at both call sites: it must run after the permission
// resolution (so a non-member gets the membership answer, not a timeout answer) and
// before slowmode.CheckAndStamp, because CheckAndStamp has a side effect -- a
// rejection after it would silently burn the timed-out user's slow-mode budget and
// then reject them anyway.
func (s *Service) requireNotTimedOut(ctx context.Context, guildID, userID uuid.UUID) error {
	timedOut, err := s.guilds.IsTimedOut(ctx, guildID, userID)
	if err != nil {
		return errors.Internal("failed to check timeout status", err)
	}
	if timedOut {
		return errors.Forbidden("you are timed out in this guild")
	}
	return nil
}

// guildSettingsForChannel resolves the settings of the guild owning channelID.
// Settings moved from per-room to per-guild when rooms became channels, so every
// read needs this extra hop.
//
// The owning guild id is returned alongside the settings because callers that need
// the settings almost always also need the guild for a moderation check, and
// resolving it twice would be two lookups for one answer that cannot disagree.
func (s *Service) guildSettingsForChannel(ctx context.Context, channelID uuid.UUID) (uuid.UUID, guilds.GuildSettings, error) {
	guildID, err := s.channels.GuildIDFor(ctx, channelID)
	if err != nil {
		return uuid.Nil, guilds.GuildSettings{}, errors.Internal("failed to resolve channel guild", err)
	}
	settings, err := s.guilds.GetSettings(ctx, guildID)
	if err != nil {
		return uuid.Nil, guilds.GuildSettings{}, errors.Internal("failed to load guild settings", err)
	}
	return guildID, settings, nil
}
