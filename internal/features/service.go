package features

import (
	"context"
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	dmv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/dm/v1"
	featuresv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/features/v1"
	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/features/gifprovider"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/mentions"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/storage"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// scheduledMaxAttempts is how many delivery attempts a scheduled message gets
	// before it is marked permanently failed.
	scheduledMaxAttempts = 3
	// scheduledStuckTimeout is how long a message may sit in 'processing' before the
	// recovery sweep reclaims it as stuck.
	scheduledStuckTimeout = 2 * time.Minute
)

// BlobStore is the subset of *storage.Storage this package uses, for uploading a
// scheduled message's attachments at schedule time.
type BlobStore interface {
	// Store writes data and returns where it landed.
	Store(ctx context.Context, data []byte, filename, contentType string) (*storage.FileInfo, error)
}

// Service implements the FeaturesService gRPC API and owns the scheduled-message
// delivery loop. gifProvider may be a disabled provider (see SearchGif) and hub
// may be nil, in which case broadcasts are skipped.
//
// The collaborators below the constructor's are installed with setters rather
// than passed in, because several of them (the sender adapter in particular) are
// built after this service in the composition root. They are all nil-checked at
// use, and the scheduled-message path fails CLOSED when the permission checker
// is missing — see authorizeDelivery.
type Service struct {
	featuresv1.UnimplementedFeaturesServiceServer
	repo        *Repository
	hub         *events.Hub
	snowflake   *infra.SnowflakeGenerator
	logger      *zap.Logger
	gifProvider gifprovider.Provider

	perms    perms.Checker
	sender   ScheduledSender
	mentions *mentions.Parser
	blobs    BlobStore
}

// NewService constructs the features Service from its dependencies.
func NewService(repo *Repository, hub *events.Hub, sf *infra.SnowflakeGenerator, logger *zap.Logger, gif gifprovider.Provider) *Service {
	return &Service{repo: repo, hub: hub, snowflake: sf, logger: logger, gifProvider: gif}
}

// SetPermissionChecker installs the permission checker used to authorize
// scheduling and, more importantly, delivery.
//
// Without it the scheduler refuses to deliver room messages at all. That is
// deliberate: the failure this replaces was a scheduled message posting into a
// channel whose author had since lost access, and a delivery loop that silently
// skipped its own authorization because a constructor line was missing would
// reintroduce exactly that.
func (s *Service) SetPermissionChecker(c perms.Checker) { s.perms = c }

// SetScheduledSender installs the adapter that re-enters the live send path.
//
// It must be called before RunScheduler starts, otherwise deliveries racing the
// setter fall back to the degraded path below. See ScheduledSender for why the
// adapter cannot live in this package.
func (s *Service) SetScheduledSender(snd ScheduledSender) { s.sender = snd }

// SetMentionParser installs the mention parser used by the fallback delivery
// path. When a ScheduledSender is installed the parser is unused, because the
// real send path does its own mention resolution.
func (s *Service) SetMentionParser(p *mentions.Parser) { s.mentions = p }

// SetBlobStore installs the store that scheduled attachments are written to at
// schedule time.
func (s *Service) SetBlobStore(b BlobStore) { s.blobs = b }

// ForwardMessages copies each source message into the destination room or channel,
// assigning fresh snowflake IDs and preserving forward attribution unless
// DropAuthor is set. Individual messages that can't be parsed, loaded, or inserted
// are skipped (not fatal); successfully forwarded room messages are broadcast. It
// requires authentication and a destination.
func (s *Service) ForwardMessages(ctx context.Context, req *featuresv1.ForwardMessagesRequest) (*featuresv1.ForwardMessagesResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	if req.DestinationRoomId == "" && req.DestinationChannelId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("destination required"))
	}

	callerUUID, _ := uuid.Parse(userID)
	var forwarded []*commonv1.Message

	for _, msgIDStr := range req.MessageIds {
		msgID, err := strconv.ParseInt(msgIDStr, 10, 64)
		if err != nil {
			continue
		}

		var src *ForwardSource
		var sourceRoomID, sourceChannelID *uuid.UUID

		if req.SourceRoomId != "" {
			rid, _ := uuid.Parse(req.SourceRoomId)
			sourceRoomID = &rid
			src, err = s.repo.GetRoomMessage(ctx, msgID, rid)
		} else if req.SourceChannelId != "" {
			cid, _ := uuid.Parse(req.SourceChannelId)
			sourceChannelID = &cid
			src, err = s.repo.GetDMMessage(ctx, msgID, cid)
		}
		if err != nil || src == nil {
			continue
		}

		authorName := s.repo.GetUserDisplayName(ctx, src.AuthorID)

		newID := s.snowflake.Generate()
		newCreatedAt := s.snowflake.ExtractTimestamp(newID)

		var fwdUserID *uuid.UUID
		var fwdUserName *string
		if !req.DropAuthor {
			fwdUserID = &src.AuthorID
			fwdUserName = &authorName
		}

		if req.DestinationRoomId != "" {
			drid, _ := uuid.Parse(req.DestinationRoomId)
			err = s.repo.InsertForwardedRoomMessage(ctx, newID, drid, callerUUID, src.Content, newCreatedAt,
				fwdUserID, fwdUserName, sourceRoomID, msgID, src.CreatedAt)
		} else {
			dcid, _ := uuid.Parse(req.DestinationChannelId)
			err = s.repo.InsertForwardedDMMessage(ctx, newID, dcid, callerUUID, src.Content, newCreatedAt,
				fwdUserID, fwdUserName, sourceChannelID, msgID, src.CreatedAt)
		}
		if err != nil {
			s.logger.Warn("forward insert failed", zap.Error(err))
			continue
		}

		protoMsg := &commonv1.Message{
			Id: strconv.FormatInt(newID, 10), RoomId: req.DestinationRoomId,
			AuthorId: userID, Content: src.Content, CreatedAt: timestamppb.New(newCreatedAt),
		}
		if !req.DropAuthor {
			protoMsg.ForwardInfo = &commonv1.ForwardInfo{
				OriginalAuthorId: src.AuthorID.String(), OriginalAuthorName: authorName,
				OriginalMessageId: msgIDStr, OriginalTimestamp: timestamppb.New(src.CreatedAt),
			}
			if sourceRoomID != nil {
				protoMsg.ForwardInfo.OriginalRoomId = sourceRoomID.String()
			}
			if sourceChannelID != nil {
				protoMsg.ForwardInfo.OriginalChannelId = sourceChannelID.String()
			}
		}
		forwarded = append(forwarded, protoMsg)

		if req.DestinationRoomId != "" && s.hub != nil {
			s.hub.BroadcastToRoom(req.DestinationRoomId, &streamv1.ServerEvent{
				EventId: uuid.New().String(), CreatedAt: timestamppb.Now(),
				Payload: &streamv1.ServerEvent_MessageCreated{MessageCreated: &streamv1.MessageCreated{Message: protoMsg}},
			})
		}
	}

	return &featuresv1.ForwardMessagesResponse{Messages: forwarded}, nil
}

