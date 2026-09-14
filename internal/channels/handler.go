package channels

import (
	"context"

	channelsv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/channels/v1"
	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Handler is the ChannelsService gRPC server, a thin translation layer over the
// channels Service. All authorization lives in the service.
type Handler struct {
	channelsv1.UnimplementedChannelsServiceServer
	service *Service
}

// Compile-time proof that Handler implements every RPC. Without it a rename in
// the proto would only surface at server registration, at runtime.
var _ channelsv1.ChannelsServiceServer = (*Handler)(nil)

// NewHandler constructs the ChannelsService handler.
func NewHandler(service *Service) *Handler {
	return &Handler{
		service: service,
	}
}

// CreateChannel handles the CreateChannel RPC. guild_id and name are required;
// an empty parent_id means top-level and an empty region means unset.
func (h *Handler) CreateChannel(ctx context.Context, req *channelsv1.CreateChannelRequest) (*commonv1.Channel, error) {
	if req.GuildId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}
	if req.Name == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("name is required"))
	}

	ch, err := h.service.CreateChannel(
		ctx,
		req.GuildId,
		req.Name,
		int16(req.Type),
		req.Topic,
		req.ParentId,
		req.Region,
	)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoChannel(ch), nil
}

// GetChannel handles the GetChannel RPC, returning a channel by id.
func (h *Handler) GetChannel(ctx context.Context, req *channelsv1.GetChannelRequest) (*commonv1.Channel, error) {
	if req.ChannelId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("channel_id is required"))
	}

	ch, err := h.service.GetChannel(ctx, req.ChannelId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoChannel(ch), nil
}

// UpdateChannel handles the UpdateChannel RPC. Each field arrives as an optional
// wrapper; only present wrappers become non-nil pointers, so absent fields are
// left unchanged by the service (admin-only enforcement lives there).
func (h *Handler) UpdateChannel(ctx context.Context, req *channelsv1.UpdateChannelRequest) (*commonv1.Channel, error) {
	if req.ChannelId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("channel_id is required"))
	}

	var namePtr *string
	var topicPtr *string
	var nsfwPtr *bool
	var archivedPtr *bool
	var slowModePtr *int32
	var bitratePtr *int32
	var userLimitPtr *int32

	if req.Name != nil {
		v := req.Name.Value
		namePtr = &v
	}
	if req.Topic != nil {
		v := req.Topic.Value
		topicPtr = &v
	}
	if req.Nsfw != nil {
		v := req.Nsfw.Value
		nsfwPtr = &v
	}
	if req.Archived != nil {
		v := req.Archived.Value
		archivedPtr = &v
	}
	if req.SlowModeInterval != nil {
		v := req.SlowModeInterval.Value
		slowModePtr = &v
	}
	if req.Bitrate != nil {
		v := req.Bitrate.Value
		bitratePtr = &v
	}
	if req.UserLimit != nil {
		v := req.UserLimit.Value
		userLimitPtr = &v
	}

	ch, err := h.service.UpdateChannel(ctx, req.ChannelId, namePtr, topicPtr,
		nsfwPtr, archivedPtr, slowModePtr, bitratePtr, userLimitPtr)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoChannel(ch), nil
}

// DeleteChannel handles the DeleteChannel RPC (soft delete); admin-only
// enforcement lives in the service.
func (h *Handler) DeleteChannel(ctx context.Context, req *channelsv1.DeleteChannelRequest) (*channelsv1.EmptyResponse, error) {
	if req.ChannelId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("channel_id is required"))
	}

	if err := h.service.DeleteChannel(ctx, req.ChannelId); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &channelsv1.EmptyResponse{}, nil
}

