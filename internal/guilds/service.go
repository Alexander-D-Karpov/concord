package guilds

import (
	"context"
	"fmt"
	"time"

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

// Service holds the guild business logic: guild CRUD and discovery, member
// management, moderation, and settings. It enforces every authorization rule in
// this package — handlers do input validation only.
//
// cache may be nil, disabling the per-user guild-list cache; hub may be nil,
// disabling event fan-out; audit may be nil, disabling the moderation audit
// trail (see SetAuditLogger).
//
// perms is the one dependency that is NOT optional: with no checker installed
// every permission-gated method is refused. See SetPermissionChecker.
type Service struct {
	repo     *Repository
	hub      *events.Hub
	cache    *cache.AsidePattern
	audit    AuditLogger
	voice    VoiceEvictor
	presence users.PresenceLookup
	perms    perms.Checker

	// The two onboarding collaborators (see onboarding.go). roleAuth is nil until
	// SetRoleAuthority is called, which refuses every auto-role and screening
	// grant rather than performing one unchecked; welcome is nil until
	// SetWelcomeSender is called, which silently sends no welcome messages.
	roleAuth RoleAuthority
	welcome  WelcomeSender
}

// NewService assembles the guilds Service; a nil aside disables list caching and
// a nil hub disables event emission. The audit sink is installed separately with
// SetAuditLogger, so that a caller who only needs the domain logic — a test, a
// migration tool — need not construct one.
//
// The permission checker is installed the same way, with SetPermissionChecker,
// and until it is the service denies every permission-gated call.
func NewService(repo *Repository, hub *events.Hub, aside *cache.AsidePattern) *Service {
	return &Service{
		repo:  repo,
		hub:   hub,
		cache: aside,
	}
}

// SetPermissionChecker installs the permission checker every authorization
// decision in this package runs through. The composition root must call it.
//
// It is a setter rather than a constructor argument because the checker and this
// service are wired at different points, but the consequence of forgetting is
// deliberately harsh: see checker.
func (s *Service) SetPermissionChecker(c perms.Checker) { s.perms = c }

// checker returns the installed permission checker, or an error if there is none.
//
// An unwired checker denies everything. The alternative — treating "no checker" as
// "no restrictions" — turns a wiring mistake in the composition root into a total,
// silent authorization bypass, which is the worst failure this package can have. A
// guild that refuses to be administered is a visible, reported outage; a guild
// anyone can delete is not.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// bumpEpoch invalidates every cached permission decision for a guild.
//
// It must be called after a committed write that can change somebody's effective
// permissions — a join, a departure, a kick, a ban, an ownership transfer, a guild
// delete — because the checker caches its answers for up to 30 seconds and would
// otherwise keep honoring authority the member no longer has. Bumping before the
// commit would be worse than not bumping: a concurrent reader could repopulate the
// new epoch from the pre-commit rows.
func (s *Service) bumpEpoch(ctx context.Context, guildID uuid.UUID) {
	if s.perms == nil {
		return
	}
	s.perms.BumpEpoch(ctx, guildID)
}

// Preview is the public, unauthenticated view of a guild: the subset of fields
// safe to hand to someone who is not a member. It exists as its own type so a
// field added to Guild cannot silently leak through the public endpoints — a new
// field has to be copied here deliberately.
type Preview struct {
	ID            uuid.UUID
	Name          string
	Description   string
	IconURL       *string
	BannerURL     *string
	MemberCount   int
	IsPublic      bool
	DiscoveryTags []string
}

// toPreview projects a Guild onto its publicly visible fields.
func toPreview(g *Guild) *Preview {
	return &Preview{
		ID:            g.ID,
		Name:          g.Name,
		Description:   g.Description,
		IconURL:       g.IconURL,
		BannerURL:     g.BannerURL,
		MemberCount:   g.MemberCount,
		IsPublic:      g.IsPublic,
		DiscoveryTags: g.DiscoveryTags,
	}
}

// userGuildsCacheKey is the cache key for a user's guild list.
func userGuildsCacheKey(userID string) string {
	return fmt.Sprintf("u:%s:guilds", userID)
}

// callerID returns the authenticated caller's UUID, or Unauthorized when the
// request carries no identity.
func callerID(ctx context.Context) (uuid.UUID, error) {
	raw := interceptor.GetUserID(ctx)
	if raw == "" {
		return uuid.Nil, errors.Unauthorized("user not authenticated")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid user id")
	}
	return id, nil
}

// parseGuildID parses a guild id from the wire.
func parseGuildID(guildID string) (uuid.UUID, error) {
	id, err := uuid.Parse(guildID)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid guild id")
	}
	return id, nil
}

// parseUserID parses a target user id from the wire.
func parseUserID(userID string) (uuid.UUID, error) {
	id, err := uuid.Parse(userID)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid user id")
	}
	return id, nil
}

// callerCtx is the resolved authorization state of one request: the guild and the
// caller's membership in it.
type callerCtx struct {
	guild  *Guild
	member *Member
}

