package roles

import (
	"context"
	stderrors "errors"
	"sort"
	"strings"
	"time"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Service implements role and channel-overwrite administration.
//
// It owns no tables of its own: storage lives in perms.Repository and every
// permission question is answered by perms.Service. What this type adds is the
// authorization layer — the hierarchy and "cannot grant what you lack" rules
// documented on the package — plus cache invalidation and event fan-out.
type Service struct {
	pool     *pgxpool.Pool
	perms    *perms.Service
	repo     *perms.Repository
	hub      *events.Hub
	presence users.PresenceLookup
}

// NewService builds the roles service over an existing perms.Service, reusing
// its Repository so both halves of the package see one connection pool.
//
// pool is needed for the three facts perms does not expose: whether a user is a
// member of a guild, which guild a channel belongs to, and the guild's member
// list for event fan-out. The channel→guild lookup in particular is not
// optional: SetChannelOverwrite must bump the epoch of the channel's real guild
// and must reject a role that belongs to a different one, and neither can be
// taken from the request without trusting the caller.
//
// hub may be nil, in which case events are silently not emitted; that keeps the
// service usable from concord-cli and from tests.
func NewService(pool *pgxpool.Pool, permsSvc *perms.Service, hub *events.Hub) *Service {
	return &Service{pool: pool, perms: permsSvc, repo: permsSvc.Repository(), hub: hub}
}

// Member is the membership projection returned by the role-assignment RPCs. It
// carries the resulting role set so a client does not have to re-list roles
// after every grant, and the member's effective guild-wide permissions, which
// are safe to include because only a holder of ManageRoles can reach these
// calls.
type Member struct {
	GuildID      uuid.UUID
	UserID       uuid.UUID
	Nickname     *string
	AvatarURL    *string
	Status       string
	JoinedAt     time.Time
	TimeoutUntil *time.Time
	RoleIDs      []uuid.UUID
	Permissions  permissions.Bits
}

// PermissionDefinition describes one allocated permission bit for clients that
// render a permission editor, so the catalog is never hardcoded twice.
type PermissionDefinition struct {
	Bit   permissions.Bits
	Name  string
	Group string
}

// actor is the caller's authority within one guild: their identity, their
// effective permissions and their rank. All three are loaded once per request so
// the individual rules read as pure comparisons.
type actor struct {
	id    uuid.UUID
	perms permissions.Bits
	rank  int32
}

// ---------------------------------------------------------------------------
// Roles
// ---------------------------------------------------------------------------

// ListRoles returns every role in a guild, strongest first. Any member may read
// the list: role names, colors and positions are needed to render the member
// list, and the permission bits they carry are already discoverable from the
// member's own effective permissions.
func (s *Service) ListRoles(ctx context.Context, guildIDRaw string) ([]perms.Role, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.requireMember(ctx, guildID, caller); err != nil {
		return nil, err
	}

	roles, err := s.repo.ListRoles(ctx, guildID)
	if err != nil {
		return nil, errors.Internal("failed to list roles", err)
	}
	return roles, nil
}

// CreateRole creates a role below the caller's own rank, carrying only
// permissions the caller already holds.
//
// position must be at least 1: position 0 belongs to @everyone by schema
// invariant (guild_roles_default_at_zero), and a new role is never the default
// one.
func (s *Service) CreateRole(
	ctx context.Context,
	guildIDRaw, name string,
	color int32,
	permsRaw string,
	hoist, mentionable bool,
	position int32,
) (*perms.Role, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(name) == "" {
		return nil, errors.BadRequest("name is required")
	}
	bits, err := parseBits(permsRaw, "permissions")
	if err != nil {
		return nil, err
	}
	if position < 1 {
		return nil, errors.BadRequest("position must be at least 1; position 0 is the @everyone role")
	}

	a, err := s.manager(ctx, guildID)
	if err != nil {
		return nil, err
	}
	if err := requireBelow(a.rank, position, "create a role at or above your highest role"); err != nil {
		return nil, err
	}
	// Every bit of a new role is a granted bit, so the delta is the whole value.
	if err := requireGrantable(bits, a.perms); err != nil {
		return nil, err
	}

	role := &perms.Role{
		GuildID:     guildID,
		Name:        name,
		Color:       color,
		Position:    position,
		Permissions: bits,
		Hoist:       hoist,
		Mentionable: mentionable,
	}
	if err := s.repo.CreateRole(ctx, role); err != nil {
		return nil, wrap(err, "failed to create role")
	}

	s.perms.BumpEpoch(ctx, guildID)
	s.broadcastToGuild(ctx, guildID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_RoleCreated{
			RoleCreated: &streamv1.RoleCreated{Role: toProtoRole(role)},
		},
	}))
	return role, nil
}