// SearchGif proxies a GIF search to the configured provider. It returns
// FailedPrecondition when no provider is configured or it is disabled (empty API
// key), BadRequest for an empty query, and Unavailable if the provider call fails.
// limit is clamped to 1..50 (default 20).
func (s *Service) SearchGif(ctx context.Context, req *featuresv1.SearchGifRequest) (*featuresv1.SearchGifResponse, error) {
	if s.gifProvider == nil || !s.gifProvider.Enabled() {
		return nil, status.Error(codes.FailedPrecondition, "gif provider not configured")
	}
	if req.Query == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("query is required"))
	}

	limit := int(req.Limit)
	if limit <= 0 || limit > 50 {
		limit = 20
	}

	page, err := s.gifProvider.Search(ctx, req.Query, limit, req.Offset)
	if err != nil {
		s.logger.Warn("gif search failed", zap.Error(err))
		return nil, status.Error(codes.Unavailable, "gif search failed")
	}

	results := make([]*featuresv1.GifResult, 0, len(page.Results))
	for _, r := range page.Results {
		results = append(results, &featuresv1.GifResult{
			Id: r.ID, Title: r.Title, Url: r.URL, PreviewUrl: r.PreviewURL,
			Width: int32(r.Width), Height: int32(r.Height),
		})
	}
	return &featuresv1.SearchGifResponse{Results: results, NextOffset: page.NextOffset}, nil
}

// MaxScheduledAttachments caps the attachments on one scheduled message. It
// matches chat.MaxAttachmentsPerMessage; the two are separate constants because
// this package cannot import chat (see ScheduledSend), and a scheduled message
// that only fails its attachment limit at delivery time would be a surprise
// hours later.
const MaxScheduledAttachments = 10

// ScheduleMessage persists a message for future delivery. It rejects times less
// than 30 seconds in the future and requires authentication; the returned message
// is 'pending'.
//
// The caller's ability to post is checked here as well as at delivery, so
// scheduling into a channel you cannot post in fails immediately instead of
// silently failing hours later. The delivery-time check is the one that matters
// for correctness — access can be revoked in between — and this one is purely
// for the feedback.
//
// Attachment bytes are uploaded to storage now and only their URLs are stored on
// the row. Keeping the bytes in Postgres until delivery was rejected: a pending
// message would park up to 50MB per attachment in the table.
func (s *Service) ScheduleMessage(ctx context.Context, req *featuresv1.ScheduleMessageRequest) (*commonv1.ScheduledMessage, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Unauthorized("invalid identity"))
	}

	scheduledFor := req.ScheduledFor.AsTime()
	if scheduledFor.Before(time.Now().Add(30 * time.Second)) {
		return nil, errors.ToGRPCError(errors.BadRequest("must be at least 30 seconds in the future"))
	}
	if len(req.Attachments) > MaxScheduledAttachments {
		return nil, errors.ToGRPCError(errors.BadRequest("too many attachments"))
	}

	roomID, channelID := parseOptionalUUIDs(req.RoomId, req.ChannelId)
	if roomID == nil && channelID == nil {
		return nil, errors.ToGRPCError(errors.BadRequest("room_id or channel_id is required"))
	}

	if err := s.authorizeDestination(ctx, roomID, channelID, userUUID); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	var replyToID *int64
	if req.ReplyToId != "" {
		v, parseErr := strconv.ParseInt(req.ReplyToId, 10, 64)
		if parseErr != nil {
			return nil, errors.ToGRPCError(errors.BadRequest("invalid reply_to_id"))
		}
		replyToID = &v
	}

	var stickerID *uuid.UUID
	if req.StickerId != "" {
		v, parseErr := uuid.Parse(req.StickerId)
		if parseErr != nil {
			return nil, errors.ToGRPCError(errors.BadRequest("invalid sticker_id"))
		}
		stickerID = &v
	}

	mentionIDs := make([]uuid.UUID, 0, len(req.MentionUserIds))
	for _, m := range req.MentionUserIds {
		id, parseErr := uuid.Parse(m)
		if parseErr != nil {
			return nil, errors.ToGRPCError(errors.BadRequest("invalid mention_user_ids entry"))
		}
		mentionIDs = append(mentionIDs, id)
	}

	attachments, err := s.uploadScheduledAttachments(ctx, req.Attachments)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	id, createdAt, err := s.repo.InsertScheduledMessage(ctx, ScheduledMessageInput{
		RoomID: roomID, ChannelID: channelID, AuthorID: userUUID,
		Content: req.Content, ReplyToID: replyToID, ScheduledFor: scheduledFor,
		MentionUserIDs: mentionIDs, StickerID: stickerID, Attachments: attachments,
	})
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("failed to schedule", err))
	}

	return &commonv1.ScheduledMessage{
		Id: strconv.FormatInt(id, 10), RoomId: req.RoomId, ChannelId: req.ChannelId,
		AuthorId: userID, Content: req.Content, ReplyToId: req.ReplyToId,
		ScheduledFor: req.ScheduledFor, Status: "pending", CreatedAt: timestamppb.New(createdAt),
	}, nil
}

// uploadScheduledAttachments writes each inline attachment to storage and
// returns the metadata to persist.
func (s *Service) uploadScheduledAttachments(ctx context.Context, in []*featuresv1.ScheduledAttachment) ([]SendAttachment, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if s.blobs == nil {
		return nil, errors.Internal("blob store not configured", nil)
	}
	out := make([]SendAttachment, 0, len(in))
	for _, a := range in {
		info, err := s.blobs.Store(ctx, a.Data, a.Filename, a.ContentType)
		if err != nil {
			return nil, errors.BadRequest("store attachment: " + err.Error())
		}
		out = append(out, SendAttachment{
			URL: info.URL, Filename: info.Filename, ContentType: info.ContentType,
			Size: info.Size, Width: info.Width, Height: info.Height,
		})
	}
	return out, nil
}