// resolve loads the guild and the caller's membership, mapping a missing
// membership to Forbidden rather than NotFound so a non-member cannot probe which
// guild ids exist.
func (s *Service) resolve(ctx context.Context, guildID string) (*callerCtx, error) {
	guildUUID, err := parseGuildID(guildID)
	if err != nil {
		return nil, err
	}

	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	guild, err := s.repo.GetByID(ctx, guildUUID)
	if err != nil {
		return nil, err
	}

	member, err := s.repo.GetMember(ctx, guildUUID, userUUID)
	if err != nil {
		if errors.IsNotFound(err) {
			return nil, errors.Forbidden("not a member of this guild")
		}
		return nil, errors.Internal("failed to check membership", err)
	}

	return &callerCtx{guild: guild, member: member}, nil
}

// requirePerm resolves the request and rejects callers who lack p guild-wide. The
// Forbidden error names the missing bits, which is the checker's doing — "you
// cannot do that" leaves an operator guessing which half of a compound
// requirement failed.
func (s *Service) requirePerm(ctx context.Context, guildID string, p permissions.Bits) (*callerCtx, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return nil, err
	}

	pc, err := s.checker()
	if err != nil {
		return nil, err
	}
	if err := pc.RequireGuild(ctx, cc.guild.ID, cc.member.UserID, p); err != nil {
		return nil, err
	}

	return cc, nil
}

// requireOwner resolves the request and rejects everyone but the guild owner.
//
// Deleting a guild and giving it away are deliberately NOT permissions. There is
// no bit that can be granted for them, not even to an administrator, because both
// are irreversible from the point of view of every other member and the owner is
// the only person with standing to make them.
func (s *Service) requireOwner(ctx context.Context, guildID, action string) (*callerCtx, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return nil, err
	}
	if cc.member.UserID != cc.guild.OwnerID {
		return nil, errors.Forbidden("only the guild owner can " + action)
	}
	return cc, nil
}

// requireTarget resolves a moderation request against a target user: the caller
// must hold p guild-wide, the target must be a member, the target must not be the
// owner, and the caller must outrank the target strictly.
//
// The hierarchy check is separate from the permission check on purpose. Holding
// KickMembers says the member may kick; it does not say whom. Strict inequality
// then stops a moderator acting on a peer or a superior, and stops anyone acting
// on themselves — for which Leave, not Kick, is the right verb. Positions come
// from Checker.TopRolePosition, which reports the owner as math.MaxInt32; the
// explicit owner check below is therefore redundant with it and kept anyway,
// because "cannot act on the guild owner" is a far better answer than "equal or
// higher rank" for the one case every operator eventually tries.
func (s *Service) requireTarget(
	ctx context.Context,
	guildID, userID string,
	p permissions.Bits,
	action string,
) (*callerCtx, *Member, error) {
	cc, err := s.requirePerm(ctx, guildID, p)
	if err != nil {
		return nil, nil, err
	}

	targetUUID, err := parseUserID(userID)
	if err != nil {
		return nil, nil, err
	}

	target, err := s.repo.GetMember(ctx, cc.guild.ID, targetUUID)
	if err != nil {
		return nil, nil, err
	}

	if target.UserID == cc.guild.OwnerID {
		return nil, nil, errors.Forbidden("cannot " + action + " the guild owner")
	}

	if err := s.requireOutranks(ctx, cc.guild.ID, cc.member.UserID, target.UserID, action); err != nil {
		return nil, nil, err
	}

	return cc, target, nil
}

// requireOutranks fails unless actor's top role position is STRICTLY above
// target's. Equality is a failure, not a pass: two members at the same position
// have the same authority, and letting either act on the other would make the
// outcome a race rather than a rule.
func (s *Service) requireOutranks(ctx context.Context, guildID, actor, target uuid.UUID, action string) error {
	pc, err := s.checker()
	if err != nil {
		return err
	}

	actorPos, err := pc.TopRolePosition(ctx, guildID, actor)
	if err != nil {
		return err
	}
	targetPos, err := pc.TopRolePosition(ctx, guildID, target)
	if err != nil {
		return err
	}

	if actorPos <= targetPos {
		return errors.Forbidden("cannot " + action + " a member of equal or higher rank")
	}
	return nil
}

// CreateGuild creates a guild owned by the caller, with the caller as its first
// member and an @everyone role carrying permissions.DefaultEveryone — all written
// in one transaction by the repository, since a guild whose owner is not a member
// cannot be administered and a guild without @everyone grants nobody anything.
//
// It deliberately creates no channels: channels live in another package, and the
// caller (the composition root wiring the CreateGuild RPC) seeds them.
func (s *Service) CreateGuild(ctx context.Context, name, description string, isPublic bool, region *string) (*Guild, error) {
	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	if name == "" {
		return nil, errors.BadRequest("name is required")
	}

	g := &Guild{
		ID:             uuid.New(),
		Name:           name,
		Description:    description,
		OwnerID:        userUUID,
		IsPublic:       isPublic,
		AFKTimeoutSecs: defaultAFKTimeoutSecs,
	}
	if region != nil {
		g.Region = *region
	}

	if err := s.repo.Create(ctx, g); err != nil {
		return nil, errors.Internal("failed to create guild", err)
	}

	if s.cache != nil {
		_ = s.cache.Invalidate(ctx, userGuildsCacheKey(userUUID.String()))
	}

	if s.hub != nil {
		s.hub.BroadcastToUser(userUUID.String(), stamp(&streamv1.ServerEvent{Payload: &streamv1.ServerEvent_GuildCreated{
			GuildCreated: &streamv1.GuildCreated{Guild: toProtoGuild(g)},
		}}))
	}

	return g, nil
}