// UpdateRole edits a role's mutable fields. Every argument is optional; a nil
// pointer leaves the field alone.
//
// Position is not editable here — positions are unique per guild, so moving one
// role means renumbering others; use ReorderRoles.
func (s *Service) UpdateRole(
	ctx context.Context,
	guildIDRaw, roleIDRaw string,
	name *string,
	color *int32,
	permsRaw *string,
	hoist, mentionable *bool,
) (*perms.Role, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	roleID, err := parseUUID(roleIDRaw, "role_id")
	if err != nil {
		return nil, err
	}

	a, err := s.manager(ctx, guildID)
	if err != nil {
		return nil, err
	}
	role, err := s.roleInGuild(ctx, guildID, roleID)
	if err != nil {
		return nil, err
	}

	// A managed role is owned by the server or an integration and its shape is
	// not the operator's to change. @everyone is marked managed too (migration
	// 028) yet must stay editable: it is the guild's permission floor and the
	// only way to configure it.
	if role.Managed && !role.IsDefault {
		return nil, errors.Forbidden("this role is managed by the server and cannot be edited")
	}
	if err := requireBelow(a.rank, role.Position, "edit a role at or above your highest role"); err != nil {
		return nil, err
	}

	updated := *role
	if name != nil {
		if strings.TrimSpace(*name) == "" {
			return nil, errors.BadRequest("name must not be empty")
		}
		updated.Name = *name
	}
	if color != nil {
		updated.Color = *color
	}
	if hoist != nil {
		updated.Hoist = *hoist
	}
	if mentionable != nil {
		updated.Mentionable = *mentionable
	}
	if permsRaw != nil {
		bits, err := parseBits(*permsRaw, "permissions")
		if err != nil {
			return nil, err
		}
		updated.Permissions = bits
	}

	// Only the bits that actually change are checked. A role may legitimately
	// hold permissions the actor lacks; forbidding the actor from renaming it
	// would be a hierarchy rule in disguise, and the hierarchy rule above
	// already decides who may touch this role at all.
	if err := requireGrantable(updated.Permissions^role.Permissions, a.perms); err != nil {
		return nil, err
	}

	if err := s.repo.UpdateRole(ctx, &updated); err != nil {
		return nil, wrap(err, "failed to update role")
	}

	s.perms.BumpEpoch(ctx, guildID)
	s.broadcastToGuild(ctx, guildID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_RoleUpdated{
			RoleUpdated: &streamv1.RoleUpdated{Role: toProtoRole(&updated)},
		},
	}))
	return &updated, nil
}

// DeleteRole removes a role, its assignments (via cascade) and its channel
// overwrites. The @everyone role cannot be deleted: membership implies it.
func (s *Service) DeleteRole(ctx context.Context, guildIDRaw, roleIDRaw string) error {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return err
	}
	roleID, err := parseUUID(roleIDRaw, "role_id")
	if err != nil {
		return err
	}

	a, err := s.manager(ctx, guildID)
	if err != nil {
		return err
	}
	role, err := s.roleInGuild(ctx, guildID, roleID)
	if err != nil {
		return err
	}
	if role.IsDefault {
		return errors.BadRequest("the @everyone role cannot be deleted")
	}
	// A managed role belongs to the system, not to the guild's moderators.
	// UpdateRole already refuses to edit one, and allowing delete would be a way
	// around that: delete it, then recreate it with different permissions.
	if role.Managed {
		return errors.BadRequest("a managed role cannot be deleted")
	}
	if err := requireBelow(a.rank, role.Position, "delete a role at or above your highest role"); err != nil {
		return err
	}

	if err := s.repo.DeleteRole(ctx, roleID); err != nil {
		return wrap(err, "failed to delete role")
	}

	s.perms.BumpEpoch(ctx, guildID)
	s.broadcastToGuild(ctx, guildID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_RoleDeleted{
			RoleDeleted: &streamv1.RoleDeleted{GuildId: guildID.String(), RoleId: roleID.String()},
		},
	}))
	return nil
}