// GetScheduledMessages lists the caller's pending scheduled messages, optionally
// scoped to a room or channel. Requires authentication.
func (s *Service) GetScheduledMessages(ctx context.Context, req *featuresv1.GetScheduledMessagesRequest) (*featuresv1.GetScheduledMessagesResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)
	roomID, channelID := parseOptionalUUIDs(req.RoomId, req.ChannelId)

	rows, err := s.repo.ListScheduledMessages(ctx, userUUID, roomID, channelID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("query failed", err))
	}

	var msgs []*commonv1.ScheduledMessage
	for _, row := range rows {
		sm := &commonv1.ScheduledMessage{
			Id: strconv.FormatInt(row.ID, 10), AuthorId: userID, Content: row.Content,
			ScheduledFor: timestamppb.New(row.ScheduledFor), Status: row.Status, CreatedAt: timestamppb.New(row.CreatedAt),
		}
		if row.RoomID != nil {
			sm.RoomId = row.RoomID.String()
		}
		if row.ChannelID != nil {
			sm.ChannelId = row.ChannelID.String()
		}
		if row.ReplyToID != nil {
			sm.ReplyToId = strconv.FormatInt(*row.ReplyToID, 10)
		}
		msgs = append(msgs, sm)
	}
	return &featuresv1.GetScheduledMessagesResponse{Messages: msgs}, nil
}

// EditScheduledMessage updates the content and time of the caller's pending
// scheduled message. Requires authentication; the update silently affects nothing
// if the message is not pending or not owned by the caller.
func (s *Service) EditScheduledMessage(ctx context.Context, req *featuresv1.EditScheduledMessageRequest) (*commonv1.ScheduledMessage, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	id, _ := strconv.ParseInt(req.Id, 10, 64)
	if err := s.repo.UpdateScheduledMessage(ctx, id, userID, req.Content, req.ScheduledFor.AsTime()); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("update failed", err))
	}
	return &commonv1.ScheduledMessage{Id: req.Id, Content: req.Content, ScheduledFor: req.ScheduledFor, Status: "pending"}, nil
}

// CancelScheduledMessage cancels the caller's pending scheduled message. Requires
// authentication; a no-op if not pending or not owned by the caller.
func (s *Service) CancelScheduledMessage(ctx context.Context, req *featuresv1.CancelScheduledMessageRequest) (*emptypb.Empty, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	id, _ := strconv.ParseInt(req.Id, 10, 64)
	if err := s.repo.CancelScheduledMessage(ctx, id, userID); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("cancel failed", err))
	}
	return &emptypb.Empty{}, nil
}

// SaveBookmark creates or updates the caller's bookmark on a message (note, tags,
// and the stored snapshot overwrite on repeat). Requires authentication.
//
// The message's room or DM channel is resolved server-side along with an access
// check; it is deliberately not taken from the request. Returns NotFound both for
// a message that does not exist and for one the caller cannot see, so the response
// does not reveal which.
func (s *Service) SaveBookmark(ctx context.Context, req *featuresv1.SaveBookmarkRequest) (*commonv1.Bookmark, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Unauthorized("invalid identity"))
	}
	msgID, err := strconv.ParseInt(req.MessageId, 10, 64)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid message_id"))
	}

	snap, err := s.repo.LoadMessageForBookmark(ctx, userUUID, msgID)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, errors.ToGRPCError(errors.NotFound("message not found"))
		}
		return nil, errors.ToGRPCError(errors.Internal("bookmark failed", err))
	}

	bmID, createdAt, err := s.repo.UpsertBookmark(ctx, userUUID, msgID, snap, req.Note, req.Tags)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("bookmark failed", err))
	}

	bm := &commonv1.Bookmark{
		Id: bmID.String(), MessageId: req.MessageId,
		Note: req.Note, Tags: req.Tags,
		CreatedAt:       timestamppb.New(createdAt),
		MessageSnapshot: snapshotToProto(msgID, snap),
	}
	if snap.RoomID != nil {
		bm.RoomId = snap.RoomID.String()
	}
	if snap.ChannelID != nil {
		bm.ChannelId = snap.ChannelID.String()
	}
	return bm, nil
}

// snapshotToProto renders a freshly-taken snapshot as the message the caller saved.
// commonv1.Message carries no channel_id, so for a DM the location is conveyed by
// the enclosing Bookmark's channel_id rather than repeated here.
func snapshotToProto(messageID int64, snap BookmarkSnapshot) *commonv1.Message {
	msg := &commonv1.Message{
		Id:        strconv.FormatInt(messageID, 10),
		AuthorId:  snap.AuthorID.String(),
		Content:   snap.Content,
		CreatedAt: timestamppb.New(snap.CreatedAt),
	}
	if snap.RoomID != nil {
		msg.RoomId = snap.RoomID.String()
	}
	return msg
}

// encodeBookmarkCursor packs a keyset position as base64 of "<unix_micros>:<uuid>".
func encodeBookmarkCursor(ts time.Time, id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(strconv.FormatInt(ts.UnixMicro(), 10) + ":" + id.String()))
}

// decodeBookmarkCursor reverses encodeBookmarkCursor. A malformed cursor yields
// (nil, nil) so paging restarts from the top rather than erroring.
func decodeBookmarkCursor(cursor string) (*time.Time, *uuid.UUID) {
	if cursor == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, nil
	}
	micros, idStr, ok := strings.Cut(string(raw), ":")
	if !ok {
		return nil, nil
	}
	us, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return nil, nil
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return nil, nil
	}
	ts := time.UnixMicro(us).UTC()
	return &ts, &id
}

// UnsaveBookmark removes the caller's bookmark on a message. Requires
// authentication; a no-op if none exists.
func (s *Service) UnsaveBookmark(ctx context.Context, req *featuresv1.UnsaveBookmarkRequest) (*emptypb.Empty, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)
	msgID, _ := strconv.ParseInt(req.MessageId, 10, 64)
	if err := s.repo.DeleteBookmark(ctx, userUUID, msgID); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("delete failed", err))
	}
	return &emptypb.Empty{}, nil
}

