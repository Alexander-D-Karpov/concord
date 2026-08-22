package invites

import (
	"context"
	"time"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	invitesv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/invites/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
)

// Handler implements the InvitesService gRPC surface: it translates proto ⇄
// domain and calls the Service. Where a response needs guild-side data — the
// membership write behind AcceptInvite, the guild name on a preview — it goes
// through Service.Guilds(), never through internal/guilds directly.
type Handler struct {
	invitesv1.UnimplementedInvitesServiceServer
	service *Service
}

// NewHandler builds the invites gRPC handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// CreateInvite mints a shareable invite link for a guild.
func (h *Handler) CreateInvite(ctx context.Context, req *invitesv1.CreateInviteRequest) (*commonv1.Invite, error) {
	opts := CreateOptions{
		MaxUses: int(req.GetMaxUses()),
		MaxAge:  secondsToDuration(req.GetMaxAgeSeconds()),
	}

	// An empty channel_id means "use the guild's system channel", which the
	// guilds side resolves at join time; store NULL rather than guessing here.
	if req.GetChannelId() != "" {
		channelUUID, err := uuid.Parse(req.GetChannelId())
		if err != nil {
			return nil, errors.ToGRPCError(errors.BadRequest("invalid channel id"))
		}
		opts.ChannelID = &channelUUID
	}

	inv, err := h.service.Create(ctx, req.GetGuildId(), opts)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return ToProto(inv), nil
}

// CreateDirectInvite addresses an invite to a single user's inbox.
func (h *Handler) CreateDirectInvite(ctx context.Context, req *invitesv1.CreateDirectInviteRequest) (*commonv1.Invite, error) {
	var channelID *string
	if req.GetChannelId() != "" {
		id := req.GetChannelId()
		channelID = &id
	}

	inv, err := h.service.CreateDirect(ctx, req.GetGuildId(), req.GetUserId(), channelID)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return ToProto(inv), nil
}

// GetInvite previews a code. This RPC is public — it must work before the
// visitor has an account, which is the whole point of an invite link — so the
// response is limited to InvitePreview. The inviter's identity and the use
// counts are deliberately absent: an unauthenticated stranger holding a link has
// no business learning who is inviting whom or how popular the guild is.
func (h *Handler) GetInvite(ctx context.Context, req *invitesv1.GetInviteRequest) (*invitesv1.InvitePreview, error) {
	inv, err := h.service.Get(ctx, req.GetCode())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	preview := &invitesv1.InvitePreview{
		Code:    inv.Code,
		GuildId: inv.GuildID.String(),
		IsValid: inv.IsLive(),
	}
	if inv.ChannelID != nil {
		preview.ChannelId = inv.ChannelID.String()
	}

	// Guild decoration is best-effort: a preview that says "this invite is valid"
	// without a name is more useful than an error page.
	if guilds := h.service.Guilds(); guilds != nil {
		if guild, err := guilds.GuildForInvite(ctx, inv.GuildID); err == nil && guild != nil {
			preview.GuildName = guild.GetName()
			preview.GuildIconUrl = guild.GetIconUrl()
			preview.MemberCount = guild.GetMemberCount()
		}
	}

	return preview, nil
}

// AcceptInvite claims a code and completes the join.
//
// The two halves are split on purpose: the Service claims the code (race-free,
// no knowledge of guilds) and the gateway adds the member (ban check,
// permissions, membership write). The gateway is checked before the claim so a
// misconfigured server does not burn a use of the invite.
func (h *Handler) AcceptInvite(ctx context.Context, req *invitesv1.AcceptInviteRequest) (*invitesv1.AcceptInviteResponse, error) {
	guilds := h.service.Guilds()
	if guilds == nil {
		return nil, errors.ToGRPCError(
			errors.Internal("invites: guild gateway is not wired (call Service.SetGuildGateway)", nil))
	}

	claim, err := h.service.Accept(ctx, req.GetCode())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	guild, member, err := guilds.JoinFromInvite(ctx, claim.GuildID, userUUID)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	resp := &invitesv1.AcceptInviteResponse{
		Guild:  guild,
		Member: member,
	}
	if claim.ChannelID != nil {
		resp.LandingChannelId = claim.ChannelID.String()
	} else if guild != nil {
		resp.LandingChannelId = guild.GetSystemChannelId()
	}

	return resp, nil
}

// RevokeInvite kills an invite code.
func (h *Handler) RevokeInvite(ctx context.Context, req *invitesv1.RevokeInviteRequest) (*invitesv1.EmptyResponse, error) {
	if err := h.service.Revoke(ctx, req.GetCode()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &invitesv1.EmptyResponse{}, nil
}

// ListGuildInvites lists a guild's live invites for the management UI.
func (h *Handler) ListGuildInvites(ctx context.Context, req *invitesv1.ListGuildInvitesRequest) (*invitesv1.ListGuildInvitesResponse, error) {
	invs, err := h.service.ListGuildInvites(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &invitesv1.ListGuildInvitesResponse{Invites: toProtoSlice(invs)}, nil
}

// ListMyInvites returns the caller's invite inbox.
func (h *Handler) ListMyInvites(ctx context.Context, _ *invitesv1.ListMyInvitesRequest) (*invitesv1.ListMyInvitesResponse, error) {
	invs, err := h.service.ListMyInvites(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &invitesv1.ListMyInvitesResponse{Invites: toProtoSlice(invs)}, nil
}

// SetVanityUrl sets or (with an empty vanity_url) clears a guild's vanity
// invite, returning the updated guild.
func (h *Handler) SetVanityUrl(ctx context.Context, req *invitesv1.SetVanityUrlRequest) (*commonv1.Guild, error) {
	if err := h.service.SetVanity(ctx, req.GetGuildId(), req.GetVanityUrl()); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	guildUUID, err := uuid.Parse(req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(errors.BadRequest("invalid guild id"))
	}

	guilds := h.service.Guilds()
	if guilds == nil {
		return nil, errors.ToGRPCError(
			errors.Internal("invites: guild gateway is not wired (call Service.SetGuildGateway)", nil))
	}

	guild, err := guilds.GuildForInvite(ctx, guildUUID)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return guild, nil
}

// secondsToDuration converts the wire's max_age_seconds to a Duration. A
// negative value is clamped to 0 ("never expires") rather than rejected, since
// the field's zero value already means that.
func secondsToDuration(seconds int64) time.Duration {
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds) * time.Second
}

// toProtoSlice converts a batch of invites to their wire form.
func toProtoSlice(invs []*Invite) []*commonv1.Invite {
	out := make([]*commonv1.Invite, 0, len(invs))
	for _, inv := range invs {
		out = append(out, ToProto(inv))
	}
	return out
}