// ReorderRoles rewrites the guild's whole ordering: orderedIDs[i] takes position
// i, so the list reads bottom-up and orderedIDs[0] must be @everyone.
//
// The full list is required rather than a single move because positions are
// unique per guild — any swap collides transiently, and inventing positions for
// omitted roles would be a guess about authority. perms.Repository.ReorderRoles
// performs the set-equality check and the deferred-constraint write.
//
// Hierarchy applies per moved role: a role may only be moved if both the
// position it leaves and the position it takes are strictly below the actor's
// rank. Roles that keep their position are untouched, so an actor can reorder
// the part of the hierarchy beneath them without being able to reach above it.
// (This rule is not in the storage layer: only the service knows the actor.)
func (s *Service) ReorderRoles(ctx context.Context, guildIDRaw string, roleIDsRaw []string) ([]perms.Role, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	if len(roleIDsRaw) == 0 {
		return nil, errors.BadRequest("role_ids is required and must list every role in the guild")
	}
	orderedIDs := make([]uuid.UUID, len(roleIDsRaw))
	for i, raw := range roleIDsRaw {
		id, err := parseUUID(raw, "role_id")
		if err != nil {
			return nil, err
		}
		orderedIDs[i] = id
	}

	a, err := s.manager(ctx, guildID)
	if err != nil {
		return nil, err
	}

	current, err := s.repo.ListRoles(ctx, guildID)
	if err != nil {
		return nil, errors.Internal("failed to list roles", err)
	}
	positions := make(map[uuid.UUID]int32, len(current))
	for _, r := range current {
		positions[r.ID] = r.Position
	}
	for i, id := range orderedIDs {
		old, known := positions[id]
		if !known {
			// Left to the repository's set-equality check, which produces the
			// canonical message for every shape of a bad list.
			continue
		}
		want := int32(i)
		if old == want {
			continue
		}
		if err := requireBelow(a.rank, max32(old, want), "move a role to or above your highest role"); err != nil {
			return nil, err
		}
	}

	if err := s.repo.ReorderRoles(ctx, guildID, orderedIDs); err != nil {
		return nil, wrap(err, "failed to reorder roles")
	}

	s.perms.BumpEpoch(ctx, guildID)

	roles, err := s.repo.ListRoles(ctx, guildID)
	if err != nil {
		return nil, errors.Internal("failed to list roles", err)
	}
	s.broadcastToGuild(ctx, guildID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_RoleReordered{
			RoleReordered: &streamv1.RoleReordered{GuildId: guildID.String(), Roles: toProtoRoles(roles)},
		},
	}))
	return roles, nil
}

// AddMemberRole grants a role to a member.
//
// The target's own rank is deliberately irrelevant: granting a role weaker than
// the actor's own can never raise anyone above the actor, so requiring the
// target to be outranked would only stop administrators from adding a colour
// role to each other.
//
// The @everyone role is rejected by perms.Repository.AddMemberRole (its message
// explains why); the check is not duplicated here so there is one statement of
// the rule.
func (s *Service) AddMemberRole(ctx context.Context, guildIDRaw, userIDRaw, roleIDRaw string) (*Member, error) {
	guildID, userID, a, role, err := s.assignmentContext(ctx, guildIDRaw, userIDRaw, roleIDRaw, "assign")
	if err != nil {
		return nil, err
	}

	if err := s.repo.AddMemberRole(ctx, role.ID, guildID, userID, a.id); err != nil {
		return nil, wrap(err, "failed to assign role")
	}

	return s.finishAssignment(ctx, guildID, userID)
}