// GetBookmarks returns the caller's bookmarks newest-first, optionally filtered by
// tag and by a full-text query over the snapshot and note, with limit clamped to
// 1..100 (default 50). It over-fetches by one to compute HasMore, and returns a
// keyset cursor for the next page. Requires authentication.
func (s *Service) GetBookmarks(ctx context.Context, req *featuresv1.GetBookmarksRequest) (*featuresv1.GetBookmarksResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Unauthorized("invalid identity"))
	}
	limit := int(req.Limit)
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	cursorTS, cursorID := decodeBookmarkCursor(req.Cursor)
	rows, err := s.repo.ListBookmarks(ctx, userUUID, BookmarkFilter{
		Tags:     req.Tags,
		Query:    req.SearchQuery,
		CursorTS: cursorTS,
		CursorID: cursorID,
		Limit:    limit + 1,
	})
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("query failed", err))
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}

	bookmarks := make([]*commonv1.Bookmark, 0, len(rows))
	for _, row := range rows {
		bm := &commonv1.Bookmark{
			Id: row.ID.String(), MessageId: strconv.FormatInt(row.MessageID, 10),
			Note: row.Note, Tags: row.Tags, CreatedAt: timestamppb.New(row.CreatedAt),
			SourceDeleted: row.SourceDeleted,
			MessageSnapshot: &commonv1.Message{
				Id:      strconv.FormatInt(row.MessageID, 10),
				Content: row.SnapshotContent,
			},
		}
		if row.SnapshotAuthorID != nil {
			bm.MessageSnapshot.AuthorId = row.SnapshotAuthorID.String()
		}
		if row.SnapshotCreatedAt != nil {
			bm.MessageSnapshot.CreatedAt = timestamppb.New(*row.SnapshotCreatedAt)
		}
		if row.RoomID != nil {
			bm.RoomId = row.RoomID.String()
			bm.MessageSnapshot.RoomId = row.RoomID.String()
		}
		if row.ChannelID != nil {
			bm.ChannelId = row.ChannelID.String()
		}
		bookmarks = append(bookmarks, bm)
	}

	resp := &featuresv1.GetBookmarksResponse{Bookmarks: bookmarks, HasMore: hasMore}
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		resp.NextCursor = encodeBookmarkCursor(last.CreatedAt, last.ID)
	}
	return resp, nil
}

// GetEditHistory returns a message's prior versions, newest first. Requires
// authentication.
func (s *Service) GetEditHistory(ctx context.Context, req *featuresv1.GetEditHistoryRequest) (*featuresv1.GetEditHistoryResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	msgID, _ := strconv.ParseInt(req.MessageId, 10, 64)

	rows, err := s.repo.ListEditHistory(ctx, msgID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("query failed", err))
	}

	var entries []*commonv1.EditHistoryEntry
	for _, row := range rows {
		entries = append(entries, &commonv1.EditHistoryEntry{
			Id: row.ID.String(), PreviousContent: row.PreviousContent,
			EditedAt: timestamppb.New(row.EditedAt), Version: int32(row.Version),
		})
	}
	return &featuresv1.GetEditHistoryResponse{Entries: entries}, nil
}

// CreatePoll atomically creates a poll and its carrier message in one transaction:
// it inserts the room/DM message, the poll header, and each option, then commits.
// Options must number 2..10. A CloseAfterSeconds>0 sets an auto-close time. On
// success the carrier message is broadcast to the room. Requires authentication.
//
// Note: this is the base implementation; the Aggregator overrides CreatePoll to
// delegate to the newer polls service.
func (s *Service) CreatePoll(ctx context.Context, req *featuresv1.CreatePollRequest) (*featuresv1.CreatePollResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	if len(req.Options) < 2 || len(req.Options) > 10 {
		return nil, errors.ToGRPCError(errors.BadRequest("2-10 options required"))
	}

	userUUID, _ := uuid.Parse(userID)
	roomID, channelID := parseOptionalUUIDs(req.RoomId, req.ChannelId)
	msgID := s.snowflake.Generate()
	msgCreatedAt := s.snowflake.ExtractTimestamp(msgID)
	pollID := uuid.New()

	var closeDate *time.Time
	if req.CloseAfterSeconds > 0 {
		t := time.Now().Add(time.Duration(req.CloseAfterSeconds) * time.Second)
		closeDate = &t
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("tx begin failed", err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	content := fmt.Sprintf("📊 %s", req.Question)
	if roomID != nil {
		err = s.repo.InsertRoomMessageTx(ctx, tx, msgID, *roomID, userUUID, content, msgCreatedAt)
	} else if channelID != nil {
		err = s.repo.InsertDMMessageTx(ctx, tx, msgID, *channelID, userUUID, content, msgCreatedAt)
	}
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("message insert failed", err))
	}

	err = s.repo.InsertPollTx(ctx, tx, pollID, msgID, roomID, channelID, userUUID,
		req.Question, int(req.PollType), req.IsAnonymous, req.AllowsMultiple,
		int(req.CorrectOption), req.Explanation, closeDate)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("poll insert failed", err))
	}

	for i, optText := range req.Options {
		if err = s.repo.InsertPollOptionTx(ctx, tx, pollID, i, optText); err != nil {
			return nil, errors.ToGRPCError(errors.Internal("option insert failed", err))
		}
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("commit failed", err))
	}

	protoOpts := make([]*commonv1.PollOption, len(req.Options))
	for i, t := range req.Options {
		protoOpts[i] = &commonv1.PollOption{OptionId: int32(i), Text: t}
	}

	protoMsg := &commonv1.Message{
		Id: strconv.FormatInt(msgID, 10), AuthorId: userID, Content: content,
		CreatedAt: timestamppb.New(msgCreatedAt),
		Poll: &commonv1.Poll{
			Id: pollID.String(), Question: req.Question, Options: protoOpts,
			PollType: req.PollType, IsAnonymous: req.IsAnonymous, AllowsMultiple: req.AllowsMultiple,
			CorrectOption: req.CorrectOption, Explanation: req.Explanation,
		},
	}
	if roomID != nil {
		protoMsg.RoomId = roomID.String()
	}
	if closeDate != nil {
		protoMsg.Poll.CloseDate = timestamppb.New(*closeDate)
	}

	if roomID != nil && s.hub != nil {
		s.hub.BroadcastToRoom(roomID.String(), &streamv1.ServerEvent{
			EventId: uuid.New().String(), CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageCreated{MessageCreated: &streamv1.MessageCreated{Message: protoMsg}},
		})
	}

	return &featuresv1.CreatePollResponse{Message: protoMsg}, nil
}

