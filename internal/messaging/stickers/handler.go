package stickers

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

// Handler translates the sticker FeaturesService RPCs between proto and domain
// types. It holds no logic of its own.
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

// GetStickerPacks returns the packs in the caller's library — the packs they can
// send from. It keeps its original meaning; ListStickerPacks is the guild browse.
func (h *Handler) GetStickerPacks(ctx context.Context, _ *featuresv1.GetStickerPacksRequest) (*featuresv1.GetStickerPacksResponse, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	packs, err := h.svc.Library(ctx, actorID)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &featuresv1.GetStickerPacksResponse{Packs: packsToProto(packs)}, nil
}

// ListStickerPacks browses a guild's packs, or the caller's own user-owned packs
// when guild_id is empty.
func (h *Handler) ListStickerPacks(ctx context.Context, req *featuresv1.ListStickerPacksRequest) (*featuresv1.ListStickerPacksResponse, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	guildID, err := optionalUUID(req.GuildId, "guild_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	packs, err := h.svc.ListPacks(ctx, actorID, guildID)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &featuresv1.ListStickerPacksResponse{Packs: packsToProto(packs)}, nil
}

// CreateStickerPack creates an empty pack, owned by a guild when guild_id is set
// (requiring MANAGE_EXPRESSIONS) and by the caller otherwise.
func (h *Handler) CreateStickerPack(ctx context.Context, req *featuresv1.CreateStickerPackRequest) (*commonv1.StickerPack, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	guildID, err := optionalUUID(req.GuildId, "guild_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	p, err := h.svc.CreatePack(ctx, actorID, guildID, req.Name, req.Description)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return packToProto(p), nil
}

// DeleteStickerPack removes a pack and everything in it.
func (h *Handler) DeleteStickerPack(ctx context.Context, req *featuresv1.DeleteStickerPackRequest) (*emptypb.Empty, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	packID, err := uuid.Parse(req.PackId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid pack_id"))
	}
	if err := h.svc.DeletePack(ctx, actorID, packID); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &emptypb.Empty{}, nil
}

// UploadSticker adds one sticker to a pack. The bytes arrive inline on the
// request, exactly as they do for a message attachment.
func (h *Handler) UploadSticker(ctx context.Context, req *featuresv1.UploadStickerRequest) (*commonv1.Sticker, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	packID, err := uuid.Parse(req.PackId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid pack_id"))
	}
	st, err := h.svc.Upload(ctx, actorID, packID, req.Name, req.Tags, req.ContentType, req.Data)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return StickerToProto(st), nil
}

// DeleteSticker removes one sticker from its pack.
func (h *Handler) DeleteSticker(ctx context.Context, req *featuresv1.DeleteStickerRequest) (*emptypb.Empty, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	stickerID, err := uuid.Parse(req.StickerId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid sticker_id"))
	}
	if err := h.svc.DeleteSticker(ctx, actorID, stickerID); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &emptypb.Empty{}, nil
}

// AddStickerPackToLibrary adds a pack to the caller's library.
func (h *Handler) AddStickerPackToLibrary(ctx context.Context, req *featuresv1.AddStickerPackToLibraryRequest) (*emptypb.Empty, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	packID, err := uuid.Parse(req.PackId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid pack_id"))
	}
	if err := h.svc.AddToLibrary(ctx, actorID, packID); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &emptypb.Empty{}, nil
}

// RemoveStickerPackFromLibrary drops a pack from the caller's library.
func (h *Handler) RemoveStickerPackFromLibrary(ctx context.Context, req *featuresv1.RemoveStickerPackFromLibraryRequest) (*emptypb.Empty, error) {
	actorID, err := actor(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	packID, err := uuid.Parse(req.PackId)
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid pack_id"))
	}
	if err := h.svc.RemoveFromLibrary(ctx, actorID, packID); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &emptypb.Empty{}, nil
}

// optionalUUID parses an id that may legitimately be empty, mapping "" to the
// nil UUID and anything unparseable to BadRequest.
func optionalUUID(s, field string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid " + field)
	}
	return id, nil
}

// packsToProto renders a pack list on the wire.
func packsToProto(packs []Pack) []*commonv1.StickerPack {
	out := make([]*commonv1.StickerPack, 0, len(packs))
	for _, p := range packs {
		out = append(out, packToProto(p))
	}
	return out
}

// packToProto renders one pack, including its stickers.
func packToProto(p Pack) *commonv1.StickerPack {
	sp := &commonv1.StickerPack{
		Id: p.ID.String(), Name: p.Name, Description: p.Description,
		CreatorId: p.CreatorID.String(), InLibrary: p.InLibrary,
		CreatedAt: timestamppb.New(p.CreatedAt),
		Stickers:  make([]*commonv1.Sticker, 0, len(p.Stickers)),
	}
	if p.GuildID != nil {
		sp.GuildId = p.GuildID.String()
	}
	for _, st := range p.Stickers {
		sp.Stickers = append(sp.Stickers, StickerToProto(st))
	}
	return sp
}

// StickerToProto renders one sticker on the wire. It is exported because the
// message read paths need it to describe the sticker a message carries.
func StickerToProto(s Sticker) *commonv1.Sticker {
	return &commonv1.Sticker{
		Id: s.ID.String(), PackId: s.PackID.String(), Name: s.Name, Tags: s.Tags,
		FormatType: int32(s.FormatType), FileUrl: s.FileURL,
		Width: int32(s.Width), Height: int32(s.Height),
		ContentType: s.ContentType, Available: s.Available,
	}
}
