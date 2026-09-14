package channels

import (
	"context"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// defaultVoiceBitrate mirrors the channels.bitrate column default. An explicit
// INSERT column list bypasses the DEFAULT, so a voice channel created with an
// unset bitrate would otherwise be stored as 0 and diverge from every backfilled
// row.
const defaultVoiceBitrate = 64000

// Service holds channel CRUD business logic: it enforces the permissions that
// govern channels, keeps the sidebar tree consistent, and broadcasts channel
// lifecycle events via the hub. cache may be nil, disabling per-user list
// invalidation; hub may be nil, disabling real-time fan-out.
//
// perms is the one dependency that is not optional: with no checker installed
// every method that reads or writes a channel is refused.
type Service struct {
	repo     *Repository
	hub      *events.Hub
	cache    *cache.AsidePattern
	perms    perms.Checker
	presence users.PresenceLookup
}

// NewService assembles the channels Service; a nil aside disables list cache
// invalidation and a nil hub disables event fan-out. The permission checker is
// installed separately with SetPermissionChecker.
func NewService(repo *Repository, hub *events.Hub, aside *cache.AsidePattern) *Service {
	return &Service{
		repo:  repo,
		hub:   hub,
		cache: aside,
	}
}

// SetPermissionChecker installs the permission checker this service authorizes
// through. The composition root must call it.
func (s *Service) SetPermissionChecker(c perms.Checker) { s.perms = c }

// checker returns the installed permission checker, or an error if there is none.
//
// Failing closed is deliberate and must stay that way. Channel visibility is the
// only thing keeping a private channel private, so a service that treated a
// missing checker as "no restrictions" would expose every private channel in
// every guild the moment someone forgot a line in the composition root — silently,
// and with no failing request to notice it by.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// bumpEpoch invalidates every cached permission decision for a guild, after a
// committed write that changed what overwrites exist in it. Creating or deleting a
// channel does exactly that: the channel's overwrite rows appear or cascade away,
// and a cached per-channel answer computed from the old set would outlive them by
// up to 30 seconds.
func (s *Service) bumpEpoch(ctx context.Context, guildID uuid.UUID) {
	if s.perms == nil {
		return
	}
	s.perms.BumpEpoch(ctx, guildID)
}

// caller returns the authenticated user id from ctx as both string and UUID.
// Every mutating method needs both forms — the string for hub routing and cache
// keys, the UUID for SQL — so they are parsed once here.
func (s *Service) caller(ctx context.Context) (string, uuid.UUID, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return "", uuid.Nil, errors.Unauthorized("user not authenticated")
	}

	userUUID, err := uuid.Parse(userID)
	if err != nil {
		return "", uuid.Nil, errors.BadRequest("invalid user id")
	}

	return userID, userUUID, nil
}

// requireGuildPerm fails unless the caller holds p across the guild. It is the
// gate for operations that have no channel to hang off yet (create, reorder) and
// for the manage-channel operations, which are guild-wide authority rather than
// per-channel: a member who may create channels may create them anywhere in the
// guild, so scoping the check to one channel would be a narrower claim than the
// operation makes.
func (s *Service) requireGuildPerm(ctx context.Context, guildID, userID uuid.UUID, p permissions.Bits) error {
	pc, err := s.checker()
	if err != nil {
		return err
	}
	return pc.RequireGuild(ctx, guildID, userID, p)
}

// requireChannelView loads a channel and fails unless the caller may see it.
//
// This is what makes a private channel private. The channel_members view answers
// only guild membership; VIEW_CHANNEL is resolved per channel, through @everyone,
// role overwrites and the member overwrite, and this is the only place that
// question is asked on a read path.
func (s *Service) requireChannelView(ctx context.Context, channelID, userID uuid.UUID) (*Channel, error) {
	pc, err := s.checker()
	if err != nil {
		return nil, err
	}

	ch, err := s.repo.GetByID(ctx, channelID)
	if err != nil {
		return nil, err
	}

	if err := pc.RequireChannel(ctx, channelID, userID, permissions.ViewChannel); err != nil {
		return nil, err
	}

	return ch, nil
}

// requireChannelManage loads a channel and fails unless the caller holds p in the
// guild that owns it. The channel has to be loaded first regardless — every caller
// needs it — so the guild id comes for free.
func (s *Service) requireChannelManage(ctx context.Context, channelID, userID uuid.UUID, p permissions.Bits) (*Channel, error) {
	ch, err := s.repo.GetByID(ctx, channelID)
	if err != nil {
		return nil, err
	}

	if err := s.requireGuildPerm(ctx, ch.GuildID, userID, p); err != nil {
		return nil, err
	}

	return ch, nil
}