// ListChannels handles the ListChannels RPC, returning a guild's channels in
// sidebar order.
func (h *Handler) ListChannels(ctx context.Context, req *channelsv1.ListChannelsRequest) (*channelsv1.ListChannelsResponse, error) {
	if req.GuildId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	channels, err := h.service.ListChannels(ctx, req.GuildId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &channelsv1.ListChannelsResponse{
		Channels: toProtoChannels(channels),
	}, nil
}

// ReorderChannels handles the ReorderChannels RPC and returns the guild's channel
// list as it stands after the batch. An empty parent_id on a move means "top
// level", which is why it becomes a nil pointer rather than the zero UUID.
func (h *Handler) ReorderChannels(ctx context.Context, req *channelsv1.ReorderChannelsRequest) (*channelsv1.ListChannelsResponse, error) {
	if req.GuildId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}
	if len(req.Moves) == 0 {
		return nil, errors.ToGRPCError(errors.BadRequest("moves is required"))
	}

	moves := make([]ChannelMove, 0, len(req.Moves))
	for _, m := range req.Moves {
		channelUUID, err := uuid.Parse(m.ChannelId)
		if err != nil {
			return nil, errors.ToGRPCError(errors.BadRequest("invalid channel_id in moves"))
		}

		var parent *uuid.UUID
		if m.ParentId != "" {
			parentUUID, err := uuid.Parse(m.ParentId)
			if err != nil {
				return nil, errors.ToGRPCError(errors.BadRequest("invalid parent_id in moves"))
			}
			parent = &parentUUID
		}

		moves = append(moves, ChannelMove{
			ChannelID: channelUUID,
			Position:  int(m.Position),
			ParentID:  parent,
		})
	}

	channels, err := h.service.ReorderChannels(ctx, req.GuildId, moves)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &channelsv1.ListChannelsResponse{
		Channels: toProtoChannels(channels),
	}, nil
}

// AttachVoiceServer handles the AttachVoiceServer RPC; the voice-channel and
// admin-only checks live in the service.
func (h *Handler) AttachVoiceServer(ctx context.Context, req *channelsv1.AttachVoiceServerRequest) (*commonv1.Channel, error) {
	if req.ChannelId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("channel_id is required"))
	}
	if req.VoiceServerId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("voice_server_id is required"))
	}

	ch, err := h.service.AttachVoiceServer(ctx, req.ChannelId, req.VoiceServerId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoChannel(ch), nil
}

// SetChannelSlowMode handles the SetChannelSlowMode RPC; admin-only enforcement
// lives in the service.
func (h *Handler) SetChannelSlowMode(ctx context.Context, req *channelsv1.SetChannelSlowModeRequest) (*commonv1.Channel, error) {
	if req.ChannelId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("channel_id is required"))
	}

	ch, err := h.service.SetChannelSlowMode(ctx, req.ChannelId, int(req.Seconds))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoChannel(ch), nil
}

// toProtoChannel converts a domain Channel to the wire commonv1.Channel.
//
// Every field is populated, deliberately. Its predecessor toProtoRoom omitted
// category_id, position, and archived, so those arrived at clients as zero values
// forever and the sidebar could not be ordered from the API alone. Any field
// added to Channel must be added here too.
func toProtoChannel(ch *Channel) *commonv1.Channel {
	if ch == nil {
		return nil
	}

	protoChannel := &commonv1.Channel{
		Id:               ch.ID.String(),
		GuildId:          ch.GuildID.String(),
		Name:             ch.Name,
		Type:             commonv1.ChannelType(ch.Type),
		Topic:            ch.Topic,
		Position:         int32(ch.Position),
		Nsfw:             ch.NSFW,
		Archived:         ch.Archived,
		SlowModeInterval: int32(ch.SlowModeInterval),
		CreatedBy:        ch.CreatedBy.String(),
		CreatedAt:        timestamppb.New(ch.CreatedAt),
		Region:           ch.Region,
		Bitrate:          int32(ch.Bitrate),
		UserLimit:        int32(ch.UserLimit),
	}

	// Optional references stay empty strings rather than the zero UUID, so a
	// client can test them for presence.
	if ch.ParentID != nil {
		protoChannel.ParentId = ch.ParentID.String()
	}
	if ch.VoiceServerID != nil {
		protoChannel.VoiceServerId = ch.VoiceServerID.String()
	}

	return protoChannel
}

// toProtoChannels maps a slice of domain channels, preserving order. It always
// returns a non-nil slice so an empty guild serializes as [] rather than null.
func toProtoChannels(channels []*Channel) []*commonv1.Channel {
	out := make([]*commonv1.Channel, 0, len(channels))
	for _, ch := range channels {
		out = append(out, toProtoChannel(ch))
	}
	return out
}

// ListChannelsProto returns a guild's channels already mapped to their wire
// form.
//
// It exists so another package can surface a channel list without importing this
// one's unexported mapper -- specifically CreateGuild, which promises the seeded
// channels in its response. Authorization is the same as ListChannels.
func (s *Service) ListChannelsProto(ctx context.Context, guildID string) ([]*commonv1.Channel, error) {
	list, err := s.ListChannels(ctx, guildID)
	if err != nil {
		return nil, err
	}
	return toProtoChannels(list), nil
}