// RemoveMemberRole revokes a role from a member, under the same hierarchy rule
// as granting it: an actor who could not have granted the role must not be able
// to take it away either.
func (s *Service) RemoveMemberRole(ctx context.Context, guildIDRaw, userIDRaw, roleIDRaw string) (*Member, error) {
	guildID, userID, _, role, err := s.assignmentContext(ctx, guildIDRaw, userIDRaw, roleIDRaw, "unassign")
	if err != nil {
		return nil, err
	}

	if err := s.repo.RemoveMemberRole(ctx, role.ID, userID); err != nil {
		return nil, wrap(err, "failed to revoke role")
	}

	return s.finishAssignment(ctx, guildID, userID)
}

// assignmentContext performs the shared parsing and authorization of the two
// role-assignment RPCs: the caller must hold ManageRoles and outrank the role,
// and the role must belong to the named guild.
func (s *Service) assignmentContext(
	ctx context.Context,
	guildIDRaw, userIDRaw, roleIDRaw, verb string,
) (guildID, userID uuid.UUID, a *actor, role *perms.Role, err error) {
	guildID, err = parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return
	}
	userID, err = parseUUID(userIDRaw, "user_id")
	if err != nil {
		return
	}
	roleID, err := parseUUID(roleIDRaw, "role_id")
	if err != nil {
		return
	}

	a, err = s.manager(ctx, guildID)
	if err != nil {
		return
	}
	role, err = s.roleInGuild(ctx, guildID, roleID)
	if err != nil {
		return
	}
	err = requireBelow(a.rank, role.Position, verb+" a role at or above your highest role")
	return
}

// finishAssignment invalidates the permission cache, loads the member's new role
// set and announces it. It runs after the write has committed, in that order,
// so a client reacting to the event cannot re-read a pre-change answer.
func (s *Service) finishAssignment(ctx context.Context, guildID, userID uuid.UUID) (*Member, error) {
	s.perms.BumpEpoch(ctx, guildID)

	member, err := s.loadMember(ctx, guildID, userID)
	if err != nil {
		return nil, err
	}

	roleIDs := make([]string, len(member.RoleIDs))
	for i, id := range member.RoleIDs {
		roleIDs[i] = id.String()
	}
	s.broadcastToGuild(ctx, guildID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_MemberRolesUpdated{
			MemberRolesUpdated: &streamv1.MemberRolesUpdated{
				GuildId: guildID.String(),
				UserId:  userID.String(),
				RoleIds: roleIDs,
			},
		},
	}))
	return member, nil
}

// ---------------------------------------------------------------------------
// Channel overwrites
// ---------------------------------------------------------------------------

// ListChannelOverwrites returns a channel's overwrites. It requires ViewChannel
// in that channel rather than ManageRoles: a member who can open a channel may
// see why their permissions there differ from their guild-wide ones, and the
// overwrite rows contain nothing they could not infer anyway.
func (s *Service) ListChannelOverwrites(ctx context.Context, channelIDRaw string) ([]perms.Overwrite, error) {
	channelID, err := parseUUID(channelIDRaw, "channel_id")
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.perms.RequireChannel(ctx, channelID, caller, permissions.ViewChannel); err != nil {
		return nil, err
	}

	out, err := s.repo.ListOverwrites(ctx, channelID)
	if err != nil {
		return nil, errors.Internal("failed to list channel overwrites", err)
	}
	return out, nil
}