// validType reports whether t is one of the six types the channels_type_valid
// CHECK accepts. Rejecting here turns a constraint violation into a 400.
func validType(t int16) bool {
	return t >= TypeText && t <= TypeForum
}

// resolveParent validates a requested parent category and returns it as a
// pointer suitable for Channel.ParentID.
//
// The composite foreign key already guarantees a parent is a category, but it
// cannot check that the parent lives in the same guild, and it reports failures
// as opaque constraint violations. Both checks happen here so callers get a
// BadRequest that names the problem.
func (s *Service) resolveParent(ctx context.Context, guildID uuid.UUID, childType int16, parentID string) (*uuid.UUID, error) {
	if parentID == "" {
		return nil, nil
	}

	if childType == TypeCategory {
		return nil, errors.BadRequest("categories cannot be nested")
	}

	parentUUID, err := uuid.Parse(parentID)
	if err != nil {
		return nil, errors.BadRequest("invalid parent id")
	}

	parent, err := s.repo.GetByID(ctx, parentUUID)
	if err != nil {
		return nil, errors.BadRequest("parent category not found")
	}
	if parent.GuildID != guildID {
		return nil, errors.BadRequest("parent category belongs to another guild")
	}
	if parent.Type != TypeCategory {
		return nil, errors.BadRequest("parent must be a category")
	}

	return &parentUUID, nil
}

// nextPosition returns the position a newly created channel should take: one past
// the highest position currently used in the guild, so a new channel lands at the
// bottom of the sidebar instead of colliding with an existing slot.
func nextPosition(existing []*Channel) int {
	highest := -1
	for _, ch := range existing {
		if ch.Position > highest {
			highest = ch.Position
		}
	}
	return highest + 1
}

// CreateChannel creates a channel in a guild. Requires MANAGE_CHANNELS. The
// channel is appended to the end of the sidebar; parentID (a category in the same
// guild) and region (voice only) are optional.
//
// On success every guild member with a live stream is subscribed to the new
// channel and told about it, and their cached channel-id lists are dropped so a
// reconnect sees the channel too.
func (s *Service) CreateChannel(
	ctx context.Context,
	guildID string,
	name string,
	chType int16,
	topic string,
	parentID string,
	region string,
) (*Channel, error) {
	userID, userUUID, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}

	guildUUID, err := uuid.Parse(guildID)
	if err != nil {
		return nil, errors.BadRequest("invalid guild id")
	}

	if name == "" {
		return nil, errors.BadRequest("name is required")
	}
	if !validType(chType) {
		return nil, errors.BadRequest("invalid channel type")
	}
	if region != "" && chType != TypeVoice {
		return nil, errors.BadRequest("region is only valid for voice channels")
	}

	if err := s.requireGuildPerm(ctx, guildUUID, userUUID, permissions.ManageChannels); err != nil {
		return nil, err
	}

	parent, err := s.resolveParent(ctx, guildUUID, chType, parentID)
	if err != nil {
		return nil, err
	}

	existing, err := s.repo.ListByGuild(ctx, guildUUID)
	if err != nil {
		return nil, errors.Internal("failed to load guild channels", err)
	}

	ch := &Channel{
		ID:        uuid.New(),
		GuildID:   guildUUID,
		Name:      name,
		Topic:     topic,
		Type:      chType,
		Position:  nextPosition(existing),
		ParentID:  parent,
		CreatedBy: userUUID,
		Region:    region,
		Bitrate:   defaultVoiceBitrate,
	}

	if err := s.repo.Create(ctx, ch); err != nil {
		return nil, errors.Internal("failed to create channel", err)
	}

	// A new channel is a new set of (empty) overwrites; nothing cached for this
	// guild was computed with it in mind.
	s.bumpEpoch(ctx, guildUUID)

	s.fanOutGuild(ctx, ch, &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_ChannelCreated{
			ChannelCreated: &streamv1.ChannelCreated{
				Channel: toProtoChannel(ch),
			},
		},
	}, true)

	// The creator may not have been reachable through the fan-out (no live
	// stream yet), so make their own subscription synchronous, mirroring how a
	// freshly created room used to behave.
	if s.hub != nil {
		s.hub.NotifyRoomJoinSync(userID, ch.ID.String())
	}

	return ch, nil
}