// defaultAFKTimeoutSecs mirrors the guilds.afk_timeout_secs column default, so a
// guild created through this service and one created by a raw INSERT agree.
const defaultAFKTimeoutSecs = 300

// GetGuild returns a guild the caller is a member of. Non-members get Forbidden;
// the unauthenticated view is GetGuildPreview.
func (s *Service) GetGuild(ctx context.Context, guildID string) (*Guild, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return nil, err
	}
	return cc.guild, nil
}

// UpdateGuild applies partial updates (a nil pointer leaves a field unchanged) and
// broadcasts GuildUpdated. Requires MANAGE_GUILD.
//
// An empty name is ignored rather than rejected, matching the rooms behavior the
// clients already rely on; the channel-pointer fields accept an empty string to
// mean "clear the pointer", which is the only way to unset them.
func (s *Service) UpdateGuild(
	ctx context.Context,
	guildID string,
	name, description *string,
	isPublic *bool,
	iconURL, bannerURL, discoverySummary *string,
	systemChannelID, rulesChannelID, afkChannelID *string,
) (*Guild, error) {
	cc, err := s.requirePerm(ctx, guildID, permissions.ManageGuild)
	if err != nil {
		return nil, err
	}

	g := cc.guild
	if name != nil && *name != "" {
		g.Name = *name
	}
	if description != nil {
		g.Description = *description
	}
	if isPublic != nil {
		g.IsPublic = *isPublic
	}
	if iconURL != nil {
		g.IconURL = optionalString(*iconURL)
	}
	if bannerURL != nil {
		g.BannerURL = optionalString(*bannerURL)
	}
	if discoverySummary != nil {
		g.DiscoverySummary = *discoverySummary
	}
	// Each of these must name a channel of THIS guild. The columns are plain
	// foreign keys to channels(id) with no guild predicate, so without this check
	// an admin could point their system, rules or AFK channel at a channel in a
	// guild they have no rights in -- and the welcome poster, which sends as the
	// guild owner, would then post there.
	if systemChannelID != nil {
		if g.SystemChannelID, err = optionalUUID(*systemChannelID, "system_channel_id"); err != nil {
			return nil, err
		}
		if err := s.requireOwnChannel(ctx, g.ID, g.SystemChannelID); err != nil {
			return nil, err
		}
	}
	if rulesChannelID != nil {
		if g.RulesChannelID, err = optionalUUID(*rulesChannelID, "rules_channel_id"); err != nil {
			return nil, err
		}
		if err := s.requireOwnChannel(ctx, g.ID, g.RulesChannelID); err != nil {
			return nil, err
		}
	}
	if afkChannelID != nil {
		if g.AFKChannelID, err = optionalUUID(*afkChannelID, "afk_channel_id"); err != nil {
			return nil, err
		}
		if err := s.requireOwnChannel(ctx, g.ID, g.AFKChannelID); err != nil {
			return nil, err
		}
	}

	if err := s.repo.Update(ctx, g); err != nil {
		return nil, errors.Internal("failed to update guild", err)
	}

	s.broadcastToGuild(ctx, g.ID, stamp(&streamv1.ServerEvent{Payload: &streamv1.ServerEvent_GuildUpdated{
		GuildUpdated: &streamv1.GuildUpdated{Guild: toProtoGuild(g)},
	}}))

	return g, nil
}

// optionalString maps "" to a nil pointer, which is how the nullable url columns
// spell "unset".
func optionalString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// optionalUUID parses a channel-pointer field, treating "" as "clear it".
func optionalUUID(v, field string) (*uuid.UUID, error) {
	if v == "" {
		return nil, nil
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return nil, errors.BadRequest("invalid " + field)
	}
	return &id, nil
}

// DeleteGuild soft-deletes a guild and broadcasts GuildDeleted to its members.
// Owner-only: there is no permission bit for it, by design (see requireOwner).
//
// The event is fanned out before the members' caches are dropped, because after
// the delete the membership rows are still there — a soft delete stays reversible.
func (s *Service) DeleteGuild(ctx context.Context, guildID string) error {
	cc, err := s.requireOwner(ctx, guildID, "delete this guild")
	if err != nil {
		return err
	}

	if err := s.repo.Delete(ctx, cc.guild.ID); err != nil {
		return errors.Internal("failed to delete guild", err)
	}

	// A deleted guild resolves to NotFound, so every cached decision about it is
	// now an answer to a question that no longer exists.
	s.bumpEpoch(ctx, cc.guild.ID)

	s.invalidateGuildLists(ctx, cc.guild.ID)

	s.broadcastToGuild(ctx, cc.guild.ID, stamp(&streamv1.ServerEvent{Payload: &streamv1.ServerEvent_GuildDeleted{
		GuildDeleted: &streamv1.GuildDeleted{
			GuildId:   cc.guild.ID.String(),
			DeletedBy: cc.member.UserID.String(),
		},
	}}))

	// The audit row outlives the guild — audit_log holds ids as bare TEXT with no
	// foreign key exactly so that "who deleted this" stays answerable afterwards.
	s.auditGuildAction(ctx, cc.guild.ID, cc.member.UserID, AuditGuildDelete,
		map[string]interface{}{"name": cc.guild.Name})

	return nil
}