// VotePoll records the caller's vote(s) in a transaction, replacing prior votes
// first on single-choice polls, then recalculates tallies and returns the updated
// poll. Rejects votes on a closed poll (BadRequest) or a missing poll (NotFound).
// Requires authentication.
func (s *Service) VotePoll(ctx context.Context, req *featuresv1.VotePollRequest) (*featuresv1.VotePollResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)
	pollUUID, _ := uuid.Parse(req.PollId)

	isClosed, allowsMultiple, err := s.repo.GetPollFlags(ctx, pollUUID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.NotFound("poll not found"))
	}
	if isClosed {
		return nil, errors.ToGRPCError(errors.BadRequest("poll is closed"))
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("tx failed", err))
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if !allowsMultiple {
		_ = s.repo.DeleteUserPollVotes(ctx, tx, pollUUID, userUUID)
	}

	for _, optID := range req.OptionIds {
		if err := s.repo.InsertPollVoteTx(ctx, tx, pollUUID, userUUID, optID); err != nil {
			return nil, errors.ToGRPCError(errors.Internal("vote failed", err))
		}
	}

	if err := s.repo.RecalcPollCountsTx(ctx, tx, pollUUID); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("recount failed", err))
	}

	if err = tx.Commit(ctx); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("commit failed", err))
	}

	poll := s.loadProtoPoll(ctx, pollUUID, userUUID)
	return &featuresv1.VotePollResponse{Poll: poll}, nil
}

// ClosePoll closes a poll; the repository enforces that only the creator can close
// it, so a non-creator call is a silent no-op. Requires authentication.
func (s *Service) ClosePoll(ctx context.Context, req *featuresv1.ClosePollRequest) (*emptypb.Empty, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	pollUUID, _ := uuid.Parse(req.PollId)
	if err := s.repo.ClosePoll(ctx, pollUUID, userID); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("close failed", err))
	}
	return &emptypb.Empty{}, nil
}

// SaveDraft saves or replaces the caller's draft for a room/channel. Requires
// authentication.
func (s *Service) SaveDraft(ctx context.Context, req *featuresv1.SaveDraftRequest) (*commonv1.Draft, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)
	roomID, channelID := parseOptionalUUIDs(req.RoomId, req.ChannelId)

	var replyToID *int64
	if req.ReplyToMessageId != "" {
		v, _ := strconv.ParseInt(req.ReplyToMessageId, 10, 64)
		replyToID = &v
	}

	if err := s.repo.UpsertDraft(ctx, userUUID, roomID, channelID, req.Content, replyToID); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("save draft failed", err))
	}
	return &commonv1.Draft{
		RoomId: req.RoomId, ChannelId: req.ChannelId,
		Content: req.Content, ReplyToMessageId: req.ReplyToMessageId,
		UpdatedAt: timestamppb.Now(),
	}, nil
}

// GetDrafts returns the caller's non-empty drafts, newest-updated first. Requires
// authentication.
func (s *Service) GetDrafts(ctx context.Context, req *featuresv1.GetDraftsRequest) (*featuresv1.GetDraftsResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)

	rows, err := s.repo.ListDrafts(ctx, userUUID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("query failed", err))
	}

	var drafts []*commonv1.Draft
	for _, row := range rows {
		d := &commonv1.Draft{Content: row.Content, UpdatedAt: timestamppb.New(row.UpdatedAt)}
		if row.RoomID != nil {
			d.RoomId = row.RoomID.String()
		}
		if row.ChannelID != nil {
			d.ChannelId = row.ChannelID.String()
		}
		if row.ReplyToID != nil {
			d.ReplyToMessageId = strconv.FormatInt(*row.ReplyToID, 10)
		}
		drafts = append(drafts, d)
	}
	return &featuresv1.GetDraftsResponse{Drafts: drafts}, nil
}

// ClearDraft deletes the caller's draft for a room/channel. Requires
// authentication; a no-op if none exists.
func (s *Service) ClearDraft(ctx context.Context, req *featuresv1.ClearDraftRequest) (*emptypb.Empty, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)
	roomID, channelID := parseOptionalUUIDs(req.RoomId, req.ChannelId)
	if err := s.repo.DeleteDraft(ctx, userUUID, roomID, channelID); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("clear failed", err))
	}
	return &emptypb.Empty{}, nil
}

// SetNotificationOverride saves the caller's notification override for a
// room/channel. A MuteDurationSeconds>0 sets mute_until to that far in the future.
// Requires authentication.
func (s *Service) SetNotificationOverride(ctx context.Context, req *featuresv1.SetNotificationOverrideRequest) (*emptypb.Empty, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)
	roomID, channelID := parseOptionalUUIDs(req.RoomId, req.ChannelId)

	var muteUntil *time.Time
	if req.MuteDurationSeconds > 0 {
		t := time.Now().Add(time.Duration(req.MuteDurationSeconds) * time.Second)
		muteUntil = &t
	}

	if err := s.repo.UpsertNotificationOverride(ctx, userUUID, roomID, channelID, req.OverrideLevel, muteUntil, req.SuppressEveryone); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("save override failed", err))
	}
	return &emptypb.Empty{}, nil
}

// GetNotificationOverrides returns all of the caller's notification overrides.
// Requires authentication.
func (s *Service) GetNotificationOverrides(ctx context.Context, req *featuresv1.GetNotificationOverridesRequest) (*featuresv1.GetNotificationOverridesResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)

	rows, err := s.repo.ListNotificationOverrides(ctx, userUUID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("query failed", err))
	}

	var overrides []*commonv1.NotificationOverride
	for _, row := range rows {
		o := &commonv1.NotificationOverride{OverrideLevel: row.OverrideLevel, SuppressEveryone: row.SuppressEveryone}
		if row.RoomID != nil {
			o.RoomId = row.RoomID.String()
		}
		if row.ChannelID != nil {
			o.ChannelId = row.ChannelID.String()
		}
		if row.MuteUntil != nil {
			o.MuteUntil = timestamppb.New(*row.MuteUntil)
		}
		overrides = append(overrides, o)
	}
	return &featuresv1.GetNotificationOverridesResponse{Overrides: overrides}, nil
}