// GetChannel returns a channel by id. Requires VIEW_CHANNEL on that channel.
func (s *Service) GetChannel(ctx context.Context, channelID string) (*Channel, error) {
	_, userUUID, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}

	channelUUID, err := uuid.Parse(channelID)
	if err != nil {
		return nil, errors.BadRequest("invalid channel id")
	}

	return s.requireChannelView(ctx, channelUUID, userUUID)
}

// UpdateChannel applies partial updates (nil pointers leave a field unchanged; an
// empty name is ignored) to a channel. Requires MANAGE_CHANNELS.
//
// Bitrate and userLimit are rejected on non-voice channels rather than silently
// stored, so a client that sends them against a text channel learns it is
// confused. On success it broadcasts ChannelUpdated to the channel.
func (s *Service) UpdateChannel(
	ctx context.Context,
	channelID string,
	name *string,
	topic *string,
	nsfw *bool,
	archived *bool,
	slowModeInterval *int32,
	bitrate *int32,
	userLimit *int32,
) (*Channel, error) {
	_, userUUID, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}

	channelUUID, err := uuid.Parse(channelID)
	if err != nil {
		return nil, errors.BadRequest("invalid channel id")
	}

	ch, err := s.requireChannelManage(ctx, channelUUID, userUUID, permissions.ManageChannels)
	if err != nil {
		return nil, err
	}

	if (bitrate != nil || userLimit != nil) && !ch.IsVoice() {
		return nil, errors.BadRequest("bitrate and user_limit are only valid for voice channels")
	}

	if name != nil && *name != "" {
		ch.Name = *name
	}
	if topic != nil {
		ch.Topic = *topic
	}
	if nsfw != nil {
		ch.NSFW = *nsfw
	}
	if archived != nil {
		ch.Archived = *archived
	}
	if slowModeInterval != nil {
		if *slowModeInterval < 0 {
			return nil, errors.BadRequest("slow_mode_interval must not be negative")
		}
		ch.SlowModeInterval = int(*slowModeInterval)
	}
	if bitrate != nil {
		if *bitrate <= 0 {
			return nil, errors.BadRequest("bitrate must be positive")
		}
		ch.Bitrate = int(*bitrate)
	}
	if userLimit != nil {
		if *userLimit < 0 {
			return nil, errors.BadRequest("user_limit must not be negative")
		}
		ch.UserLimit = int(*userLimit)
	}

	if err := s.repo.Update(ctx, ch); err != nil {
		return nil, errors.Internal("failed to update channel", err)
	}

	s.broadcastToChannel(ch.ID.String(), &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_ChannelUpdated{
			ChannelUpdated: &streamv1.ChannelUpdated{
				Channel: toProtoChannel(ch),
			},
		},
	})

	return ch, nil
}

// DeleteChannel soft-deletes a channel. Requires MANAGE_CHANNELS.
//
// The ChannelDeleted broadcast happens before the per-user cache invalidation
// because the event is what removes the channel from a connected client's
// sidebar; the cache drop only matters for the next reconnect.
func (s *Service) DeleteChannel(ctx context.Context, channelID string) error {
	userID, userUUID, err := s.caller(ctx)
	if err != nil {
		return err
	}

	channelUUID, err := uuid.Parse(channelID)
	if err != nil {
		return errors.BadRequest("invalid channel id")
	}

	ch, err := s.requireChannelManage(ctx, channelUUID, userUUID, permissions.ManageChannels)
	if err != nil {
		return err
	}

	// Snapshot the members before the delete: afterwards the channel_members
	// view filters the row out and there is no way left to enumerate who needs
	// their cached channel list dropped.
	members, membersErr := s.repo.ListMembers(ctx, channelUUID)

	if err := s.repo.Delete(ctx, channelUUID); err != nil {
		return errors.Internal("failed to delete channel", err)
	}

	// The channel's overwrites are gone with it, so any cached decision that was
	// computed from them is now an answer about a channel that no longer exists.
	s.bumpEpoch(ctx, ch.GuildID)

	s.broadcastToChannel(channelID, &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_ChannelDeleted{
			ChannelDeleted: &streamv1.ChannelDeleted{
				ChannelId: channelID,
				GuildId:   ch.GuildID.String(),
				DeletedBy: userID,
			},
		},
	})

	if membersErr == nil {
		s.invalidateUserChannelLists(ctx, members)
	}

	return nil
}