// ListMyGuilds returns the caller's guilds, read-through cached under
// "u:<user>:guilds" for 30s and falling back to a direct repo query on cache miss
// or error.
func (s *Service) ListMyGuilds(ctx context.Context) ([]*Guild, error) {
	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	const ttl = 30 * time.Second
	key := userGuildsCacheKey(userUUID.String())

	if s.cache != nil {
		v, err := s.cache.GetOrLoad(ctx, key, ttl, func() (interface{}, error) {
			return s.repo.ListForUser(ctx, userUUID)
		})
		if err == nil {
			if guilds, ok := v.([]*Guild); ok {
				return guilds, nil
			}
		}
	}

	return s.repo.ListForUser(ctx, userUUID)
}

// GetGuildPreview returns the public view of a guild, looked up by id or by vanity
// url (exactly one must be given). It requires no authentication.
//
// A non-public guild is previewable on purpose: the preview is what an invite link
// shows before someone decides to join, and a private guild is exactly the case
// where that matters. Only the Preview fields are exposed, and discovery — the
// endpoint that enumerates guilds nobody pointed you at — is filtered to public
// ones.
func (s *Service) GetGuildPreview(ctx context.Context, guildID, vanityURL string) (*Preview, error) {
	switch {
	case guildID != "" && vanityURL != "":
		return nil, errors.BadRequest("provide either guild_id or vanity_url, not both")
	case guildID != "":
		id, err := parseGuildID(guildID)
		if err != nil {
			return nil, err
		}
		g, err := s.repo.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		return toPreview(g), nil
	case vanityURL != "":
		g, err := s.repo.GetByVanity(ctx, vanityURL)
		if err != nil {
			return nil, err
		}
		return toPreview(g), nil
	default:
		return nil, errors.BadRequest("guild_id or vanity_url is required")
	}
}

// DiscoverGuilds returns a page of the public discovery directory, newest-largest
// first, and the cursor for the next page ("" when the last page was returned). It
// requires no authentication and never returns a private or deleted guild.
func (s *Service) DiscoverGuilds(ctx context.Context, query string, tags []string, limit int, cursor string) ([]*Preview, string, error) {
	memberCount, id, err := decodeDiscoverCursor(cursor)
	if err != nil {
		return nil, "", err
	}

	guilds, err := s.repo.Discover(ctx, query, tags, limit, memberCount, id)
	if err != nil {
		return nil, "", errors.Internal("failed to search guilds", err)
	}

	previews := make([]*Preview, len(guilds))
	for i, g := range guilds {
		previews[i] = toPreview(g)
	}

	// A short page means the directory is exhausted; a full page hands back the
	// last row as the keyset cursor.
	next := ""
	if len(guilds) > 0 && len(guilds) == effectiveLimit(limit) {
		last := guilds[len(guilds)-1]
		next = encodeDiscoverCursor(last.MemberCount, last.ID)
	}

	return previews, next, nil
}

// effectiveLimit mirrors the clamping Repository.Discover applies, so the caller
// can tell a full page from a short one.
func effectiveLimit(limit int) int {
	if limit <= 0 {
		return defaultPageSize
	}
	if limit > maxPageSize {
		return maxPageSize
	}
	return limit
}

// encodeDiscoverCursor packs the keyset position (member count, id) into the
// opaque cursor string the wire carries.
func encodeDiscoverCursor(memberCount int, id uuid.UUID) string {
	return fmt.Sprintf("%d.%s", memberCount, id)
}

// decodeDiscoverCursor unpacks a cursor produced by encodeDiscoverCursor. An empty
// cursor means "first page" and yields two nils.
func decodeDiscoverCursor(cursor string) (*int, *uuid.UUID, error) {
	if cursor == "" {
		return nil, nil, nil
	}

	var (
		memberCount int
		rawID       string
	)
	if _, err := fmt.Sscanf(cursor, "%d.%s", &memberCount, &rawID); err != nil {
		return nil, nil, errors.BadRequest("invalid cursor")
	}

	id, err := uuid.Parse(rawID)
	if err != nil {
		return nil, nil, errors.BadRequest("invalid cursor")
	}

	return &memberCount, &id, nil
}