// SetChannelOverwrite creates or replaces one channel overwrite.
//
// The guild is resolved from the channel, never from the request, and a role
// target must belong to that same guild — otherwise a guild owner could point
// one of their own roles at a channel in someone else's guild and grant it
// permissions there.
func (s *Service) SetChannelOverwrite(
	ctx context.Context,
	channelIDRaw, targetIDRaw, targetType, allowRaw, denyRaw string,
) (*perms.Overwrite, error) {
	channelID, targetID, err := parseOverwriteTarget(channelIDRaw, targetIDRaw, targetType)
	if err != nil {
		return nil, err
	}
	allow, err := parseBits(allowRaw, "allow")
	if err != nil {
		return nil, err
	}
	deny, err := parseBits(denyRaw, "deny")
	if err != nil {
		return nil, err
	}
	if allow&deny != 0 {
		return nil, errors.BadRequest("an overwrite cannot both allow and deny the same permission")
	}

	guildID, channelPerms, err := s.overwriteContext(ctx, channelID, targetID, targetType)
	if err != nil {
		return nil, err
	}

	prev, err := s.currentOverwrite(ctx, channelID, targetID, targetType)
	if err != nil {
		return nil, err
	}
	// Clearing a deny grants exactly as effectively as setting an allow, so both
	// columns contribute to the delta.
	changed := (allow ^ prev.Allow) | (deny ^ prev.Deny)
	if err := requireGrantable(changed, channelPerms); err != nil {
		return nil, err
	}

	o := &perms.Overwrite{
		ChannelID:  channelID,
		TargetID:   targetID,
		TargetType: targetType,
		Allow:      allow,
		Deny:       deny,
	}
	if err := s.repo.SetOverwrite(ctx, o); err != nil {
		return nil, wrap(err, "failed to set channel overwrite")
	}

	s.perms.BumpEpoch(ctx, guildID)
	s.broadcastToChannel(channelID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_ChannelOverwriteUpdated{
			ChannelOverwriteUpdated: &streamv1.ChannelOverwriteUpdated{
				ChannelId: channelID.String(),
				Overwrite: toProtoOverwrite(o),
				TargetId:  targetID.String(),
			},
		},
	}))
	return o, nil
}

// DeleteChannelOverwrite removes one channel overwrite.
//
// Deleting is a permission change like any other: dropping a deny hands the
// target back a bit, so the whole overwrite counts as the delta and must be
// within what the actor holds in this channel.
func (s *Service) DeleteChannelOverwrite(ctx context.Context, channelIDRaw, targetIDRaw, targetType string) error {
	channelID, targetID, err := parseOverwriteTarget(channelIDRaw, targetIDRaw, targetType)
	if err != nil {
		return err
	}

	guildID, channelPerms, err := s.overwriteContext(ctx, channelID, targetID, targetType)
	if err != nil {
		return err
	}

	prev, err := s.currentOverwrite(ctx, channelID, targetID, targetType)
	if err != nil {
		return err
	}
	if err := requireGrantable(prev.Allow|prev.Deny, channelPerms); err != nil {
		return err
	}

	if err := s.repo.DeleteOverwrite(ctx, channelID, targetID, targetType); err != nil {
		return wrap(err, "failed to delete channel overwrite")
	}

	s.perms.BumpEpoch(ctx, guildID)
	s.broadcastToChannel(channelID, stamp(&streamv1.ServerEvent{
		Payload: &streamv1.ServerEvent_ChannelOverwriteUpdated{
			ChannelOverwriteUpdated: &streamv1.ChannelOverwriteUpdated{
				ChannelId: channelID.String(),
				// A nil overwrite is how the event spells "deleted".
				TargetId: targetID.String(),
			},
		},
	}))
	return nil
}

