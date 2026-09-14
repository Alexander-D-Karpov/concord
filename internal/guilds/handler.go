package guilds

import (
	"context"
	"time"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	guildsv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/guilds/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Handler is the GuildsService gRPC server, a thin translation layer over the
// guilds Service. It validates that required ids are present and maps domain
// types to the wire; every authorization decision lives in the service.
type Handler struct {
	guildsv1.UnimplementedGuildsServiceServer
	service  *Service
	channels ChannelLister
}

// ChannelLister returns a guild's channels in wire form.
//
// CreateGuild seeds a text and a voice channel, and its response promises to
// carry them so a client does not have to follow up with ListChannels just to
// find where to post. guilds cannot build a commonv1.Channel itself without
// duplicating the channels package's mapper, so the composition root supplies
// this. Until it is set the response is still correct, just less useful: the
// channels exist either way.
type ChannelLister interface {
	ListForGuild(ctx context.Context, guildID string) ([]*commonv1.Channel, error)
}

// SetChannelLister installs the lister used to populate CreateGuild's response.
func (h *Handler) SetChannelLister(l ChannelLister) { h.channels = l }

// NewHandler constructs the GuildsService handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// Handler implements the full generated service interface. The assertion is here
// rather than left to the registration call site so a proto change that adds an
// RPC breaks this package's build, not the composition root's.
var _ guildsv1.GuildsServiceServer = (*Handler)(nil)

// CreateGuild handles the CreateGuild RPC. The response's channels list is left
// empty: this package does not own channels, so the composition root seeds them
// and fills the field in.
func (h *Handler) CreateGuild(ctx context.Context, req *guildsv1.CreateGuildRequest) (*guildsv1.CreateGuildResponse, error) {
	if req.GetName() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("name is required"))
	}

	var region *string
	if req.GetRegion() != "" {
		r := req.GetRegion()
		region = &r
	}

	guild, err := h.service.CreateGuild(ctx, req.GetName(), req.GetDescription(), req.GetIsPublic(), region)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	resp := &guildsv1.CreateGuildResponse{Guild: toProtoGuild(guild)}
	if h.channels != nil {
		// Best-effort: the guild and its channels are already committed, so a
		// failure here costs the caller one extra round trip, not the creation.
		if chans, err := h.channels.ListForGuild(ctx, guild.ID.String()); err == nil {
			resp.Channels = chans
		}
	}
	return resp, nil
}