// LeaveGuild removes the caller from a guild and broadcasts MemberRemoved.
//
// The owner may not leave. guilds.owner_id is NOT NULL and every authorization
// path — including the rank order that makes the owner un-kickable — assumes it
// names a live member; an owner walking out would leave a guild whose top rank
// belongs to someone who is not there. They must transfer ownership first.
func (s *Service) LeaveGuild(ctx context.Context, guildID string) error {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return err
	}

	if cc.member.UserID == cc.guild.OwnerID {
		return errors.BadRequest("the guild owner cannot leave; transfer ownership first")
	}

	return s.removeMember(ctx, cc.guild.ID, cc.member.UserID)
}

// AddMember is the shared join path: it enforces the guild's ban list and member
// cap, adds the membership, drops the user's cached guild list, and broadcasts
// MemberJoined.
//
// It performs no authorization of its own — the decision that this user may join
// belongs to whoever holds the invite (a different package). What it does enforce
// is guild state that an invite cannot know about: a banned user must not be able
// to walk back in through a still-valid invite, and the member cap must hold even
// when two invites are accepted at the same instant, which is why the capped path
// goes through AddMemberIfBelowCap's row lock rather than a check-then-insert.
//
// It exists here so the join event and the cache invalidation have exactly one
// implementation, shared by every caller that can add a member.
func (s *Service) AddMember(ctx context.Context, guildID, userID uuid.UUID) error {
	banned, err := s.repo.IsBanned(ctx, guildID, userID)
	if err != nil {
		return errors.Internal("failed to check ban status", err)
	}
	if banned {
		return errors.Forbidden("you are banned from this guild")
	}

	settings, err := s.repo.GetSettings(ctx, guildID)
	if err != nil {
		return errors.Internal("failed to load guild settings", err)
	}

	if settings.MemberCap > 0 {
		added, err := s.repo.AddMemberIfBelowCap(ctx, guildID, userID, settings.MemberCap)
		if err != nil {
			return errors.Internal("failed to add member", err)
		}
		if !added {
			return errors.Forbidden("guild is full")
		}
	} else if err := s.repo.AddMember(ctx, guildID, userID); err != nil {
		return errors.Internal("failed to add member", err)
	}

	// Membership is the gate the resolver checks first: a cached "not a member,
	// zero bits" from a moment ago would keep the new member locked out.
	s.bumpEpoch(ctx, guildID)

	if s.cache != nil {
		_ = s.cache.Invalidate(ctx, userGuildsCacheKey(userID.String()))
	}

	member, err := s.repo.GetMember(ctx, guildID, userID)
	if err != nil {
		return err
	}

	s.broadcastToGuild(ctx, guildID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_MemberJoined{
			MemberJoined: &streamv1.MemberJoined{Member: toProtoMember(member)},
		},
	}))

	// The guild's arrival flow — auto-roles and the welcome message — runs last
	// and never fails the join: the membership row has committed and MemberJoined
	// has gone out, so there is nothing left to roll back. See applyOnboarding.
	s.applyOnboarding(ctx, guildID, userID)

	return nil
}

// removeMember deletes a membership, drops the user's cached guild list, and
// broadcasts MemberRemoved. It is the single exit path shared by LeaveGuild and
// KickMember, so the two can never drift on cache or event handling.
func (s *Service) removeMember(ctx context.Context, guildID, userID uuid.UUID) error {
	if err := s.repo.RemoveMember(ctx, guildID, userID); err != nil {
		return err
	}

	// Losing membership loses every permission, so the cached decisions have to go
	// before anything else: they are what an in-flight request would still be
	// authorized by.
	s.bumpEpoch(ctx, guildID)

	// Losing membership must also lose live voice, or a kicked user keeps hearing
	// the call they were removed from.
	s.evictFromVoice(ctx, guildID, userID)

	if s.cache != nil {
		_ = s.cache.Invalidate(ctx, userGuildsCacheKey(userID.String()))
	}

	ev := stamp(&streamv1.ServerEvent{Payload: &streamv1.ServerEvent_MemberRemoved{
		MemberRemoved: &streamv1.MemberRemoved{
			GuildId: guildID.String(),
			UserId:  userID.String(),
		},
	}})
	s.broadcastToGuild(ctx, guildID, ev)
	if s.hub != nil {
		// The removed member is no longer in the fan-out set, so tell them directly.
		s.hub.BroadcastToUser(userID.String(), ev)
	}

	return nil
}