// overwriteContext resolves the channel's guild and authorizes an overwrite
// change against it: ManageRoles in the channel, plus the hierarchy rule for the
// target — strictly above the role, or strictly above the member's rank.
//
// It returns the actor's effective permissions IN THE CHANNEL, which is the set
// the caller must compare changed bits against: a channel overwrite can only
// hand out authority that is real in that channel.
func (s *Service) overwriteContext(
	ctx context.Context,
	channelID, targetID uuid.UUID,
	targetType string,
) (uuid.UUID, permissions.Bits, error) {
	guildID, err := s.channelGuild(ctx, channelID)
	if err != nil {
		return uuid.Nil, 0, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return uuid.Nil, 0, err
	}

	channelPerms, err := s.perms.Channel(ctx, channelID, caller)
	if err != nil {
		return uuid.Nil, 0, err
	}
	if !channelPerms.Has(permissions.ManageRoles) {
		return uuid.Nil, 0, errors.Forbidden("missing permission: MANAGE_ROLES")
	}
	rank, err := s.perms.TopRolePosition(ctx, guildID, caller)
	if err != nil {
		return uuid.Nil, 0, err
	}

	switch targetType {
	case perms.TargetRole:
		role, err := s.roleInGuild(ctx, guildID, targetID)
		if err != nil {
			return uuid.Nil, 0, err
		}
		if err := requireBelow(rank, role.Position,
			"set an overwrite for a role at or above your highest role"); err != nil {
			return uuid.Nil, 0, err
		}
	case perms.TargetMember:
		// A non-member's overwrite would grant nothing today (resolution stops at
		// IsMember) and would silently pre-authorize them the moment they joined.
		if err := s.requireMember(ctx, guildID, targetID); err != nil {
			return uuid.Nil, 0, err
		}
		targetRank, err := s.perms.TopRolePosition(ctx, guildID, targetID)
		if err != nil {
			return uuid.Nil, 0, err
		}
		if targetRank >= rank {
			return uuid.Nil, 0, errors.Forbidden(
				"cannot set an overwrite for a member ranked at or above you")
		}
	}

	return guildID, channelPerms, nil
}

// currentOverwrite returns the overwrite in force for a target, or a zero value
// when there is none. The zero value is the correct baseline: "no overwrite"
// allows and denies nothing, so a fresh overwrite's delta is its whole content.
func (s *Service) currentOverwrite(
	ctx context.Context,
	channelID, targetID uuid.UUID,
	targetType string,
) (perms.Overwrite, error) {
	existing, err := s.repo.ListOverwrites(ctx, channelID)
	if err != nil {
		return perms.Overwrite{}, errors.Internal("failed to read channel overwrites", err)
	}
	for _, o := range existing {
		if o.TargetID == targetID && o.TargetType == targetType {
			return o, nil
		}
	}
	return perms.Overwrite{}, nil
}

// ---------------------------------------------------------------------------
// Permission catalog
// ---------------------------------------------------------------------------