// ListChannels returns the guild's channels the caller may see, in sidebar order.
//
// Every channel is filtered on VIEW_CHANNEL individually rather than the list
// being gated as a whole, because that is the only filtering that makes a private
// channel private: a member of the guild who has been denied one channel must not
// learn its name from the sidebar. A non-member holds no bits anywhere and so
// receives an empty list, which also means the endpoint is not an oracle for which
// guild ids exist.
//
// The cost is one permission resolution per channel. That is deliberate: the
// resolution order (@everyone, role overwrites, member overwrite) is implemented
// once, in internal/permissions, and a bulk SQL shortcut here would be a second
// implementation of the same rule — which is how the two come to disagree.
// Resolutions are cached per (channel, user), so the repeat cost falls on the
// first call after an epoch bump.
func (s *Service) ListChannels(ctx context.Context, guildID string) ([]*Channel, error) {
	_, userUUID, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}

	guildUUID, err := uuid.Parse(guildID)
	if err != nil {
		return nil, errors.BadRequest("invalid guild id")
	}

	pc, err := s.checker()
	if err != nil {
		return nil, err
	}

	channels, err := s.repo.ListByGuild(ctx, guildUUID)
	if err != nil {
		return nil, errors.Internal("failed to list channels", err)
	}

	visible := make([]*Channel, 0, len(channels))
	for _, ch := range channels {
		bits, err := pc.Channel(ctx, ch.ID, userUUID)
		if err != nil {
			return nil, err
		}
		if bits.Has(permissions.ViewChannel) {
			visible = append(visible, ch)
		}
	}

	return visible, nil
}

// ReorderChannels applies a batch of moves and returns the guild's channel list
// as it stands afterwards. Requires MANAGE_CHANNELS.
//
// Every referenced parent is validated before the transaction opens, so an
// invalid move is rejected without touching any row; the repository then applies
// the whole batch atomically. The event carries the full post-move list rather
// than the deltas, because a client that missed an earlier move cannot rebuild
// the tree from deltas alone.
func (s *Service) ReorderChannels(ctx context.Context, guildID string, moves []ChannelMove) ([]*Channel, error) {
	_, userUUID, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}

	guildUUID, err := uuid.Parse(guildID)
	if err != nil {
		return nil, errors.BadRequest("invalid guild id")
	}

	if len(moves) == 0 {
		return nil, errors.BadRequest("at least one move is required")
	}

	if err := s.requireGuildPerm(ctx, guildUUID, userUUID, permissions.ManageChannels); err != nil {
		return nil, err
	}

	current, err := s.repo.ListByGuild(ctx, guildUUID)
	if err != nil {
		return nil, errors.Internal("failed to load guild channels", err)
	}

	byID := make(map[uuid.UUID]*Channel, len(current))
	for _, ch := range current {
		byID[ch.ID] = ch
	}

	for _, mv := range moves {
		ch, ok := byID[mv.ChannelID]
		if !ok {
			return nil, errors.BadRequest("channel does not belong to this guild")
		}
		if mv.Position < 0 {
			return nil, errors.BadRequest("position must not be negative")
		}
		if mv.ParentID == nil {
			continue
		}
		if ch.Type == TypeCategory {
			return nil, errors.BadRequest("categories cannot be nested")
		}
		if *mv.ParentID == mv.ChannelID {
			return nil, errors.BadRequest("a channel cannot be its own parent")
		}
		parent, ok := byID[*mv.ParentID]
		if !ok || parent.Type != TypeCategory {
			return nil, errors.BadRequest("parent must be a category in this guild")
		}
	}

	if err := s.repo.Reorder(ctx, guildUUID, moves); err != nil {
		return nil, errors.Internal("failed to reorder channels", err)
	}

	updated, err := s.repo.ListByGuild(ctx, guildUUID)
	if err != nil {
		return nil, errors.Internal("failed to reload guild channels", err)
	}

	event := &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_ChannelReordered{
			ChannelReordered: &streamv1.ChannelReordered{
				GuildId:  guildID,
				Channels: toProtoChannels(updated),
			},
		},
	}

	if len(updated) > 0 {
		s.fanOutGuild(ctx, updated[0], event, false)
	}

	return updated, nil
}

