package main

import (
	"context"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	"github.com/Alexander-D-Karpov/concord/internal/channels"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/voiceassign"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// guildGateway lets the invites package complete a join and ask guild-permission
// questions without importing internal/guilds.
//
// guilds and invites genuinely need each other -- an invite must check guild
// permissions and add a member, while guilds deliberately has no join RPC because
// joining is an invite's business. Rather than couple the two packages, the edge
// is closed here in the composition root, which is the one place already allowed
// to know about both.
type guildGateway struct {
	service *guilds.Service
	repo    *guilds.Repository
}

// newGuildGateway builds the adapter satisfying invites.GuildGateway.
func newGuildGateway(service *guilds.Service, repo *guilds.Repository) *guildGateway {
	return &guildGateway{service: service, repo: repo}
}

// CanManageInvites allows guild moderators, admins, and the owner to manage
// invites. It reads membership directly rather than reusing the guilds service's
// internal rank checks, which are unexported; the rule is intentionally simple and
// is superseded by a MANAGE_INVITES permission once the permission system lands.
func (g *guildGateway) CanManageInvites(ctx context.Context, guildID, userID uuid.UUID) error {
	member, err := g.repo.GetMember(ctx, guildID, userID)
	if err != nil {
		if errors.IsNotFound(err) {
			return errors.Forbidden("not a member of this guild")
		}
		return errors.Internal("failed to load guild member", err)
	}
	switch member.Role {
	case guilds.RoleModerator, guilds.RoleAdmin:
		return nil
	}
	guild, err := g.repo.GetByID(ctx, guildID)
	if err == nil && guild.OwnerID == userID {
		return nil
	}
	return errors.Forbidden("you may not manage invites for this guild")
}

// JoinFromInvite adds userID to guildID. The ban check and member cap live in
// guilds.Service.AddMember, which also emits MemberJoined, so an invite-driven
// join is indistinguishable from any other.
func (g *guildGateway) JoinFromInvite(ctx context.Context, guildID, userID uuid.UUID) (*commonv1.Guild, *commonv1.GuildMember, error) {
	if err := g.service.AddMember(ctx, guildID, userID, guilds.RoleMember); err != nil {
		return nil, nil, err
	}
	guild, err := g.repo.GetByID(ctx, guildID)
	if err != nil {
		return nil, nil, err
	}
	member, err := g.repo.GetMember(ctx, guildID, userID)
	if err != nil {
		return nil, nil, err
	}
	return guildToProto(guild), memberToProto(member), nil
}

// GuildForInvite returns guild metadata for an invite preview. It deliberately
// does not require membership: the preview is served to unauthenticated visitors
// deciding whether to join.
func (g *guildGateway) GuildForInvite(ctx context.Context, guildID uuid.UUID) (*commonv1.Guild, error) {
	guild, err := g.repo.GetByID(ctx, guildID)
	if err != nil {
		return nil, err
	}
	return guildToProto(guild), nil
}

// guildToProto maps a guild to its wire form. It lives here rather than in
// internal/guilds because that package's mappers are unexported and this is the
// only external consumer.
func guildToProto(g *guilds.Guild) *commonv1.Guild {
	if g == nil {
		return nil
	}
	out := &commonv1.Guild{
		Id:               g.ID.String(),
		Name:             g.Name,
		Description:      g.Description,
		OwnerId:          g.OwnerID.String(),
		Region:           g.Region,
		IsPublic:         g.IsPublic,
		DiscoverySummary: g.DiscoverySummary,
		DiscoveryTags:    g.DiscoveryTags,
		MemberCount:      int32(g.MemberCount),
		AfkTimeoutSecs:   int32(g.AFKTimeoutSecs),
		CreatedAt:        timestamppb.New(g.CreatedAt),
	}
	if g.IconURL != nil {
		out.IconUrl = *g.IconURL
	}
	if g.BannerURL != nil {
		out.BannerUrl = *g.BannerURL
	}
	if g.SplashURL != nil {
		out.SplashUrl = *g.SplashURL
	}
	if g.VanityURL != nil {
		out.VanityUrl = *g.VanityURL
	}
	if g.SystemChannelID != nil {
		out.SystemChannelId = g.SystemChannelID.String()
	}
	if g.RulesChannelID != nil {
		out.RulesChannelId = g.RulesChannelID.String()
	}
	if g.AFKChannelID != nil {
		out.AfkChannelId = g.AFKChannelID.String()
	}
	return out
}

// memberToProto maps a guild membership to its wire form.
func memberToProto(m *guilds.Member) *commonv1.GuildMember {
	if m == nil {
		return nil
	}
	out := &commonv1.GuildMember{
		GuildId:  m.GuildID.String(),
		UserId:   m.UserID.String(),
		Role:     roleStringToProto(m.Role),
		Status:   m.Status,
		JoinedAt: timestamppb.New(m.JoinedAt),
	}
	if m.Nickname != nil {
		out.Nickname = *m.Nickname
	}
	if m.AvatarURL != nil {
		out.AvatarUrl = *m.AvatarURL
	}
	if m.TimeoutUntil != nil {
		out.TimeoutUntil = timestamppb.New(*m.TimeoutUntil)
	}
	return out
}

// roleStringToProto maps the stored role string onto the wire enum.
func roleStringToProto(role string) commonv1.Role {
	switch role {
	case guilds.RoleAdmin:
		return commonv1.Role_ROLE_ADMIN
	case guilds.RoleModerator:
		return commonv1.Role_ROLE_MODERATOR
	case guilds.RoleMember:
		return commonv1.Role_ROLE_MEMBER
	default:
		return commonv1.Role_ROLE_UNSPECIFIED
	}
}

// guildVoiceEvictor isolates a kicked or banned member from every live voice call
// in a guild.
//
// Voice is per-channel but moderation is per-guild, so eviction has to fan out
// over the guild's voice channels. For each one it clears the user's session
// placement and then rotates the channel key, after which the remaining members
// re-key and the evicted user -- still holding the old key -- can neither decrypt
// their media nor be decrypted. It does not force-close their UDP socket; that
// would need a voice-server control RPC.
type guildVoiceEvictor struct {
	channels *channels.Repository
	voice    *voiceassign.Service
	logger   *zap.Logger
}

// newGuildVoiceEvictor builds the adapter satisfying guilds.VoiceEvictor.
func newGuildVoiceEvictor(ch *channels.Repository, voice *voiceassign.Service, logger *zap.Logger) *guildVoiceEvictor {
	return &guildVoiceEvictor{channels: ch, voice: voice, logger: logger}
}

// EvictFromGuildVoice removes userID from every voice channel of guildID. Voice
// failures are logged and swallowed: losing a key rotation must not roll back the
// kick or ban that prompted it.
func (e *guildVoiceEvictor) EvictFromGuildVoice(ctx context.Context, guildID, userID uuid.UUID) {
	list, err := e.channels.ListByGuild(ctx, guildID)
	if err != nil {
		e.logger.Warn("voice eviction: failed to list guild channels",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		return
	}
	for _, ch := range list {
		if !ch.IsVoice() {
			continue
		}
		channelID := ch.ID.String()
		if err := e.voice.LeaveVoice(ctx, channelID, userID.String()); err != nil {
			e.logger.Debug("voice eviction: leave failed",
				zap.String("channel_id", channelID), zap.Error(err))
		}
		if err := e.voice.RotateRoomKey(ctx, channelID); err != nil {
			e.logger.Warn("voice eviction: key rotation failed",
				zap.String("channel_id", channelID), zap.Error(err))
		}
	}
}
