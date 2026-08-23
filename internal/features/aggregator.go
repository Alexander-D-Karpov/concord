package features

import (
	"context"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	featuresv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/features/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/emoji"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/polls"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/slowmode"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/stickers"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Aggregator presents one FeaturesService gRPC surface by embedding the legacy
// monolithic Service and overriding individual RPCs to delegate to the newer
// per-feature services. Embedding means every non-overridden Service method is
// exposed unchanged.
//
// The sticker and emoji handlers are installed with setters rather than passed
// to NewAggregator because they are constructed after it in the composition
// root. Every override nil-checks its handler and falls back to the embedded
// Service, whose sticker methods still work and whose emoji methods return
// Unimplemented — so a forgotten wiring line degrades visibly instead of
// panicking on the first request.
type Aggregator struct {
	*Service
	polls    *polls.Service
	slowmode *slowmode.Service
	stickers *stickers.Handler
	emoji    *emoji.Handler
}

// NewAggregator composes the base Service with the polls and slow-mode services.
func NewAggregator(base *Service, pollsSvc *polls.Service, slowmodeSvc *slowmode.Service) *Aggregator {
	return &Aggregator{
		Service:  base,
		polls:    pollsSvc,
		slowmode: slowmodeSvc,
	}
}

// SetStickers installs the sticker handler, taking over every sticker RPC.
func (a *Aggregator) SetStickers(h *stickers.Handler) { a.stickers = h }

// SetEmoji installs the custom-emoji handler, taking over every emoji RPC.
func (a *Aggregator) SetEmoji(h *emoji.Handler) { a.emoji = h }

// CreatePoll overrides the base Service implementation, delegating to the polls
// service.
func (a *Aggregator) CreatePoll(ctx context.Context, req *featuresv1.CreatePollRequest) (*featuresv1.CreatePollResponse, error) {
	return a.polls.Create(ctx, req)
}

// VotePoll overrides the base Service implementation, delegating to the polls
// service.
func (a *Aggregator) VotePoll(ctx context.Context, req *featuresv1.VotePollRequest) (*featuresv1.VotePollResponse, error) {
	return a.polls.Vote(ctx, req)
}

// ClosePoll overrides the base Service implementation, delegating to the polls
// service.
func (a *Aggregator) ClosePoll(ctx context.Context, req *featuresv1.ClosePollRequest) (*emptypb.Empty, error) {
	return a.polls.ClosePoll(ctx, req)
}

// SetSlowMode overrides the base Service implementation, delegating to the
// slow-mode service after validating the room ID. Returns BadRequest for an
// invalid room ID and Internal if the update fails.
func (a *Aggregator) SetSlowMode(ctx context.Context, req *featuresv1.SetSlowModeRequest) (*emptypb.Empty, error) {
	roomID, err := uuid.Parse(req.RoomId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid room id"))
	}
	if err := a.slowmode.Set(ctx, roomID, req.GetIntervalSeconds()); err != nil {
		return nil, errors.ToGRPCError(errors.Internal("set slow mode failed", err))
	}
	return &emptypb.Empty{}, nil
}

// GetStickerPacks returns the caller's sticker library, delegating to the
// sticker service when one is installed and otherwise to the legacy reader.
func (a *Aggregator) GetStickerPacks(ctx context.Context, req *featuresv1.GetStickerPacksRequest) (*featuresv1.GetStickerPacksResponse, error) {
	if a.stickers == nil {
		return a.Service.GetStickerPacks(ctx, req)
	}
	return a.stickers.GetStickerPacks(ctx, req)
}

// ListStickerPacks browses a guild's packs.
func (a *Aggregator) ListStickerPacks(ctx context.Context, req *featuresv1.ListStickerPacksRequest) (*featuresv1.ListStickerPacksResponse, error) {
	if a.stickers == nil {
		return a.Service.ListStickerPacks(ctx, req)
	}
	return a.stickers.ListStickerPacks(ctx, req)
}

// CreateStickerPack creates a guild or user-owned pack.
func (a *Aggregator) CreateStickerPack(ctx context.Context, req *featuresv1.CreateStickerPackRequest) (*commonv1.StickerPack, error) {
	if a.stickers == nil {
		return a.Service.CreateStickerPack(ctx, req)
	}
	return a.stickers.CreateStickerPack(ctx, req)
}

// DeleteStickerPack removes a pack and everything in it.
func (a *Aggregator) DeleteStickerPack(ctx context.Context, req *featuresv1.DeleteStickerPackRequest) (*emptypb.Empty, error) {
	if a.stickers == nil {
		return a.Service.DeleteStickerPack(ctx, req)
	}
	return a.stickers.DeleteStickerPack(ctx, req)
}

// UploadSticker adds one sticker to a pack.
func (a *Aggregator) UploadSticker(ctx context.Context, req *featuresv1.UploadStickerRequest) (*commonv1.Sticker, error) {
	if a.stickers == nil {
		return a.Service.UploadSticker(ctx, req)
	}
	return a.stickers.UploadSticker(ctx, req)
}

// DeleteSticker removes one sticker from its pack.
func (a *Aggregator) DeleteSticker(ctx context.Context, req *featuresv1.DeleteStickerRequest) (*emptypb.Empty, error) {
	if a.stickers == nil {
		return a.Service.DeleteSticker(ctx, req)
	}
	return a.stickers.DeleteSticker(ctx, req)
}

// AddStickerPackToLibrary adds a pack to the caller's library.
func (a *Aggregator) AddStickerPackToLibrary(ctx context.Context, req *featuresv1.AddStickerPackToLibraryRequest) (*emptypb.Empty, error) {
	if a.stickers == nil {
		return a.Service.AddStickerPackToLibrary(ctx, req)
	}
	return a.stickers.AddStickerPackToLibrary(ctx, req)
}

// RemoveStickerPackFromLibrary drops a pack from the caller's library.
func (a *Aggregator) RemoveStickerPackFromLibrary(ctx context.Context, req *featuresv1.RemoveStickerPackFromLibraryRequest) (*emptypb.Empty, error) {
	if a.stickers == nil {
		return a.Service.RemoveStickerPackFromLibrary(ctx, req)
	}
	return a.stickers.RemoveStickerPackFromLibrary(ctx, req)
}

// ListCustomEmojis returns a guild's emoji palette.
func (a *Aggregator) ListCustomEmojis(ctx context.Context, req *featuresv1.ListCustomEmojisRequest) (*featuresv1.ListCustomEmojisResponse, error) {
	if a.emoji == nil {
		return a.Service.ListCustomEmojis(ctx, req)
	}
	return a.emoji.ListCustomEmojis(ctx, req)
}

// CreateCustomEmoji uploads a new guild emoji.
func (a *Aggregator) CreateCustomEmoji(ctx context.Context, req *featuresv1.CreateCustomEmojiRequest) (*commonv1.CustomEmoji, error) {
	if a.emoji == nil {
		return a.Service.CreateCustomEmoji(ctx, req)
	}
	return a.emoji.CreateCustomEmoji(ctx, req)
}

// DeleteCustomEmoji removes a guild emoji.
func (a *Aggregator) DeleteCustomEmoji(ctx context.Context, req *featuresv1.DeleteCustomEmojiRequest) (*emptypb.Empty, error) {
	if a.emoji == nil {
		return a.Service.DeleteCustomEmoji(ctx, req)
	}
	return a.emoji.DeleteCustomEmoji(ctx, req)
}