// ListPermissionDefinitions returns every allocated permission bit with its
// group, sorted by bit value so the output is stable across processes — Go map
// iteration is randomized, and an unstable catalog would reorder a client's
// permission editor on every refresh.
//
// It needs no authorization: the catalog is a property of the build, not of any
// guild.
func ListPermissionDefinitions() []PermissionDefinition {
	out := make([]PermissionDefinition, 0, len(permissions.Named))
	for bit, name := range permissions.Named {
		out = append(out, PermissionDefinition{Bit: bit, Name: name, Group: permissions.Group(bit)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bit < out[j].Bit })
	return out
}

// ---------------------------------------------------------------------------
// Authorization helpers
// ---------------------------------------------------------------------------

// manager loads the caller's authority in a guild and requires ManageRoles.
//
// Permissions and rank are two independent questions and both are needed by
// every mutation, so they are loaded together: the permission answer comes from
// the epoch-stamped cache, the rank from a single indexed query.
func (s *Service) manager(ctx context.Context, guildID uuid.UUID) (*actor, error) {
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	bits, err := s.perms.Guild(ctx, guildID, caller)
	if err != nil {
		return nil, err
	}
	if !bits.Has(permissions.ManageRoles) {
		return nil, errors.Forbidden("missing permission: MANAGE_ROLES")
	}
	rank, err := s.perms.TopRolePosition(ctx, guildID, caller)
	if err != nil {
		return nil, err
	}
	return &actor{id: caller, perms: bits, rank: rank}, nil
}

// requireBelow enforces the hierarchy: position must be STRICTLY below rank.
//
// The strictness is the rule, not a rounding choice. With `<=` a member could
// act on their own top role — edit it, delete it, hand it to someone else — and
// two peers at equal rank could dismantle each other.
func requireBelow(rank, position int32, what string) error {
	if position < rank {
		return nil
	}
	return errors.Forbidden("cannot " + what)
}

// requireGrantable enforces "you cannot grant what you lack": every bit the
// change would set or clear must already be held by the actor.
//
// changed is a delta, not an absolute value — see the package doc for why the
// absolute form would wrongly forbid renaming a role that outranks the actor's
// own permissions.
func requireGrantable(changed, held permissions.Bits) error {
	escalated := changed &^ held
	if escalated == 0 {
		return nil
	}
	detail := strings.Join(escalated.Names(), ", ")
	if detail == "" {
		detail = escalated.String()
	}
	return errors.Forbidden("cannot grant or revoke a permission you do not have: " + detail)
}

// roleInGuild loads a role and asserts it belongs to guildID.
//
// The guild id in the request is not trusted to match the role: reporting
// NotFound for a mismatch keeps a caller from probing another guild's role ids,
// and keeps every later check (position, managed) scoped to a guild the caller
// was actually authorized against.
func (s *Service) roleInGuild(ctx context.Context, guildID, roleID uuid.UUID) (*perms.Role, error) {
	role, err := s.repo.GetRole(ctx, roleID)
	if err != nil {
		return nil, wrap(err, "failed to load role")
	}
	if role.GuildID != guildID {
		return nil, errors.NotFound("role not found in this guild")
	}
	return role, nil
}

// ---------------------------------------------------------------------------
// Small queries perms does not expose
// ---------------------------------------------------------------------------

// requireMember reports Forbidden unless userID is in guildID, and NotFound when
// the guild does not exist or is soft-deleted.
func (s *Service) requireMember(ctx context.Context, guildID, userID uuid.UUID) error {
	var isMember bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM guild_members gm WHERE gm.guild_id = g.id AND gm.user_id = $2)
		FROM guilds g
		WHERE g.id = $1 AND g.deleted_at IS NULL
	`, guildID, userID).Scan(&isMember)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return errors.NotFound("guild not found")
	}
	if err != nil {
		return errors.Internal("failed to check guild membership", err)
	}
	if !isMember {
		return errors.Forbidden("user is not a member of this guild")
	}
	return nil
}

// channelGuild resolves a channel to its guild.
//
// This is the one fact the overwrite RPCs cannot take from the request: the
// epoch to invalidate and the hierarchy to compare against both belong to the
// channel's real guild, and trusting a client-supplied guild id would let a
// caller authorize against one guild and write into another.
func (s *Service) channelGuild(ctx context.Context, channelID uuid.UUID) (uuid.UUID, error) {
	var guildID uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT c.guild_id
		FROM channels c
		JOIN guilds g ON g.id = c.guild_id
		WHERE c.id = $1 AND c.deleted_at IS NULL AND g.deleted_at IS NULL
	`, channelID).Scan(&guildID)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errors.NotFound("channel not found")
	}
	if err != nil {
		return uuid.Nil, errors.Internal("failed to resolve channel guild", err)
	}
	return guildID, nil
}

// loadMember builds the membership projection returned by the assignment RPCs,
// including the member's freshly-resolved effective permissions. It runs after
// BumpEpoch, so the permissions it reports reflect the change just made.
func (s *Service) loadMember(ctx context.Context, guildID, userID uuid.UUID) (*Member, error) {
	m := &Member{GuildID: guildID, UserID: userID}
	err := s.pool.QueryRow(ctx, `
		SELECT gm.nickname, gm.avatar_url, COALESCE(u.status, 'offline'), gm.joined_at, gm.timeout_until
		FROM guild_members gm
		JOIN users u ON u.id = gm.user_id
		WHERE gm.guild_id = $1 AND gm.user_id = $2
	`, guildID, userID).Scan(&m.Nickname, &m.AvatarURL, &m.Status, &m.JoinedAt, &m.TimeoutUntil)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("member not found")
	}
	if err != nil {
		return nil, errors.Internal("failed to load member", err)
	}

	// users.status is the preference column; combine it with live presence so a
	// member who is not connected does not read as online.
	m.Status = users.ResolveStatus(s.presence, userID, m.Status)

	ids, err := s.repo.ListMemberRoleIDs(ctx, guildID, userID)
	if err != nil {
		return nil, errors.Internal("failed to list member roles", err)
	}
	m.RoleIDs = ids

	bits, err := s.perms.Guild(ctx, guildID, userID)
	if err != nil {
		return nil, err
	}
	m.Permissions = bits
	return m, nil
}

