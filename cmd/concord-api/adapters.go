package main

import (
	"context"
	"strconv"
	"time"

	calendarv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/calendar/v1"
	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	tasksv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/tasks/v1"
	"github.com/Alexander-D-Karpov/concord/internal/automod"
	"github.com/Alexander-D-Karpov/concord/internal/channels"
	"github.com/Alexander-D-Karpov/concord/internal/chat"
	"github.com/Alexander-D-Karpov/concord/internal/dm"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/features"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/roles"
	"github.com/Alexander-D-Karpov/concord/internal/social/blocks"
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
	perms   perms.Checker
	raid    raidWatcher
}

// raidWatcher is the anti-raid half of automod, as this adapter needs it.
// Declared here rather than imported so the join path does not depend on the
// whole automod service.
type raidWatcher interface {
	// InviteAllowed reports whether invites are currently paused by a lockdown.
	InviteAllowed(ctx context.Context, guildID uuid.UUID) error
	// ObserveJoin records a join for velocity tracking. Advisory: it runs after
	// the membership commits and never blocks it.
	ObserveJoin(ctx context.Context, guildID, userID uuid.UUID) (automod.JoinVerdict, error)
}

// newGuildGateway builds the adapter satisfying invites.GuildGateway.
func newGuildGateway(service *guilds.Service, repo *guilds.Repository, checker perms.Checker, raid raidWatcher) *guildGateway {
	return &guildGateway{service: service, repo: repo, perms: checker, raid: raid}
}

// CanManageInvites defers to the permission system: managing invites is the
// CREATE_INVITE permission, which @everyone carries by default and a guild can
// revoke by editing that role. This is what the old who_can_invite setting became.
func (g *guildGateway) CanManageInvites(ctx context.Context, guildID, userID uuid.UUID) error {
	// A raid lockdown pauses invites regardless of who holds CREATE_INVITE: the
	// point of the lockdown is to stop the inflow, and the attacker may well be
	// using a legitimately-issued permission.
	if g.raid != nil {
		if err := g.raid.InviteAllowed(ctx, guildID); err != nil {
			return err
		}
	}
	return g.perms.RequireGuild(ctx, guildID, userID, permissions.CreateInvite)
}

