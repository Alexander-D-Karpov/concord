package emoji

import (
	"context"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	featuresv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/features/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Handler translates the custom-emoji FeaturesService RPCs between proto and
// domain types. It holds no logic of its own; every decision is the Service's.
//
// It is a separate type rather than methods on Service because internal/features
// composes it into one gRPC surface (see features.Aggregator) — the same split
// polls and slow mode skipped and A8 asks for.
type Handler struct {
	svc *Service
}

// NewHandler wraps svc in its proto adapter.
func NewHandler(svc *Service) *Handler { return &Handler{svc: svc} }

// actor extracts the authenticated caller from ctx.
func actor(ctx context.Context) (uuid.UUID, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return uuid.Nil, errors.Unauthorized("not authenticated")
	}
	id, err := uuid.Parse(userID)
	if err != nil {
		return uuid.Nil, errors.Unauthorized("invalid identity")
	}
	return id, nil
}

// ListCustomEmojis returns a guild's emoji palette. An empty guild_id returns
// the instance-wide set.
func (h *Handler) ListCustomEmojis(ctx context.Context, req *featuresv1.ListCustomEmojisRequest) (*featuresv1.ListCustomEmojisResponse, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	guildID, err := optionalGuildID(req.GuildId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	rows, err := h.svc.List(ctx, actorID, guildID)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	out := make([]*commonv1.CustomEmoji, 0, len(rows))
	for _, e := range rows {
		out = append(out, ToProto(e))
	}
	return &featuresv1.ListCustomEmojisResponse{Emojis: out}, nil
}

// CreateCustomEmoji uploads a new guild emoji. Requires MANAGE_EXPRESSIONS.
func (h *Handler) CreateCustomEmoji(ctx context.Context, req *featuresv1.CreateCustomEmojiRequest) (*commonv1.CustomEmoji, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	guildID, err := uuid.Parse(req.GuildId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid guild_id"))
	}

	e, err := h.svc.Create(ctx, actorID, guildID, req.Name, req.ContentType, req.Data)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return ToProto(e), nil
}

// DeleteCustomEmoji removes a guild emoji. Requires MANAGE_EXPRESSIONS.
func (h *Handler) DeleteCustomEmoji(ctx context.Context, req *featuresv1.DeleteCustomEmojiRequest) (*emptypb.Empty, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	emojiID, err := uuid.Parse(req.EmojiId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid emoji_id"))
	}
	if err := h.svc.Delete(ctx, actorID, emojiID); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &emptypb.Empty{}, nil
}

// optionalGuildID parses a guild id that may legitimately be empty, mapping ""
// to the nil UUID (the instance-wide scope) and anything unparseable to
// BadRequest.
func optionalGuildID(s string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid guild_id")
	}
	return id, nil
}

// ToProto renders a stored emoji on the wire. It is exported because the message
// read path needs it to describe the emoji a message references.
func ToProto(e Emoji) *commonv1.CustomEmoji {
	p := &commonv1.CustomEmoji{
		Id:          e.ID.String(),
		Name:        e.Name,
		FileUrl:     e.FileURL,
		ContentType: e.ContentType,
		Animated:    e.Animated,
		CreatorId:   e.CreatorID.String(),
		Available:   e.Available,
		CreatedAt:   timestamppb.New(e.CreatedAt),
	}
	if e.GuildID != nil {
		p.GuildId = e.GuildID.String()
	}
	return p
}