// listMemberIDs returns every member of a guild, used only for event fan-out.
func (s *Service) listMemberIDs(ctx context.Context, guildID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx, `SELECT user_id FROM guild_members WHERE guild_id = $1`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ---------------------------------------------------------------------------
// Events
// ---------------------------------------------------------------------------

// stamp fills in the envelope fields the hub would otherwise generate, so an
// event carries one identity even if it is fanned out to many clients.
func stamp(ev *streamv1.ServerEvent) *streamv1.ServerEvent {
	ev.EventId = uuid.New().String()
	ev.CreatedAt = timestamppb.Now()
	return ev
}

// broadcastToGuild delivers ev to every member of the guild.
//
// The events Hub is keyed by channel id and has no guild topic, so a
// guild-scoped event is fanned out per user — the same workaround
// guilds.broadcastToGuild uses; replace both once a guild topic exists.
//
// The fan-out is detached from the request context: it outlives the RPC, and
// inheriting a context cancelled when the handler returns would drop most
// events. It never fails the caller, whose mutation has already committed.
func (s *Service) broadcastToGuild(ctx context.Context, guildID uuid.UUID, ev *streamv1.ServerEvent) {
	if s.hub == nil {
		return
	}
	detached := context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(detached, 5*time.Second)
		defer cancel()

		ids, err := s.listMemberIDs(ctx, guildID)
		if err != nil {
			return
		}
		for _, id := range ids {
			s.hub.BroadcastToUser(id.String(), ev)
		}
	}()
}

// broadcastToChannel delivers a channel-scoped event to that channel's
// subscribers, which is exactly the set of clients whose effective permissions
// there may have just changed.
func (s *Service) broadcastToChannel(channelID uuid.UUID, ev *streamv1.ServerEvent) {
	if s.hub == nil {
		return
	}
	s.hub.BroadcastToRoom(channelID.String(), ev)
}

// ---------------------------------------------------------------------------
// Parsing
// ---------------------------------------------------------------------------

// callerID reads the authenticated user from the context. Every RPC in this
// package is authenticated, so an empty identity is Unauthorized rather than an
// anonymous read.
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

// parseUUID parses a required id field from the wire.
func parseUUID(raw, field string) (uuid.UUID, error) {
	if raw == "" {
		return uuid.Nil, errors.BadRequest(field + " is required")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid " + field)
	}
	return id, nil
}

// parseBits decodes a permission bitfield from its decimal string form. Empty is
// accepted as zero so a client can omit a field it does not mean to set; any
// other malformed value is a BadRequest rather than a silent zero, because
// misreading a permission field as "no permissions" would look like a successful
// revocation.
func parseBits(raw, field string) (permissions.Bits, error) {
	if raw == "" {
		return 0, nil
	}
	b, err := permissions.Parse(raw)
	if err != nil {
		return 0, errors.BadRequest("invalid " + field + ": must be a decimal permission bitfield")
	}
	return b, nil
}

// parseOverwriteTarget validates the (channel, target, type) triple shared by the
// two overwrite mutations.
func parseOverwriteTarget(channelIDRaw, targetIDRaw, targetType string) (uuid.UUID, uuid.UUID, error) {
	channelID, err := parseUUID(channelIDRaw, "channel_id")
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	targetID, err := parseUUID(targetIDRaw, "target_id")
	if err != nil {
		return uuid.Nil, uuid.Nil, err
	}
	if targetType != perms.TargetRole && targetType != perms.TargetMember {
		return uuid.Nil, uuid.Nil, errors.BadRequest(`target_type must be "role" or "member"`)
	}
	return channelID, targetID, nil
}

// wrap passes typed application errors through untouched and turns anything else
// into an Internal error, so a repository's NotFound/Conflict/BadRequest keeps
// its status code while a raw driver error does not leak.
func wrap(err error, msg string) error {
	var appErr *errors.AppError
	if stderrors.As(err, &appErr) {
		return err
	}
	return errors.Internal(msg, err)
}

// max32 returns the larger of two positions.
func max32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}