// GetChannelMedia lists media attachments for a room or channel, optionally filtered
// by MediaType, with limit clamped to 1..100 (default 50) and one-extra over-fetch
// for HasMore pagination. The proto media_type is re-derived from each content type.
// Requires authentication.
func (s *Service) GetChannelMedia(ctx context.Context, req *featuresv1.GetChannelMediaRequest) (*featuresv1.GetChannelMediaResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}

	limit := int(req.Limit)
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	roomID, channelID := parseOptionalUUIDs(req.RoomId, req.ChannelId)
	rows, err := s.repo.ListChannelMedia(ctx, roomID, channelID, int(req.MediaType), limit+1)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("query failed", err))
	}

	var items []*commonv1.MediaItem
	for _, row := range rows {
		mt := int32(3)
		if len(row.ContentType) >= 6 && row.ContentType[:6] == "image/" {
			mt = 1
		} else if len(row.ContentType) >= 6 && row.ContentType[:6] == "video/" {
			mt = 2
		}
		item := &commonv1.MediaItem{
			MessageId: strconv.FormatInt(row.MessageID, 10), MediaType: mt,
			FileUrl: row.URL, MimeType: row.ContentType, CreatedAt: timestamppb.New(row.CreatedAt),
		}
		if row.Width != nil {
			item.Width = int32(*row.Width)
		}
		if row.Height != nil {
			item.Height = int32(*row.Height)
		}
		items = append(items, item)
	}

	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	return &featuresv1.GetChannelMediaResponse{Items: items, HasMore: hasMore}, nil
}

// SetSlowMode sets a room's slow-mode interval. Requires authentication. Note: the
// Aggregator overrides this to delegate to the slow-mode service.
func (s *Service) SetSlowMode(ctx context.Context, req *featuresv1.SetSlowModeRequest) (*emptypb.Empty, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	roomUUID, _ := uuid.Parse(req.RoomId)
	if err := s.repo.SetSlowMode(ctx, roomUUID, req.IntervalSeconds); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("update failed", err))
	}
	return &emptypb.Empty{}, nil
}

// SuppressLinkPreview hides a specific link preview on a message (by url hash).
// Requires authentication.
func (s *Service) SuppressLinkPreview(ctx context.Context, req *featuresv1.SuppressLinkPreviewRequest) (*emptypb.Empty, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	msgID, _ := strconv.ParseInt(req.MessageId, 10, 64)
	if err := s.repo.SuppressLinkPreview(ctx, msgID, req.UrlHash); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("suppress failed", err))
	}
	return &emptypb.Empty{}, nil
}

// GetStickerPacks returns the caller's sticker packs, each with its stickers
// loaded; a pack whose stickers fail to load is skipped. Requires authentication.
func (s *Service) GetStickerPacks(ctx context.Context, req *featuresv1.GetStickerPacksRequest) (*featuresv1.GetStickerPacksResponse, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.ToGRPCError(errors.Unauthorized("not authenticated"))
	}
	userUUID, _ := uuid.Parse(userID)

	packRows, err := s.repo.ListUserStickerPacks(ctx, userUUID)
	if err != nil {
		return nil, errors.ToGRPCError(errors.Internal("query failed", err))
	}

	var packs []*commonv1.StickerPack
	for _, p := range packRows {
		stickerRows, err := s.repo.ListStickersForPack(ctx, p.ID)
		if err != nil {
			continue
		}
		var stickers []*commonv1.Sticker
		for _, sr := range stickerRows {
			stickers = append(stickers, &commonv1.Sticker{
				Id: sr.ID.String(), PackId: sr.PackID.String(), Name: sr.Name, Tags: sr.Tags,
				FormatType: int32(sr.FormatType), FileUrl: sr.FileURL, Width: int32(sr.Width), Height: int32(sr.Height),
			})
		}
		packs = append(packs, &commonv1.StickerPack{
			Id: p.ID.String(), Name: p.Name, Description: p.Description,
			CreatorId: p.CreatorID.String(), Stickers: stickers,
		})
	}
	return &featuresv1.GetStickerPacksResponse{Packs: packs}, nil
}

// RunScheduler is the long-running delivery loop; it blocks until ctx is cancelled.
// Every 5s it delivers due scheduled messages and closes expired polls; every
// minute it recovers messages stuck in 'processing' (see scheduledStuckTimeout).
// Run it once per process (in a goroutine).
func (s *Service) RunScheduler(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	recoverTicker := time.NewTicker(time.Minute)
	defer recoverTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-recoverTicker.C:
			if n, err := s.repo.RecoverStuckScheduledMessages(ctx, scheduledStuckTimeout); err != nil {
				s.logger.Warn("recover stuck scheduled messages failed", zap.Error(err))
			} else if n > 0 {
				s.logger.Info("recovered stuck scheduled messages", zap.Int64("count", n))
			}
		case <-ticker.C:
			s.processScheduledMessages(ctx)
			if err := s.repo.CloseExpiredPolls(ctx); err != nil {
				s.logger.Warn("close expired polls failed", zap.Error(err))
			}
		}
	}
}

// processScheduledMessages claims and delivers up to 10 due messages per tick,
// draining in batches so one slow tick doesn't monopolize the loop. It stops early
// when nothing is due or a claim errors.
func (s *Service) processScheduledMessages(ctx context.Context) {
	for i := 0; i < 10; i++ {
		row, err := s.repo.ClaimNextScheduledMessage(ctx)
		if err != nil {
			s.logger.Warn("claim scheduled message failed", zap.Error(err))
			return
		}
		if row == nil {
			return
		}
		s.deliverScheduledMessage(ctx, row)
	}
}

// deliverScheduledMessage delivers one claimed message.
//
// The order is: reserve the final snowflake (idempotently, via
// GetOrSetScheduledMessageID, so a crash between insert and MarkScheduledSent
// cannot duplicate the post), re-authorize the author against the destination as
// it is NOW, then either hand the message to the live send path or, if no sender
// is wired, insert it here.
//
// The re-authorization is the whole point of this function's shape. It used to
// insert straight into `messages` with no check at all, which meant a message
// scheduled while the author could post landed in the channel even if they had
// since been denied SEND_MESSAGES, been removed from the guild, or been blocked
// by the other party in a DM.
//
// Failures are recorded via MarkScheduledFailed. A permission, argument or
// not-found failure is permanent — retrying cannot make a revoked permission
// come back, and three retries of a doomed message is three log lines of noise.
// Everything else is retried up to scheduledMaxAttempts.
func (s *Service) deliverScheduledMessage(ctx context.Context, row *ScheduledMessageRow) {
	provisionalID := s.snowflake.Generate()
	msgID, err := s.repo.GetOrSetScheduledMessageID(ctx, row.ID, provisionalID)
	if err != nil {
		s.failDelivery(ctx, row, "id allocation failed: "+err.Error(), true)
		return
	}

	if err := s.authorizeDelivery(ctx, row); err != nil {
		s.logger.Info("scheduled message refused at delivery",
			zap.Int64("id", row.ID), zap.String("author", row.AuthorID.String()), zap.Error(err))
		s.failDelivery(ctx, row, err.Error(), !isPermanent(err))
		return
	}

	if s.sender != nil {
		s.deliverViaSender(ctx, row, msgID)
		return
	}
	s.deliverDirect(ctx, row, msgID)
}