// GetGuild handles the GetGuild RPC; membership enforcement lives in the service.
func (h *Handler) GetGuild(ctx context.Context, req *guildsv1.GetGuildRequest) (*commonv1.Guild, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	guild, err := h.service.GetGuild(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoGuild(guild), nil
}

// UpdateGuild handles the UpdateGuild RPC. Each field arrives as an optional
// wrapper; only present wrappers become non-nil pointers, so absent fields are
// left unchanged by the service (admin-only enforcement lives there).
func (h *Handler) UpdateGuild(ctx context.Context, req *guildsv1.UpdateGuildRequest) (*commonv1.Guild, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	var isPublic *bool
	if req.GetIsPublic() != nil {
		v := req.GetIsPublic().GetValue()
		isPublic = &v
	}

	guild, err := h.service.UpdateGuild(
		ctx,
		req.GetGuildId(),
		stringWrapper(req.GetName()),
		stringWrapper(req.GetDescription()),
		isPublic,
		stringWrapper(req.GetIconUrl()),
		stringWrapper(req.GetBannerUrl()),
		stringWrapper(req.GetDiscoverySummary()),
		stringWrapper(req.GetSystemChannelId()),
		stringWrapper(req.GetRulesChannelId()),
		stringWrapper(req.GetAfkChannelId()),
	)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoGuild(guild), nil
}

// stringWrapper unwraps an optional StringValue into a pointer, preserving the
// difference between "absent" (nil) and "present but empty" (pointer to "") —
// which the service reads as a request to clear the field. That distinction is
// the whole reason these fields are wrappers and not bare strings.
func stringWrapper(w *wrapperspb.StringValue) *string {
	if w == nil {
		return nil
	}
	v := w.GetValue()
	return &v
}

// DeleteGuild handles the DeleteGuild RPC; admin-only enforcement lives in the
// service.
func (h *Handler) DeleteGuild(ctx context.Context, req *guildsv1.DeleteGuildRequest) (*guildsv1.EmptyResponse, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	if err := h.service.DeleteGuild(ctx, req.GetGuildId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &guildsv1.EmptyResponse{}, nil
}

// ListMyGuilds handles the ListMyGuilds RPC, returning the caller's guilds.
func (h *Handler) ListMyGuilds(ctx context.Context, _ *guildsv1.ListMyGuildsRequest) (*guildsv1.ListMyGuildsResponse, error) {
	guilds, err := h.service.ListMyGuilds(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	protoGuilds := make([]*commonv1.Guild, len(guilds))
	for i, g := range guilds {
		protoGuilds[i] = toProtoGuild(g)
	}

	return &guildsv1.ListMyGuildsResponse{Guilds: protoGuilds}, nil
}

// GetGuildPreview handles the public GetGuildPreview RPC (no authentication), so
// an invite link can be previewed before joining.
func (h *Handler) GetGuildPreview(ctx context.Context, req *guildsv1.GetGuildPreviewRequest) (*guildsv1.GuildPreview, error) {
	preview, err := h.service.GetGuildPreview(ctx, req.GetGuildId(), req.GetVanityUrl())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoPreview(preview), nil
}

// DiscoverGuilds handles the public DiscoverGuilds RPC (no authentication),
// returning a page of the public directory plus the next-page cursor.
func (h *Handler) DiscoverGuilds(ctx context.Context, req *guildsv1.DiscoverGuildsRequest) (*guildsv1.DiscoverGuildsResponse, error) {
	previews, next, err := h.service.DiscoverGuilds(ctx, req.GetQuery(), req.GetTags(), int(req.GetLimit()), req.GetCursor())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	protoPreviews := make([]*guildsv1.GuildPreview, len(previews))
	for i, p := range previews {
		protoPreviews[i] = toProtoPreview(p)
	}

	return &guildsv1.DiscoverGuildsResponse{Guilds: protoPreviews, NextCursor: next}, nil
}

// LeaveGuild handles the LeaveGuild RPC. The owner is refused by the service.
func (h *Handler) LeaveGuild(ctx context.Context, req *guildsv1.LeaveGuildRequest) (*guildsv1.EmptyResponse, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	if err := h.service.LeaveGuild(ctx, req.GetGuildId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &guildsv1.EmptyResponse{}, nil
}

// TransferOwnership handles the TransferOwnership RPC; owner-only enforcement
// lives in the service.
func (h *Handler) TransferOwnership(ctx context.Context, req *guildsv1.TransferOwnershipRequest) (*commonv1.Guild, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}
	if req.GetNewOwnerId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("new_owner_id is required"))
	}

	guild, err := h.service.TransferOwnership(ctx, req.GetGuildId(), req.GetNewOwnerId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoGuild(guild), nil
}

// ListGuildMembers handles the ListGuildMembers RPC, returning one keyset page.
func (h *Handler) ListGuildMembers(ctx context.Context, req *guildsv1.ListGuildMembersRequest) (*guildsv1.ListGuildMembersResponse, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	members, next, err := h.service.ListGuildMembers(ctx, req.GetGuildId(), int(req.GetLimit()), req.GetCursor())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	protoMembers := make([]*commonv1.GuildMember, len(members))
	for i, m := range members {
		protoMembers[i] = toProtoMember(m)
	}

	return &guildsv1.ListGuildMembersResponse{Members: protoMembers, NextCursor: next}, nil
}

// GetGuildMember handles the GetGuildMember RPC.
func (h *Handler) GetGuildMember(ctx context.Context, req *guildsv1.GetGuildMemberRequest) (*commonv1.GuildMember, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	member, err := h.service.GetGuildMember(ctx, req.GetGuildId(), req.GetUserId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoMember(member), nil
}

// KickMember handles the KickMember RPC; rank enforcement lives in the service.
func (h *Handler) KickMember(ctx context.Context, req *guildsv1.KickMemberRequest) (*guildsv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	if err := h.service.KickMember(ctx, req.GetGuildId(), req.GetUserId(), req.GetReason()); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &guildsv1.EmptyResponse{}, nil
}

// SetOwnNickname handles the SetOwnNickname RPC; an empty nickname clears it.
func (h *Handler) SetOwnNickname(ctx context.Context, req *guildsv1.SetOwnNicknameRequest) (*commonv1.GuildMember, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	member, err := h.service.SetOwnNickname(ctx, req.GetGuildId(), req.GetNickname())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoMember(member), nil
}

// SetMemberNickname handles the SetMemberNickname RPC; an empty nickname clears
// it, and rank enforcement lives in the service.
func (h *Handler) SetMemberNickname(ctx context.Context, req *guildsv1.SetMemberNicknameRequest) (*commonv1.GuildMember, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	member, err := h.service.SetMemberNickname(ctx, req.GetGuildId(), req.GetUserId(), req.GetNickname())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoMember(member), nil
}

// SetOwnGuildAvatar handles the SetOwnGuildAvatar RPC; an empty url clears the
// per-guild override.
func (h *Handler) SetOwnGuildAvatar(ctx context.Context, req *guildsv1.SetOwnGuildAvatarRequest) (*commonv1.GuildMember, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	member, err := h.service.SetOwnGuildAvatar(ctx, req.GetGuildId(), req.GetAvatarUrl())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoMember(member), nil
}

// BanMember handles the BanMember RPC. duration_seconds of 0 means a permanent
// ban; a negative value is rejected rather than silently treated as permanent.
func (h *Handler) BanMember(ctx context.Context, req *guildsv1.BanMemberRequest) (*guildsv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	duration, err := durationFromSeconds(req.GetDurationSeconds())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	if err := h.service.BanMember(ctx, req.GetGuildId(), req.GetUserId(), req.GetReason(), duration); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &guildsv1.EmptyResponse{}, nil
}

// durationFromSeconds converts a request's duration_seconds into a Duration,
// rejecting negatives. Zero is returned as zero and means "permanent" (bans) or
// "clear" (timeouts), depending on the caller.
func durationFromSeconds(seconds int64) (time.Duration, error) {
	if seconds < 0 {
		return 0, errors.BadRequest("duration_seconds must not be negative")
	}
	return time.Duration(seconds) * time.Second, nil
}

// UnbanMember handles the UnbanMember RPC.
func (h *Handler) UnbanMember(ctx context.Context, req *guildsv1.UnbanMemberRequest) (*guildsv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	if err := h.service.UnbanMember(ctx, req.GetGuildId(), req.GetUserId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &guildsv1.EmptyResponse{}, nil
}

// ListBans handles the ListBans RPC; moderator-or-admin enforcement lives in the
// service.
func (h *Handler) ListBans(ctx context.Context, req *guildsv1.ListBansRequest) (*guildsv1.ListBansResponse, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	bans, err := h.service.ListBans(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	entries := make([]*guildsv1.BanEntry, len(bans))
	for i, b := range bans {
		entry := &guildsv1.BanEntry{
			UserId:    b.UserID.String(),
			BannedBy:  b.BannedBy.String(),
			Reason:    b.Reason,
			CreatedAt: timestamppb.New(b.CreatedAt),
		}
		if b.ExpiresAt != nil {
			entry.ExpiresAt = timestamppb.New(*b.ExpiresAt)
		}
		entries[i] = entry
	}

	return &guildsv1.ListBansResponse{Bans: entries}, nil
}

// TimeoutMember handles the TimeoutMember RPC. duration_seconds of 0 clears the
// timeout.
func (h *Handler) TimeoutMember(ctx context.Context, req *guildsv1.TimeoutMemberRequest) (*commonv1.GuildMember, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	duration, err := durationFromSeconds(req.GetDurationSeconds())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	member, err := h.service.TimeoutMember(ctx, req.GetGuildId(), req.GetUserId(), duration, req.GetReason())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoMember(member), nil
}

// VoiceMuteMember handles the VoiceMuteMember RPC. duration_seconds of 0 mutes
// permanently, matching BanMember.
func (h *Handler) VoiceMuteMember(ctx context.Context, req *guildsv1.VoiceMuteMemberRequest) (*guildsv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	duration, err := durationFromSeconds(req.GetDurationSeconds())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	if err := h.service.VoiceMuteMember(ctx, req.GetGuildId(), req.GetUserId(), req.GetReason(), duration); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &guildsv1.EmptyResponse{}, nil
}

// VoiceUnmuteMember handles the VoiceUnmuteMember RPC.
func (h *Handler) VoiceUnmuteMember(ctx context.Context, req *guildsv1.VoiceUnmuteMemberRequest) (*guildsv1.EmptyResponse, error) {
	if req.GetGuildId() == "" || req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id and user_id are required"))
	}

	if err := h.service.VoiceUnmuteMember(ctx, req.GetGuildId(), req.GetUserId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return &guildsv1.EmptyResponse{}, nil
}

// GetGuildSettings handles the GetGuildSettings RPC.
func (h *Handler) GetGuildSettings(ctx context.Context, req *guildsv1.GetGuildSettingsRequest) (*guildsv1.GuildSettings, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	settings, err := h.service.GetGuildSettings(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoSettings(settings), nil
}

// UpdateGuildSettings handles the UpdateGuildSettings RPC. The settings message is
// applied wholesale (it is not a field mask), so a client must send back the full
// set it wants to end up with.
func (h *Handler) UpdateGuildSettings(ctx context.Context, req *guildsv1.UpdateGuildSettingsRequest) (*guildsv1.GuildSettings, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}
	if req.GetSettings() == nil {
		return nil, errors.ToGRPCError(errors.BadRequest("settings is required"))
	}

	settings, err := h.service.UpdateGuildSettings(ctx, req.GetGuildId(), fromProtoSettings(req.GetSettings()))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	return toProtoSettings(settings), nil
}

// GetGuildOnboarding handles the GetGuildOnboarding RPC; the MANAGE_GUILD gate
// lives in the service.
func (h *Handler) GetGuildOnboarding(ctx context.Context, req *guildsv1.GetGuildOnboardingRequest) (*guildsv1.GuildOnboarding, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	ob, err := h.service.GetOnboarding(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoOnboarding(ob), nil
}

// UpdateGuildOnboarding handles the UpdateGuildOnboarding RPC. Every field is
// optional; an absent wrapper leaves that part of the configuration alone, and an
// absent auto_roles message leaves the auto-role set alone (as against an empty
// one, which clears it).
func (h *Handler) UpdateGuildOnboarding(ctx context.Context, req *guildsv1.UpdateGuildOnboardingRequest) (*guildsv1.GuildOnboarding, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	u := OnboardingUpdate{
		WelcomeEnabled:   optionalBool(req.GetWelcomeEnabled()),
		WelcomeChannelID: stringWrapper(req.GetWelcomeChannelId()),
		WelcomeMessage:   stringWrapper(req.GetWelcomeMessage()),
		ScreeningEnabled: optionalBool(req.GetScreeningEnabled()),
		ScreeningRules:   stringWrapper(req.GetScreeningRules()),
		ScreenedRoleID:   stringWrapper(req.GetScreenedRoleId()),
	}
	if req.GetAutoRoles() != nil {
		// GetRoleIds() on a present-but-empty message yields nil, which is exactly
		// the "clear the set" instruction; the pointer is what distinguishes it from
		// "leave it alone".
		ids := req.GetAutoRoles().GetRoleIds()
		u.AutoRoleIDs = &ids
	}

	ob, err := h.service.UpdateOnboarding(ctx, req.GetGuildId(), u)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoOnboarding(ob), nil
}

// GetMemberScreening handles the GetMemberScreening RPC.
func (h *Handler) GetMemberScreening(ctx context.Context, req *guildsv1.GetMemberScreeningRequest) (*guildsv1.MemberScreening, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	sc, err := h.service.GetMemberScreening(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoScreening(sc), nil
}

// AcceptMemberScreening handles the AcceptMemberScreening RPC. It returns the
// refreshed screening view rather than an empty response, so a client learns in
// one round trip that the acceptance stuck.
func (h *Handler) AcceptMemberScreening(ctx context.Context, req *guildsv1.AcceptMemberScreeningRequest) (*guildsv1.MemberScreening, error) {
	if req.GetGuildId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("guild_id is required"))
	}

	sc, err := h.service.AcceptMemberScreening(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoScreening(sc), nil
}

// toProtoOnboarding converts the domain configuration to the wire message.
func toProtoOnboarding(ob Onboarding) *guildsv1.GuildOnboarding {
	return &guildsv1.GuildOnboarding{
		WelcomeEnabled:   ob.WelcomeEnabled,
		WelcomeChannelId: derefUUID(ob.WelcomeChannelID),
		WelcomeMessage:   ob.WelcomeMessage,
		ScreeningEnabled: ob.ScreeningEnabled,
		ScreeningRules:   ob.ScreeningRules,
		ScreenedRoleId:   derefUUID(ob.ScreenedRoleID),
		AutoRoleIds:      uuidStrings(ob.AutoRoleIDs),
		ConfiguredBy:     derefUUID(ob.ConfiguredBy),
		UpdatedAt:        timestamppb.New(ob.UpdatedAt),
	}
}

// toProtoScreening converts a member's screening view to the wire message.
func toProtoScreening(sc Screening) *guildsv1.MemberScreening {
	return &guildsv1.MemberScreening{
		Required: sc.Required,
		Rules:    sc.Rules,
		Accepted: sc.Accepted,
	}
}

// optionalBool unwraps a BoolValue, yielding nil when the field is absent, which
// is how the partial-update messages spell "leave this alone".
func optionalBool(v *wrapperspb.BoolValue) *bool {
	if v == nil {
		return nil
	}
	b := v.GetValue()
	return &b
}

// toProtoGuild converts a domain Guild to the wire commonv1.Guild. The nullable
// columns collapse to the empty string on the wire, which is how proto3 scalars
// spell "unset".
func toProtoGuild(g *Guild) *commonv1.Guild {
	return &commonv1.Guild{
		Id:               g.ID.String(),
		Name:             g.Name,
		Description:      g.Description,
		OwnerId:          g.OwnerID.String(),
		Region:           g.Region,
		IconUrl:          derefString(g.IconURL),
		BannerUrl:        derefString(g.BannerURL),
		SplashUrl:        derefString(g.SplashURL),
		IsPublic:         g.IsPublic,
		VanityUrl:        derefString(g.VanityURL),
		DiscoverySummary: g.DiscoverySummary,
		DiscoveryTags:    g.DiscoveryTags,
		MemberCount:      int32(g.MemberCount),
		SystemChannelId:  derefUUID(g.SystemChannelID),
		RulesChannelId:   derefUUID(g.RulesChannelID),
		AfkChannelId:     derefUUID(g.AFKChannelID),
		AfkTimeoutSecs:   int32(g.AFKTimeoutSecs),
		CreatedAt:        timestamppb.New(g.CreatedAt),
	}
}

// toProtoPreview converts the public Preview projection to the wire message.
func toProtoPreview(p *Preview) *guildsv1.GuildPreview {
	return &guildsv1.GuildPreview{
		Id:            p.ID.String(),
		Name:          p.Name,
		Description:   p.Description,
		IconUrl:       derefString(p.IconURL),
		BannerUrl:     derefString(p.BannerURL),
		MemberCount:   int32(p.MemberCount),
		IsPublic:      p.IsPublic,
		DiscoveryTags: p.DiscoveryTags,
	}
}

// toProtoMember converts a domain Member to the wire commonv1.GuildMember.
//
// TimeoutUntil stays nil when unset rather than becoming the zero timestamp, so a
// client can tell "not timed out" from "timed out at the epoch". RoleIds replaces
// the old single `role` enum field and, like the domain slice, omits @everyone:
// every member holds it, so listing it would carry no information.
func toProtoMember(m *Member) *commonv1.GuildMember {
	pm := &commonv1.GuildMember{
		GuildId:   m.GuildID.String(),
		UserId:    m.UserID.String(),
		RoleIds:   uuidStrings(m.RoleIDs),
		Nickname:  derefString(m.Nickname),
		AvatarUrl: derefString(m.AvatarURL),
		JoinedAt:  timestamppb.New(m.JoinedAt),
		Status:    m.Status,
	}
	if m.TimeoutUntil != nil {
		pm.TimeoutUntil = timestamppb.New(*m.TimeoutUntil)
	}
	return pm
}

// uuidStrings renders a slice of ids for the wire, returning nil for an empty
// input so the field is simply absent rather than an empty list.
func uuidStrings(ids []uuid.UUID) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = id.String()
	}
	return out
}

// toProtoSettings converts domain settings to the wire message.
func toProtoSettings(s GuildSettings) *guildsv1.GuildSettings {
	return &guildsv1.GuildSettings{
		MemberCap:           int32(s.MemberCap),
		RetentionDays:       int32(s.RetentionDays),
		LinkPreviewsEnabled: s.LinkPreviewsEnabled,
		GifsEnabled:         s.GifsEnabled,
		StickersEnabled:     s.StickersEnabled,
		WordFilters:         s.WordFilters,
	}
}

// fromProtoSettings converts the wire settings message to the domain struct.
func fromProtoSettings(s *guildsv1.GuildSettings) GuildSettings {
	return GuildSettings{
		MemberCap:           int(s.GetMemberCap()),
		RetentionDays:       int(s.GetRetentionDays()),
		LinkPreviewsEnabled: s.GetLinkPreviewsEnabled(),
		GifsEnabled:         s.GetGifsEnabled(),
		StickersEnabled:     s.GetStickersEnabled(),
		WordFilters:         s.GetWordFilters(),
	}
}

// derefString reads an optional string, yielding "" when unset.
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// derefUUID renders an optional UUID, yielding "" when unset.
func derefUUID(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}