// JoinFromInvite adds userID to guildID. The ban check and member cap live in
// guilds.Service.AddMember, which also emits MemberJoined, so an invite-driven
// join is indistinguishable from any other.
func (g *guildGateway) JoinFromInvite(ctx context.Context, guildID, userID uuid.UUID) (*commonv1.Guild, *commonv1.GuildMember, error) {
	if err := g.service.AddMember(ctx, guildID, userID); err != nil {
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

	// Velocity tracking runs after the membership commits and is advisory: a raid
	// verdict must never be the reason a join fails, since refusing loses the
	// person with no appeal, while a queued joiner can still be kicked through
	// machinery that already has permissions and an audit trail.
	if g.raid != nil {
		if _, err := g.raid.ObserveJoin(ctx, guildID, userID); err != nil {
			return guildToProto(guild), memberToProto(member), nil
		}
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
		Status:   m.Status,
		JoinedAt: timestamppb.New(m.JoinedAt),
	}
	for _, id := range m.RoleIDs {
		out.RoleIds = append(out.RoleIds, id.String())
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

// everyonePingsPerMinute caps how often one guild may fire an @everyone/@here.
// It is a blast-radius guard, not a fairness knob: the permission gate decides
// who may ping, this decides how often the resulting fan-out can run.
const everyonePingsPerMinute = 5

// blockCheckerAdapter adapts blocks.Service to push.BlockChecker.
//
// The two agree on semantics -- both mean "either party has blocked the other" --
// but push declares its own one-method interface so it does not depend on the
// social packages. This is the seam.
type blockCheckerAdapter struct{ svc *blocks.Service }

// IsBlockedEither reports whether a blocks b or b blocks a.
func (b blockCheckerAdapter) IsBlockedEither(ctx context.Context, a, other uuid.UUID) (bool, error) {
	return b.svc.IsBlocked(ctx, a, other)
}

// Link-preview pool sizing. The queue is deliberately shallow and the enqueue is
// non-blocking: a burst of link-heavy messages should drop previews, never add
// latency to the sends that produced them.
const (
	linkPreviewWorkers   = 4
	linkPreviewQueueSize = 256
)

// scheduledSender delivers a due scheduled message through the live send path.
//
// It lives in the composition root because internal/features cannot import
// internal/chat: internal/push imports features (for notification overrides) and
// chat imports push, so a features to chat edge would close a cycle. This is the
// same reason guildGateway exists.
//
// Delivering through the real path is the whole point. The scheduler used to
// insert the row itself with no permission check at all, so a message scheduled
// while the author could post still landed after their access was revoked -- or
// after they were removed from the guild entirely.
type scheduledSender struct {
	chat *chat.Service
	dm   *dm.Service
}

// newScheduledSender builds the adapter satisfying features.ScheduledSender.
func newScheduledSender(chatService *chat.Service, dmService *dm.Service) *scheduledSender {
	return &scheduledSender{chat: chatService, dm: dmService}
}

// SendScheduledRoomMessage re-enters chat.SendMessage with the scheduling author
// as the actor and the reserved snowflake as the message id.
//
// Slow mode is bypassed deliberately: a scheduled message has already waited, and
// enforcing the cooldown would either drop it or, if it were rescheduled by the
// interval, loop forever.
func (s *scheduledSender) SendScheduledRoomMessage(ctx context.Context, m features.ScheduledSend) error {
	attachments := make([]chat.Attachment, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		attachments = append(attachments, chat.Attachment{
			URL: a.URL, Filename: a.Filename, ContentType: a.ContentType,
			Size: a.Size, Width: a.Width, Height: a.Height,
		})
	}

	_, err := s.chat.SendMessage(ctx, chat.SendMessageParams{
		RoomID:         m.RoomID.String(),
		Content:        m.Content,
		ReplyToID:      m.ReplyToID,
		MentionIDs:     m.MentionIDs,
		Attachments:    attachments,
		ActorID:        m.ActorID,
		PresetID:       m.MessageID,
		BypassSlowMode: true,
		StickerID:      m.StickerID,
	})
	return err
}

// SendScheduledDirectMessage delivers a scheduled DM through the live DM send
// path, so participation and blocking are re-checked at delivery time.
//
// That re-check is the point: between scheduling and delivery the author may have
// been blocked by the recipient, and an insert that skipped this would deliver a
// message the recipient has explicitly refused.
func (s *scheduledSender) SendScheduledDirectMessage(ctx context.Context, m features.ScheduledSend) error {
	attachments := make([]dm.DMAttachment, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		attachments = append(attachments, dm.DMAttachment{
			URL: a.URL, Filename: a.Filename, ContentType: a.ContentType,
			Size: a.Size, Width: a.Width, Height: a.Height,
		})
	}

	mentionIDs := make([]string, 0, len(m.MentionIDs))
	for _, id := range m.MentionIDs {
		mentionIDs = append(mentionIDs, id.String())
	}

	var replyTo string
	if m.ReplyToID != nil {
		replyTo = strconv.FormatInt(*m.ReplyToID, 10)
	}

	_, err := s.dm.SendMessage(ctx, dm.SendParams{
		ChannelID:      m.ChannelID.String(),
		Content:        m.Content,
		ReplyToID:      replyTo,
		Attachments:    attachments,
		MentionUserIDs: mentionIDs,
		ActorID:        m.ActorID,
		PresetID:       m.MessageID,
	})
	return err
}

// calendarPublisher translates the calendar service's transport-neutral event
// envelope into stream events and fans them out.
//
// internal/calendar deliberately does not import stream/v1: its oneof wrapper
// types are generated with unexported interfaces, so any package that builds one
// must be edited in lockstep with stream.proto. Keeping the translation here
// means the calendar package never has to be.
type calendarPublisher struct{ hub *events.Hub }

// PublishToUsers delivers ev to each recipient. Delivery is best-effort: a user
// with no live connection simply misses it, which is how the Hub already behaves.
// The calendar service has already filtered the recipient list on ViewEvents.
func (p calendarPublisher) PublishToUsers(_ context.Context, ids []uuid.UUID, ev *calendarv1.CalendarStreamEvent) {
	var out *streamv1.ServerEvent
	switch v := ev.GetPayload().(type) {
	case *calendarv1.CalendarStreamEvent_CalendarEventCreated:
		out = &streamv1.ServerEvent{Payload: &streamv1.ServerEvent_CalendarEventCreated{CalendarEventCreated: v.CalendarEventCreated}}
	case *calendarv1.CalendarStreamEvent_CalendarEventUpdated:
		out = &streamv1.ServerEvent{Payload: &streamv1.ServerEvent_CalendarEventUpdated{CalendarEventUpdated: v.CalendarEventUpdated}}
	case *calendarv1.CalendarStreamEvent_CalendarEventDeleted:
		out = &streamv1.ServerEvent{Payload: &streamv1.ServerEvent_CalendarEventDeleted{CalendarEventDeleted: v.CalendarEventDeleted}}
	case *calendarv1.CalendarStreamEvent_CalendarEventRsvpUpdated:
		out = &streamv1.ServerEvent{Payload: &streamv1.ServerEvent_CalendarEventRsvpUpdated{CalendarEventRsvpUpdated: v.CalendarEventRsvpUpdated}}
	case *calendarv1.CalendarStreamEvent_CalendarOccurrenceUpdated:
		out = &streamv1.ServerEvent{Payload: &streamv1.ServerEvent_CalendarOccurrenceUpdated{CalendarOccurrenceUpdated: v.CalendarOccurrenceUpdated}}
	case *calendarv1.CalendarStreamEvent_CalendarEventReminder:
		out = &streamv1.ServerEvent{Payload: &streamv1.ServerEvent_CalendarEventReminder{CalendarEventReminder: v.CalendarEventReminder}}
	default:
		return
	}
	out.EventId, out.CreatedAt = uuid.New().String(), timestamppb.Now()
	for _, id := range ids {
		p.hub.BroadcastToUser(id.String(), out)
	}
}

// taskEventSink translates the task service's transport-neutral events into
// stream events and fans them out.
//
// Same reasoning as calendarPublisher: internal/tasks does not import stream/v1,
// whose oneof wrappers would otherwise force it to change in lockstep with
// stream.proto. The task service resolves its own recipient list.
type taskEventSink struct{ hub *events.Hub }

// PublishToUser delivers one task event to one recipient, best-effort.
func (s taskEventSink) PublishToUser(_ context.Context, userID uuid.UUID, ev *tasksv1.TaskEvent) {
	out := &streamv1.ServerEvent{EventId: uuid.New().String(), CreatedAt: timestamppb.Now()}
	switch p := ev.Payload.(type) {
	case *tasksv1.TaskEvent_CardCreated:
		out.Payload = &streamv1.ServerEvent_TaskCardCreated{TaskCardCreated: p.CardCreated}
	case *tasksv1.TaskEvent_CardUpdated:
		out.Payload = &streamv1.ServerEvent_TaskCardUpdated{TaskCardUpdated: p.CardUpdated}
	case *tasksv1.TaskEvent_CardMoved:
		out.Payload = &streamv1.ServerEvent_TaskCardMoved{TaskCardMoved: p.CardMoved}
	case *tasksv1.TaskEvent_CardDeleted:
		out.Payload = &streamv1.ServerEvent_TaskCardDeleted{TaskCardDeleted: p.CardDeleted}
	case *tasksv1.TaskEvent_ColumnsUpdated:
		out.Payload = &streamv1.ServerEvent_TaskColumnsUpdated{TaskColumnsUpdated: p.ColumnsUpdated}
	case *tasksv1.TaskEvent_BoardUpdated:
		out.Payload = &streamv1.ServerEvent_TaskBoardUpdated{TaskBoardUpdated: p.BoardUpdated}
	case *tasksv1.TaskEvent_BoardDeleted:
		out.Payload = &streamv1.ServerEvent_TaskBoardDeleted{TaskBoardDeleted: p.BoardDeleted}
	default:
		return
	}
	s.hub.BroadcastToUser(userID.String(), out)
}

// guildWelcomeSender posts a guild's welcome message when someone joins.
//
// internal/guilds renders the text and decides whether to send; it deliberately
// does not decide the author, because that is a chat concern and guilds cannot
// import chat. The author is the guild owner: the one member guaranteed to hold
// SEND_MESSAGES in every channel, so a welcome cannot fail because the owner
// configured a channel the sender happens to be denied.
type guildWelcomeSender struct {
	chat   *chat.Service
	guilds *guilds.Repository
	logger *zap.Logger
}

// newGuildWelcomeSender builds the adapter satisfying guilds.WelcomeSender.
func newGuildWelcomeSender(chatService *chat.Service, repo *guilds.Repository, logger *zap.Logger) *guildWelcomeSender {
	return &guildWelcomeSender{chat: chatService, guilds: repo, logger: logger}
}

// SendWelcome posts content to channelID, mentioning the new member.
func (w *guildWelcomeSender) SendWelcome(ctx context.Context, guildID, channelID, userID uuid.UUID, content string) error {
	guild, err := w.guilds.GetByID(ctx, guildID)
	if err != nil {
		return err
	}
	_, err = w.chat.SendMessage(ctx, chat.SendMessageParams{
		RoomID:     channelID.String(),
		Content:    content,
		MentionIDs: []uuid.UUID{userID},
		ActorID:    guild.OwnerID,
	})
	return err
}

// reactionRoleBridge adapts roles.ReactionRoleService to chat's dispatcher
// interface.
//
// The two packages describe the same operation with their own types on purpose:
// chat must not import roles (roles already reaches into chat's concepts, so the
// reverse edge would be a cycle), and roles must not import chat. The translation
// is three field copies, and it lives here for the same reason every other
// cross-package edge in this file does.
type reactionRoleBridge struct{ svc *roles.ReactionRoleService }

// OnReactionAdded forwards a reaction to the role dispatcher.
func (b reactionRoleBridge) OnReactionAdded(ctx context.Context, channelID uuid.UUID, messageID int64, userID uuid.UUID, emoji string) (chat.ReactionRoleOutcome, error) {
	effect, err := b.svc.OnReactionAdded(ctx, channelID, messageID, userID, emoji)
	return toChatOutcome(effect), err
}

// OnReactionRemoved forwards a reaction removal to the role dispatcher.
func (b reactionRoleBridge) OnReactionRemoved(ctx context.Context, channelID uuid.UUID, messageID int64, userID uuid.UUID, emoji string) (chat.ReactionRoleOutcome, error) {
	effect, err := b.svc.OnReactionRemoved(ctx, channelID, messageID, userID, emoji)
	return toChatOutcome(effect), err
}

// toChatOutcome copies the stale-reaction list across the package boundary.
func toChatOutcome(effect roles.ReactionRoleEffect) chat.ReactionRoleOutcome {
	if len(effect.StaleReactions) == 0 {
		return chat.ReactionRoleOutcome{}
	}
	stale := make([]chat.StaleReaction, 0, len(effect.StaleReactions))
	for _, s := range effect.StaleReactions {
		stale = append(stale, chat.StaleReaction{
			ChannelID: s.ChannelID, MessageID: s.MessageID,
			UserID: s.UserID, Emoji: s.Emoji,
		})
	}
	return chat.ReactionRoleOutcome{StaleReactions: stale}
}

// automodModerator lets automod apply a timeout without writing guild_members
// itself.
//
// It deliberately does NOT re-check permissions: automod is the actor here, not a
// user acting through it, and routing an automatic action through a human
// permission check would make enforcement depend on whoever happened to trip the
// rule.
type automodModerator struct{ repo *guilds.Repository }

// TimeoutMember silences a member until the given deadline.
func (m automodModerator) TimeoutMember(ctx context.Context, guildID, userID uuid.UUID, until time.Time) error {
	return m.repo.SetMemberTimeout(ctx, guildID, userID, &until)
}

// guildChannelLister lets the guilds handler return a new guild's seeded
// channels without duplicating the channels package's proto mapper.
type guildChannelLister struct{ svc *channels.Service }

// ListForGuild returns the guild's channels in wire form.
func (l guildChannelLister) ListForGuild(ctx context.Context, guildID string) ([]*commonv1.Channel, error) {
	return l.svc.ListChannelsProto(ctx, guildID)
}