// authorizeDestination reports whether authorID may post into a room or DM
// channel right now. It is shared by ScheduleMessage and by delivery so the two
// can never disagree about what "may post here" means.
//
// It fails closed on a missing permission checker: an unwired checker is a
// composition-root bug, and answering "allowed" would turn it into an
// authorization bypass that looks perfectly healthy from the outside.
func (s *Service) authorizeDestination(ctx context.Context, roomID, channelID *uuid.UUID, authorID uuid.UUID) error {
	switch {
	case roomID != nil:
		if s.perms == nil {
			return errors.Internal("permission checker not configured", nil)
		}
		// One resolution covers both questions: the resolver already clears
		// SEND_MESSAGES when VIEW_CHANNEL is missing, so this also answers
		// "cannot post in a channel you can no longer see", and a non-member
		// resolves to no bits at all.
		bits, err := s.perms.Channel(ctx, *roomID, authorID)
		if err != nil {
			return err
		}
		if !bits.Has(permissions.SendMessages) {
			return errors.Forbidden("missing permission: SEND_MESSAGES")
		}
		return nil

	case channelID != nil:
		ok, err := s.repo.CanAuthorPostDM(ctx, *channelID, authorID)
		if err != nil {
			return errors.Internal("dm authorization failed", err)
		}
		if !ok {
			return errors.Forbidden("no longer able to post in this conversation")
		}
		return nil

	default:
		return errors.BadRequest("no destination")
	}
}

// authorizeDelivery re-runs the destination check for a claimed row.
func (s *Service) authorizeDelivery(ctx context.Context, row *ScheduledMessageRow) error {
	return s.authorizeDestination(ctx, row.RoomID, row.ChannelID, row.AuthorID)
}

// deliverViaSender hands the message to the live send path.
func (s *Service) deliverViaSender(ctx context.Context, row *ScheduledMessageRow, msgID int64) {
	send := ScheduledSend{
		MessageID: msgID, ActorID: row.AuthorID, Content: row.Content,
		ReplyToID: row.ReplyToID, MentionIDs: row.MentionUserIDs,
		Attachments: row.Attachments, StickerID: row.StickerID,
	}

	var err error
	if row.RoomID != nil {
		send.RoomID = *row.RoomID
		err = s.sender.SendScheduledRoomMessage(ctx, send)
	} else {
		send.ChannelID = *row.ChannelID
		err = s.sender.SendScheduledDirectMessage(ctx, send)
	}
	if err != nil {
		s.failDelivery(ctx, row, err.Error(), !isPermanent(err))
		return
	}
	s.markSent(ctx, row)
}

// deliverDirect is the degraded delivery path used when no ScheduledSender is
// wired: it writes the message, its attachments and its mentions itself, then
// broadcasts.
//
// It exists so a composition root that has not yet wired the sender still
// delivers rather than silently stalling, and it is reached only after
// authorizeDelivery has passed — so the security property holds either way. It
// is NOT full parity: the guild word filter and the push-notification decision
// live in the chat service and are skipped here. Prefer wiring the sender.
func (s *Service) deliverDirect(ctx context.Context, row *ScheduledMessageRow, msgID int64) {
	createdAt := s.snowflake.ExtractTimestamp(msgID)
	scope := "dm"
	if row.RoomID != nil {
		scope = "room"
	}

	var err error
	if row.RoomID != nil {
		err = s.repo.InsertRoomMessage(ctx, msgID, *row.RoomID, row.AuthorID, row.Content, createdAt, row.ReplyToID, row.StickerID)
	} else {
		err = s.repo.InsertDMMessage(ctx, msgID, *row.ChannelID, row.AuthorID, row.Content, createdAt, row.ReplyToID, row.StickerID)
	}
	if err != nil {
		s.failDelivery(ctx, row, err.Error(), true)
		return
	}

	if err := s.repo.InsertMessageAttachments(ctx, msgID, scope, row.Attachments); err != nil {
		s.failDelivery(ctx, row, err.Error(), true)
		return
	}

	mentioned := s.storeScheduledMentions(ctx, row, msgID)

	s.markSent(ctx, row)
	s.broadcastScheduled(ctx, row, msgID, createdAt, mentioned)
}

// storeScheduledMentions resolves and persists the delivered message's mentions,
// returning the users mentioned.
//
// Room messages resolve @handles, roles and @everyone/@here against the author's
// permissions in the destination channel, exactly as a live send does; DMs pass
// uuid.Nil as the scope, which is how the parser is told to drop role and broad
// mentions. A parse failure is logged and the message still delivers: losing a
// scheduled message because one handle would not resolve is worse than losing
// its pings.
func (s *Service) storeScheduledMentions(ctx context.Context, row *ScheduledMessageRow, msgID int64) []uuid.UUID {
	if s.mentions == nil {
		return row.MentionUserIDs
	}

	scope := mentions.Scope{}
	if row.RoomID != nil {
		scope.ChannelID = *row.RoomID
		if s.perms != nil {
			if bits, err := s.perms.Channel(ctx, *row.RoomID, row.AuthorID); err == nil {
				scope.AuthorPerms = bits
			}
		}
	}

	res, err := s.mentions.ParseMentions(ctx, scope, row.Content, row.MentionUserIDs)
	if err != nil {
		s.logger.Warn("scheduled mention parse failed", zap.Int64("id", row.ID), zap.Error(err))
		return row.MentionUserIDs
	}
	if !res.Empty() {
		if err := s.mentions.Store(ctx, msgID, res); err != nil {
			s.logger.Warn("scheduled mention store failed", zap.Int64("id", row.ID), zap.Error(err))
		}
	}
	return res.Users
}