// TransferOwnership hands a guild to another member. Owner-only, and not a
// permission: an administrator cannot give away a guild that is not theirs. The
// new owner must already be a member, so ownership can never point at a
// non-member.
//
// Nobody is promoted and nobody is demoted. The resolver already grants the owner
// every permission and ranks them above every role, so the transfer of owner_id is
// the whole of the authority change; the previous owner keeps exactly the roles
// they were holding, which for a guild founder is usually none.
func (s *Service) TransferOwnership(ctx context.Context, guildID, newOwnerID string) (*Guild, error) {
	cc, err := s.requireOwner(ctx, guildID, "transfer ownership")
	if err != nil {
		return nil, err
	}

	newOwnerUUID, err := parseUserID(newOwnerID)
	if err != nil {
		return nil, err
	}

	if newOwnerUUID == cc.guild.OwnerID {
		return nil, errors.BadRequest("already the owner of this guild")
	}

	if _, err := s.repo.GetMember(ctx, cc.guild.ID, newOwnerUUID); err != nil {
		if errors.IsNotFound(err) {
			return nil, errors.BadRequest("the new owner must already be a member of the guild")
		}
		return nil, errors.Internal("failed to check membership", err)
	}

	if err := s.repo.TransferOwnership(ctx, cc.guild.ID, newOwnerUUID); err != nil {
		return nil, err
	}

	// Two members' effective permissions just changed at once: the new owner gains
	// everything and the old one drops to whatever their roles say.
	s.bumpEpoch(ctx, cc.guild.ID)

	guild, err := s.repo.GetByID(ctx, cc.guild.ID)
	if err != nil {
		return nil, err
	}

	s.broadcastToGuild(ctx, guild.ID, stamp(&streamv1.ServerEvent{Payload: &streamv1.ServerEvent_GuildUpdated{
		GuildUpdated: &streamv1.GuildUpdated{Guild: toProtoGuild(guild)},
	}}))

	// Targeted at the new owner rather than the guild: the interesting question a
	// reader asks of this entry is "who received it".
	s.auditMemberAction(ctx, guild.ID, cc.member.UserID, newOwnerUUID, AuditGuildOwnershipTransfer,
		map[string]interface{}{"previous_owner_id": cc.guild.OwnerID.String()})

	return guild, nil
}

// ListGuildMembers returns a page of the guild's members plus the cursor for the
// next page ("" when exhausted). Members only.
func (s *Service) ListGuildMembers(ctx context.Context, guildID string, limit int, cursor string) ([]*Member, string, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return nil, "", err
	}

	var after *uuid.UUID
	if cursor != "" {
		id, err := uuid.Parse(cursor)
		if err != nil {
			return nil, "", errors.BadRequest("invalid cursor")
		}
		after = &id
	}

	members, err := s.repo.ListMembers(ctx, cc.guild.ID, limit, after)
	if err != nil {
		return nil, "", errors.Internal("failed to list members", err)
	}

	next := ""
	if len(members) > 0 && len(members) == effectiveLimit(limit) {
		next = members[len(members)-1].UserID.String()
	}

	for _, m := range members {
		s.resolveMemberStatus(m)
	}

	return members, next, nil
}

// GetGuildMember returns one member's record. Members only.
func (s *Service) GetGuildMember(ctx context.Context, guildID, userID string) (*Member, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return nil, err
	}

	targetUUID, err := parseUserID(userID)
	if err != nil {
		return nil, err
	}

	member, err := s.repo.GetMember(ctx, cc.guild.ID, targetUUID)
	if err != nil {
		return nil, err
	}
	s.resolveMemberStatus(member)
	return member, nil
}

// KickMember removes a member from a guild without banning them — they may rejoin
// through a new invite. Requires KICK_MEMBERS, and the caller must outrank the
// target. reason is recorded on the audit entry, which is the only place a kick
// leaves a trace: the membership row is gone.
func (s *Service) KickMember(ctx context.Context, guildID, userID, reason string) error {
	cc, target, err := s.requireTarget(ctx, guildID, userID, permissions.KickMembers, "kick")
	if err != nil {
		return err
	}

	if err := s.removeMember(ctx, cc.guild.ID, target.UserID); err != nil {
		return err
	}

	s.auditMemberAction(ctx, cc.guild.ID, cc.member.UserID, target.UserID, AuditMemberKick, auditReason(reason))
	return nil
}

// SetOwnNickname sets the caller's own per-guild nickname. Requires
// CHANGE_NICKNAME, which @everyone holds by default — the bit exists so a guild
// can take it away. An empty nickname clears it.
func (s *Service) SetOwnNickname(ctx context.Context, guildID, nickname string) (*Member, error) {
	cc, err := s.requirePerm(ctx, guildID, permissions.ChangeNickname)
	if err != nil {
		return nil, err
	}
	return s.setNickname(ctx, cc.guild.ID, cc.member.UserID, nickname)
}

// SetMemberNickname sets another member's per-guild nickname. Requires
// MANAGE_NICKNAMES, and the caller must outrank the target. An empty nickname
// clears it.
func (s *Service) SetMemberNickname(ctx context.Context, guildID, userID, nickname string) (*Member, error) {
	cc, target, err := s.requireTarget(ctx, guildID, userID, permissions.ManageNicknames, "rename")
	if err != nil {
		return nil, err
	}
	return s.setNickname(ctx, cc.guild.ID, target.UserID, nickname)
}

// setNickname is the shared write path for both nickname setters, so the
// clear-on-empty rule and the broadcast stay in one place.
func (s *Service) setNickname(ctx context.Context, guildID, userID uuid.UUID, nickname string) (*Member, error) {
	if err := s.repo.SetMemberNickname(ctx, guildID, userID, optionalString(nickname)); err != nil {
		return nil, err
	}

	s.broadcastToGuild(ctx, guildID, stamp(&streamv1.ServerEvent{Payload: &streamv1.ServerEvent_MemberNicknameChanged{
		MemberNicknameChanged: &streamv1.MemberNicknameChanged{
			GuildId:     guildID.String(),
			UserId:      userID.String(),
			NewNickname: nickname,
		},
	}}))

	return s.repo.GetMember(ctx, guildID, userID)
}