// AttachVoiceServer pins a voice channel to a media server and returns the
// refreshed channel. Requires MANAGE_VOICE_SERVER — a separate bit from
// MANAGE_CHANNELS because choosing which media server carries a guild's audio is
// infrastructure, not sidebar administration. Voice channels only: attaching a
// server to a text channel would create a room the SFU can never be told about.
func (s *Service) AttachVoiceServer(ctx context.Context, channelID string, voiceServerID string) (*Channel, error) {
	_, userUUID, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}

	channelUUID, err := uuid.Parse(channelID)
	if err != nil {
		return nil, errors.BadRequest("invalid channel id")
	}

	serverUUID, err := uuid.Parse(voiceServerID)
	if err != nil {
		return nil, errors.BadRequest("invalid voice server id")
	}

	ch, err := s.requireChannelManage(ctx, channelUUID, userUUID, permissions.ManageVoiceServer)
	if err != nil {
		return nil, err
	}

	if !ch.IsVoice() {
		return nil, errors.BadRequest("channel is not a voice channel")
	}

	if err := s.repo.AssignVoiceServer(ctx, channelUUID, serverUUID); err != nil {
		return nil, errors.Internal("failed to assign voice server", err)
	}

	updated, err := s.repo.GetByID(ctx, channelUUID)
	if err != nil {
		return nil, err
	}

	s.broadcastToChannel(channelID, &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_ChannelUpdated{
			ChannelUpdated: &streamv1.ChannelUpdated{
				Channel: toProtoChannel(updated),
			},
		},
	})

	return updated, nil
}

// SetChannelSlowMode sets a channel's per-message cooldown (0 disables it) and
// returns the refreshed channel. Requires MANAGE_CHANNELS. Categories are
// rejected because no message is ever posted to one.
func (s *Service) SetChannelSlowMode(ctx context.Context, channelID string, seconds int) (*Channel, error) {
	_, userUUID, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}

	channelUUID, err := uuid.Parse(channelID)
	if err != nil {
		return nil, errors.BadRequest("invalid channel id")
	}

	if seconds < 0 {
		return nil, errors.BadRequest("seconds must not be negative")
	}

	ch, err := s.requireChannelManage(ctx, channelUUID, userUUID, permissions.ManageChannels)
	if err != nil {
		return nil, err
	}

	if ch.Type == TypeCategory {
		return nil, errors.BadRequest("slow mode does not apply to categories")
	}

	if err := s.repo.SetSlowMode(ctx, channelUUID, seconds); err != nil {
		return nil, errors.Internal("failed to set slow mode", err)
	}

	updated, err := s.repo.GetByID(ctx, channelUUID)
	if err != nil {
		return nil, err
	}

	s.broadcastToChannel(channelID, &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_ChannelUpdated{
			ChannelUpdated: &streamv1.ChannelUpdated{
				Channel: toProtoChannel(updated),
			},
		},
	})

	return updated, nil
}

// broadcastToChannel delivers a channel-scoped event to everyone subscribed to
// that channel, matching how the rooms service published room events.
func (s *Service) broadcastToChannel(channelID string, event *streamv1.ServerEvent) {
	if s.hub == nil {
		return
	}
	s.hub.BroadcastToRoom(channelID, event)
}

// fanOutGuild delivers a guild-scoped event to every member of the guild that
// anchor belongs to, and optionally subscribes them to anchor first.
//
// It cannot use BroadcastToRoom: the hub only knows channel subscriptions, so a
// guild-wide event addressed to one channel would miss members who are not
// subscribed to it, and addressing every channel in turn would deliver the same
// event several times to anyone subscribed to more than one. Per-user delivery is
// exactly-once.
//
// The member list is read from channel_members via anchor, which resolves through
// the anchor's guild_id and therefore yields the whole guild.
func (s *Service) fanOutGuild(ctx context.Context, anchor *Channel, event *streamv1.ServerEvent, subscribe bool) {
	members, err := s.repo.ListMembers(ctx, anchor.ID)
	if err != nil {
		return
	}

	if s.hub != nil {
		channelID := anchor.ID.String()
		for _, m := range members {
			userID := m.UserID.String()
			if subscribe {
				s.hub.Subscribe(userID, channelID)
			}
			s.hub.BroadcastToUser(userID, event)
		}
	}

	if subscribe {
		s.invalidateUserChannelLists(ctx, members)
	}
}

// invalidateUserChannelLists drops the cached channel-id list of every member, so
// that a client reconnecting after a channel was added or removed auto-subscribes
// to the current set rather than a stale one. The key is shared with
// internal/events/hub.go; see userChannelsCacheKey.
func (s *Service) invalidateUserChannelLists(ctx context.Context, members []*Member) {
	if s.cache == nil || len(members) == 0 {
		return
	}

	keys := make([]string, 0, len(members))
	for _, m := range members {
		keys = append(keys, userChannelsCacheKey(m.UserID.String()))
	}
	_ = s.cache.Invalidate(ctx, keys...)
}