// broadcastScheduled announces a directly-delivered message.
//
// The DM branch is not symmetry for its own sake: before this, a scheduled DM
// was inserted into dm_messages and then never announced to anybody, because the
// broadcast was guarded on RoomID != nil. The recipient saw the message only on
// their next full channel fetch.
func (s *Service) broadcastScheduled(ctx context.Context, row *ScheduledMessageRow, msgID int64, createdAt time.Time, mentioned []uuid.UUID) {
	if s.hub == nil {
		return
	}
	idStr := strconv.FormatInt(msgID, 10)

	if row.RoomID != nil {
		msg := &commonv1.Message{
			Id: idStr, RoomId: row.RoomID.String(),
			AuthorId: row.AuthorID.String(), Content: row.Content,
			CreatedAt:   timestamppb.New(createdAt),
			Mentions:    uuidsToStrings(mentioned),
			Attachments: attachmentsToProto(row.Attachments),
		}
		if row.ReplyToID != nil {
			msg.ReplyToId = strconv.FormatInt(*row.ReplyToID, 10)
		}
		s.hub.BroadcastToRoom(row.RoomID.String(), &streamv1.ServerEvent{
			EventId: uuid.New().String(), CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_MessageCreated{
				MessageCreated: &streamv1.MessageCreated{Message: msg},
			},
		})
		return
	}

	participants, err := s.repo.DMParticipants(ctx, *row.ChannelID)
	if err != nil {
		s.logger.Warn("scheduled dm participants lookup failed", zap.Int64("id", row.ID), zap.Error(err))
		return
	}
	dmMsg := &dmv1.DMMessage{
		Id: idStr, ChannelId: row.ChannelID.String(),
		AuthorId: row.AuthorID.String(), Content: row.Content,
		CreatedAt: timestamppb.New(createdAt),
		Mentions:  uuidsToStrings(mentioned),
	}
	if row.ReplyToID != nil {
		dmMsg.ReplyToId = strconv.FormatInt(*row.ReplyToID, 10)
	}
	event := &streamv1.ServerEvent{
		EventId: uuid.New().String(), CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_DmMessageCreated{
			DmMessageCreated: &streamv1.DMMessageCreated{
				ChannelId: row.ChannelID.String(), Message: dmMsg,
			},
		},
	}
	for _, p := range participants {
		s.hub.BroadcastToUser(p.String(), event)
	}
}

// markSent completes a delivery, logging (not returning) a failure to record it:
// the message is already posted, and the recovery sweep will reclaim the row.
func (s *Service) markSent(ctx context.Context, row *ScheduledMessageRow) {
	if err := s.repo.MarkScheduledSent(ctx, row.ID); err != nil {
		s.logger.Error("mark scheduled sent errored", zap.Int64("id", row.ID), zap.Error(err))
	}
}

// failDelivery records a delivery failure with the given retry semantics.
func (s *Service) failDelivery(ctx context.Context, row *ScheduledMessageRow, reason string, retry bool) {
	if err := s.repo.MarkScheduledFailed(ctx, row.ID, reason, retry, scheduledMaxAttempts); err != nil {
		s.logger.Error("mark scheduled failed errored", zap.Int64("id", row.ID), zap.Error(err))
	}
}

// isPermanent reports whether a delivery error can never succeed on a retry.
//
// Permission, argument and not-found failures are terminal: a revoked
// SEND_MESSAGES does not come back within three retries at five-second
// intervals, and a deleted channel never does.
func isPermanent(err error) bool {
	return errors.IsForbidden(err) || errors.IsBadRequest(err) || errors.IsNotFound(err)
}

// uuidsToStrings renders an id list for the wire.
func uuidsToStrings(ids []uuid.UUID) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

// attachmentsToProto renders stored attachment metadata on the wire.
func attachmentsToProto(atts []SendAttachment) []*commonv1.MessageAttachment {
	if len(atts) == 0 {
		return nil
	}
	out := make([]*commonv1.MessageAttachment, len(atts))
	for i, a := range atts {
		out[i] = &commonv1.MessageAttachment{
			Url: a.URL, Filename: a.Filename, ContentType: a.ContentType,
			Size: a.Size, Width: int32(a.Width), Height: int32(a.Height),
		}
	}
	return out
}

// loadProtoPoll loads a poll and converts it to its proto form, including the
// user's own votes; it returns nil if the poll can't be loaded.
func (s *Service) loadProtoPoll(ctx context.Context, pollID, userID uuid.UUID) *commonv1.Poll {
	pollRow, options, myVotes, err := s.repo.LoadPoll(ctx, pollID, userID)
	if err != nil {
		return nil
	}

	protoOpts := make([]*commonv1.PollOption, len(options))
	for i, o := range options {
		protoOpts[i] = &commonv1.PollOption{OptionId: int32(o.OptionID), Text: o.Text, VoteCount: int32(o.VoteCount)}
	}

	myVoteStrs := make([]string, len(myVotes))
	for i, v := range myVotes {
		myVoteStrs[i] = strconv.Itoa(v)
	}

	poll := &commonv1.Poll{
		Id: pollID.String(), Question: pollRow.Question, Options: protoOpts,
		PollType: int32(pollRow.PollType), IsAnonymous: pollRow.IsAnonymous, AllowsMultiple: pollRow.AllowsMultiple,
		IsClosed: pollRow.IsClosed, TotalVoters: int32(pollRow.TotalVoters), MyVotes: myVoteStrs,
	}
	if pollRow.CorrectOption != nil {
		poll.CorrectOption = int32(*pollRow.CorrectOption)
	}
	if pollRow.Explanation != nil {
		poll.Explanation = *pollRow.Explanation
	}
	if pollRow.CloseDate != nil {
		poll.CloseDate = timestamppb.New(*pollRow.CloseDate)
	}
	return poll
}

// parseOptionalUUIDs parses room/channel ID strings into pointers, returning nil
// for an empty string; parse errors are ignored (yielding a pointer to the zero
// UUID), matching the callers' best-effort handling.
func parseOptionalUUIDs(roomIDStr, channelIDStr string) (*uuid.UUID, *uuid.UUID) {
	var roomID, channelID *uuid.UUID
	if roomIDStr != "" {
		r, _ := uuid.Parse(roomIDStr)
		roomID = &r
	}
	if channelIDStr != "" {
		c, _ := uuid.Parse(channelIDStr)
		channelID = &c
	}
	return roomID, channelID
}