// SetOwnGuildAvatar sets the caller's per-guild avatar, which overrides their
// account avatar inside this guild. An empty url clears the override.
func (s *Service) SetOwnGuildAvatar(ctx context.Context, guildID, avatarURL string) (*Member, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return nil, err
	}

	if err := s.repo.SetMemberAvatar(ctx, cc.guild.ID, cc.member.UserID, optionalString(avatarURL)); err != nil {
		return nil, err
	}

	return s.repo.GetMember(ctx, cc.guild.ID, cc.member.UserID)
}

// BanMember bans a user and removes their membership. Requires BAN_MEMBERS, and
// the caller must outrank the target. duration of 0 means a permanent ban.
//
// The ban is recorded before the membership is dropped: the reverse order would
// leave a window in which the user is out of the guild but not yet banned, and a
// pending invite could let them straight back in.
func (s *Service) BanMember(ctx context.Context, guildID, userID, reason string, duration time.Duration) error {
	cc, target, err := s.requireTarget(ctx, guildID, userID, permissions.BanMembers, "ban")
	if err != nil {
		return err
	}

	var expiresAt *time.Time
	if duration > 0 {
		t := time.Now().Add(duration)
		expiresAt = &t
	}

	if err := s.repo.AddBan(ctx, cc.guild.ID, target.UserID, cc.member.UserID, reason, expiresAt); err != nil {
		return errors.Internal("failed to ban member", err)
	}

	if err := s.removeMember(ctx, cc.guild.ID, target.UserID); err != nil && !errors.IsNotFound(err) {
		return err
	}

	s.auditMemberAction(ctx, cc.guild.ID, cc.member.UserID, target.UserID, AuditMemberBan,
		auditDurationMeta(reason, duration))
	return nil
}

// UnbanMember lifts a ban. Requires BAN_MEMBERS. The target is not a member (that
// is what being banned means), so there are no role positions to compare and the
// rank check does not apply — anyone who may ban may unban.
func (s *Service) UnbanMember(ctx context.Context, guildID, userID string) error {
	cc, err := s.requirePerm(ctx, guildID, permissions.BanMembers)
	if err != nil {
		return err
	}

	targetUUID, err := parseUserID(userID)
	if err != nil {
		return err
	}

	removed, err := s.repo.RemoveBan(ctx, cc.guild.ID, targetUUID)
	if err != nil {
		return errors.Internal("failed to unban member", err)
	}
	if !removed {
		return errors.NotFound("ban not found")
	}

	s.auditMemberAction(ctx, cc.guild.ID, cc.member.UserID, targetUUID, AuditMemberUnban, nil)
	return nil
}

// ListBans returns the guild's active bans. Requires BAN_MEMBERS: the ban list
// names users and the moderators who acted, which ordinary members have no
// business reading.
func (s *Service) ListBans(ctx context.Context, guildID string) ([]Ban, error) {
	cc, err := s.requirePerm(ctx, guildID, permissions.BanMembers)
	if err != nil {
		return nil, err
	}
	return s.repo.ListBans(ctx, cc.guild.ID)
}

// TimeoutMember silences a member until a deadline without removing them, or
// clears the timeout when duration is 0. Requires MODERATE_MEMBERS, and the caller
// must outrank the target. reason is recorded on the audit entry — guild_members
// has only the deadline column, so the trail is where the justification lives.
func (s *Service) TimeoutMember(ctx context.Context, guildID, userID string, duration time.Duration, reason string) (*Member, error) {
	cc, target, err := s.requireTarget(ctx, guildID, userID, permissions.ModerateMembers, "time out")
	if err != nil {
		return nil, err
	}

	var until *time.Time
	if duration > 0 {
		t := time.Now().Add(duration)
		until = &t
	}

	if err := s.repo.SetMemberTimeout(ctx, cc.guild.ID, target.UserID, until); err != nil {
		return nil, err
	}

	s.auditMemberAction(ctx, cc.guild.ID, cc.member.UserID, target.UserID, AuditMemberTimeout,
		auditDurationMeta(reason, duration))

	return s.repo.GetMember(ctx, cc.guild.ID, target.UserID)
}

// VoiceMuteMember mutes a member across the guild's voice channels. Requires
// MUTE_MEMBERS, and the caller must outrank the target. A duration of 0 mutes
// permanently, matching BanMember.
//
// This silences voice only; it does not affect chat. See the doc comment on Mute
// for why, and chat.Service.requireNotTimedOut for the chat equivalent.
func (s *Service) VoiceMuteMember(ctx context.Context, guildID, userID, reason string, duration time.Duration) error {
	cc, target, err := s.requireTarget(ctx, guildID, userID, permissions.MuteMembers, "voice mute")
	if err != nil {
		return err
	}

	var expiresAt *time.Time
	if duration > 0 {
		t := time.Now().Add(duration)
		expiresAt = &t
	}
	var reasonPtr *string
	if reason != "" {
		reasonPtr = &reason
	}

	if err := s.repo.AddMute(ctx, cc.guild.ID, target.UserID, cc.member.UserID, expiresAt, reasonPtr); err != nil {
		return errors.Internal("failed to mute member", err)
	}

	s.auditMemberAction(ctx, cc.guild.ID, cc.member.UserID, target.UserID, AuditMemberVoiceMute,
		auditDurationMeta(reason, duration))
	return nil
}

// VoiceUnmuteMember lifts a guild voice mute. Requires MUTE_MEMBERS, and the
// caller must outrank the target.
func (s *Service) VoiceUnmuteMember(ctx context.Context, guildID, userID string) error {
	cc, target, err := s.requireTarget(ctx, guildID, userID, permissions.MuteMembers, "voice unmute")
	if err != nil {
		return err
	}

	removed, err := s.repo.RemoveMute(ctx, cc.guild.ID, target.UserID)
	if err != nil {
		return errors.Internal("failed to unmute member", err)
	}
	if !removed {
		return errors.NotFound("mute not found")
	}

	s.auditMemberAction(ctx, cc.guild.ID, cc.member.UserID, target.UserID, AuditMemberVoiceUnmute, nil)
	return nil
}

// GetGuildSettings returns the guild's settings. Members only — the feature
// toggles drive client behavior for everyone.
func (s *Service) GetGuildSettings(ctx context.Context, guildID string) (GuildSettings, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return GuildSettings{}, err
	}
	return s.repo.GetSettings(ctx, cc.guild.ID)
}

// UpdateGuildSettings replaces the guild's settings wholesale (it is not a partial
// update: the word-filter list is replaced, so an omitted word is a removed word).
// Requires MANAGE_GUILD.
//
// Who may invite is deliberately not settable here any more: it is the
// CREATE_INVITE permission on the guild's @everyone role, edited through the roles
// service. Two ways to express one rule is two answers to one question.
func (s *Service) UpdateGuildSettings(ctx context.Context, guildID string, settings GuildSettings) (GuildSettings, error) {
	cc, err := s.requirePerm(ctx, guildID, permissions.ManageGuild)
	if err != nil {
		return GuildSettings{}, err
	}

	if settings.MemberCap < 0 || settings.RetentionDays < 0 {
		return GuildSettings{}, errors.BadRequest("member_cap and retention_days must not be negative")
	}

	if err := s.repo.UpdateSettings(ctx, cc.guild.ID, settings); err != nil {
		return GuildSettings{}, errors.Internal("failed to update guild settings", err)
	}

	// The new values go in the metadata: settings are a full replace, so knowing
	// only that "someone changed the settings" would not let a reader reconstruct
	// what changed.
	s.auditGuildAction(ctx, cc.guild.ID, cc.member.UserID, AuditGuildSettingsUpdate, map[string]interface{}{
		"member_cap":            settings.MemberCap,
		"retention_days":        settings.RetentionDays,
		"link_previews_enabled": settings.LinkPreviewsEnabled,
		"gifs_enabled":          settings.GifsEnabled,
		"stickers_enabled":      settings.StickersEnabled,
		"word_filter_count":     len(settings.WordFilters),
	})

	return s.repo.GetSettings(ctx, cc.guild.ID)
}

// stamp fills in a ServerEvent's id and timestamp and returns it. The caller
// builds the event with its Payload already set, because the generated oneof
// wrapper interface is unexported and so cannot cross a package boundary as a
// parameter type.
func stamp(ev *streamv1.ServerEvent) *streamv1.ServerEvent {
	ev.EventId = uuid.New().String()
	ev.CreatedAt = timestamppb.Now()
	return ev
}

// broadcastToGuild delivers ev to every member of the guild.
//
// The events Hub has no guild topic: its subscription map is keyed by channel id,
// because clients subscribe to the channels they can see. A guild-scoped event has
// no such key, so it is fanned out per user instead. Replace this with a hub guild
// topic once one exists.
//
// The fan-out runs detached from the request: it outlives the RPC, and inheriting
// a context that is cancelled the moment the handler returns would drop most
// events. Failures are logged by the hub and never fail the caller's mutation,
// which has already committed.
func (s *Service) broadcastToGuild(ctx context.Context, guildID uuid.UUID, ev *streamv1.ServerEvent) {
	if s.hub == nil {
		return
	}

	detached := context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(detached, 5*time.Second)
		defer cancel()

		ids, err := s.repo.listMemberIDs(ctx, guildID)
		if err != nil {
			return
		}
		for _, id := range ids {
			s.hub.BroadcastToUser(id.String(), ev)
		}
	}()
}

// invalidateGuildLists drops the cached guild list of every member, used when a
// change (such as a guild being deleted) affects all of them at once.
func (s *Service) invalidateGuildLists(ctx context.Context, guildID uuid.UUID) {
	if s.cache == nil {
		return
	}

	ids, err := s.repo.listMemberIDs(ctx, guildID)
	if err != nil {
		return
	}

	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = userGuildsCacheKey(id.String())
	}
	if len(keys) > 0 {
		_ = s.cache.Invalidate(ctx, keys...)
	}
}
