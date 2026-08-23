package roles

import (
	"context"
	"strings"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
)

// Delegated grants: role assignments that happen with no authenticated caller.
//
// Three onboarding mechanisms hand roles out on their own — an auto-role fires
// when an invite is accepted, a screening role when the joiner agrees to the
// rules, a reaction role when anybody adds an emoji. None of those requests
// carries the authority to grant anything: the invitee, the joiner and the
// reacting member are ordinary users, and in the auto-role case there is no
// interactive request at all.
//
// The authority therefore has to be borrowed, and the only defensible lender is
// the administrator who configured the mechanism. Every configuration row in
// this system records a configured_by for exactly that reason, and every grant
// re-derives that administrator's CURRENT permissions and rank before acting.
//
// The functions below are the whole of that borrowing. They read no identity
// from the context — passing the configurer explicitly is what keeps "who
// authorized this" from quietly becoming "whoever happened to be on the wire".

// AuthorizeRoleGrant reports whether configurerID may hand roleID out in guildID
// through a self-service mechanism, returning nil when they may.
//
// It is called TWICE for every such mechanism, and both calls matter:
//
//   - at CONFIGURATION time, so an administrator cannot set up an auto-role or a
//     reaction role for a role they could not assign by hand; and
//   - at GRANT time, on the stored configured_by, because the administrator may
//     have been demoted, stripped of MANAGE_ROLES, or removed from the guild in
//     the days since. A configuration is not a standing grant of authority — it
//     is a request to re-exercise authority that must still exist.
//
// The rules, and why each is here:
//
//   - MANAGE_ROLES, guild-wide. The same bit that gates assigning a role by hand.
//     A non-member resolves to zero bits, so a configurer who left fails here.
//
//   - The role must sit STRICTLY below the configurer's rank, exactly as
//     AddMemberRole requires. Equality is a failure: nobody hands out their own
//     top role.
//
//   - The configurer must already hold EVERY permission the role carries. This
//     is the absolute form of "cannot grant what you lack", not the delta form
//     UpdateRole uses, and the difference is the whole point. Role positions and
//     role permissions are independent: a role at position 1 may perfectly
//     legally carry ADMINISTRATOR, having been created by the owner. A moderator
//     ranked at position 5 outranks it, so the hierarchy check alone would let
//     them wire that role to an emoji and hand ADMINISTRATOR to anyone who
//     reacts — or to everyone who joins. Requiring the configurer to hold the
//     role's bits closes that, and costs nothing legitimate: an administrator
//     configuring a colour role holds no permissions they lack.
//
//   - @everyone is refused. It is implied by membership and has no role_members
//     row; a "grant" of it would write a row the resolver never reads.
//
//   - A managed role is refused. It belongs to the server or an integration,
//     UpdateRole already refuses to edit one, and its membership is that
//     integration's business — auto-assigning it is a way around both.
//
// A uuid.Nil configurer is refused outright. That is the state a configuration
// row reaches when the configuring account is deleted (configured_by is ON
// DELETE SET NULL), and it must fail closed: an unattributed grant has no
// authority behind it at all.
func (s *Service) AuthorizeRoleGrant(ctx context.Context, guildID, configurerID, roleID uuid.UUID) error {
	if configurerID == uuid.Nil {
		return errors.Forbidden(
			"this grant has no configuring administrator on record and cannot be performed; reconfigure it")
	}

	role, err := s.roleInGuild(ctx, guildID, roleID)
	if err != nil {
		return err
	}
	if role.IsDefault {
		return errors.BadRequest("the @everyone role is implied by membership and cannot be granted")
	}
	if role.Managed {
		return errors.BadRequest("a managed role is owned by an integration and cannot be granted automatically")
	}

	bits, err := s.perms.Guild(ctx, guildID, configurerID)
	if err != nil {
		return err
	}
	if !bits.Has(permissions.ManageRoles) {
		return errors.Forbidden(
			"the administrator who configured this no longer holds MANAGE_ROLES in this guild")
	}

	rank, err := s.perms.TopRolePosition(ctx, guildID, configurerID)
	if err != nil {
		return err
	}
	if err := requireBelow(rank, role.Position,
		"grant a role at or above the configuring administrator's highest role"); err != nil {
		return err
	}

	// Absolute, not delta: see the doc comment. This is what stops a low-ranked
	// but powerful role from being handed out by someone who merely outranks it.
	return requireGrantable(role.Permissions, bits)
}

// ScreeningGatedPermissions is the set of permissions that constitute
// "participating" in a guild, for the purpose of deciding whether a member
// screening gate would actually gate anything.
//
// Membership of this set was chosen by asking, of each bit, "would a member who
// has not yet agreed to the rules doing this be a problem?":
//
//   - VIEW_CHANNEL and READ_MESSAGE_HISTORY are absent, and that is the whole
//     design. A pending member MUST be able to see the rules channel; a gate
//     that hides the rules it demands agreement to is unusable.
//   - ADD_REACTIONS is absent too, so that a verify-only reaction role remains a
//     workable way to present the rules under screening. A reaction is not
//     participation in any sense worth blocking.
//   - CHANGE_NICKNAME is absent: harmless, and only visible to people who can
//     already see the pending member.
//
// Everything that produces content, consumes voice bandwidth, or brings more
// people in is here.
const ScreeningGatedPermissions = permissions.SendMessages | permissions.AttachFiles |
	permissions.EmbedLinks | permissions.CreatePolls | permissions.CreateInvite |
	permissions.Connect | permissions.Speak | permissions.SendVideo |
	permissions.SendScreenshare | permissions.CreateTasks | permissions.CreateEvents

// AuthorizeScreeningRole reports whether roleID may serve as a guild's member
// screening role, configured by configurerID.
//
// It is AuthorizeRoleGrant plus the two conditions that make screening a real
// gate rather than a third dead setting:
//
//   - @everyone must grant NONE of ScreeningGatedPermissions. Guild-wide
//     permissions are a union with no deny — the resolver ORs @everyone with the
//     member's roles — so nothing a screening role does can take away what
//     @everyone already hands out. If @everyone still grants SEND_MESSAGES, an
//     unscreened member can post, and screening would be theatre. The only
//     mechanism that gates is moving those bits off @everyone and onto the
//     screened role, and this refuses to pretend otherwise.
//
//   - The screened role must grant something @everyone does not. A role that
//     adds nothing turns "accept the rules" into a button with no effect.
//
// The first condition means enabling screening is a two-step operation: strip
// @everyone first (through the roles service, where changing permissions
// belongs), then enable screening. That ordering is deliberate — the step that
// locks the existing membership out is an explicit, visible permission edit that
// an administrator performs and can undo, not a side effect of flipping a
// boolean somewhere else.
func (s *Service) AuthorizeScreeningRole(ctx context.Context, guildID, configurerID, roleID uuid.UUID) error {
	if err := s.AuthorizeRoleGrant(ctx, guildID, configurerID, roleID); err != nil {
		return err
	}

	roles, err := s.repo.ListRoles(ctx, guildID)
	if err != nil {
		return errors.Internal("failed to list roles", err)
	}

	var everyone, screened permissions.Bits
	found := false
	for _, r := range roles {
		switch {
		case r.IsDefault:
			everyone = r.Permissions
		case r.ID == roleID:
			screened, found = r.Permissions, true
		}
	}
	if !found {
		// AuthorizeRoleGrant already resolved the role in this guild, so this can
		// only happen if it was deleted between the two reads.
		return errors.NotFound("role not found in this guild")
	}

	if leaked := everyone & ScreeningGatedPermissions; leaked != 0 {
		return errors.BadRequest(
			"member screening cannot gate anything while the @everyone role still grants " +
				strings.Join(leaked.Names(), ", ") +
				"; move those permissions off @everyone and onto the screened role first")
	}
	if screened&^everyone == 0 {
		return errors.BadRequest(
			"the screened role grants nothing that @everyone does not, so accepting the rules would change nothing")
	}
	return nil
}

// GrantRole gives roleID to userID on behalf of configurerID, re-checking that
// authority first.
//
// It is the single write path for every automatic grant in the system, so the
// re-check, the epoch bump and the event can never drift between the auto-role,
// screening and reaction-role callers.
//
// Re-granting a role the member already holds is a no-op that succeeds, which is
// what makes the caller idempotent: a reaction added twice, or a join replayed,
// must not be an error.
func (s *Service) GrantRole(ctx context.Context, guildID, configurerID, roleID, userID uuid.UUID) error {
	if err := s.AuthorizeRoleGrant(ctx, guildID, configurerID, roleID); err != nil {
		return err
	}

	// AddMemberRole also refuses a non-member, which is the case an auto-role
	// would hit if the joiner left again between the insert and this call.
	if err := s.repo.AddMemberRole(ctx, roleID, guildID, userID, configurerID); err != nil {
		return wrap(err, "failed to grant role")
	}

	s.announceRoleChange(ctx, guildID, userID)
	return nil
}

// RevokeRole takes roleID away from userID on behalf of configurerID.
//
// Revoking is authorized identically to granting, for the reason
// RemoveMemberRole already states: an actor who could not have granted a role
// must not be able to take it away either. That has a consequence worth naming —
// if the configuring administrator has been demoted, a pick-one reaction role
// can no longer clear its siblings, and the member is briefly left holding two
// roles from a group that is supposed to be exclusive. Failing closed there is
// the right side to err on: the alternative is letting a demoted
// administrator's stale configuration strip roles from members.
//
// A member who does not hold the role is not an error. Un-reacting twice, or
// clearing a pick-one sibling the member never had, is a no-op.
func (s *Service) RevokeRole(ctx context.Context, guildID, configurerID, roleID, userID uuid.UUID) error {
	if err := s.AuthorizeRoleGrant(ctx, guildID, configurerID, roleID); err != nil {
		return err
	}

	if err := s.repo.RemoveMemberRole(ctx, roleID, userID); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return wrap(err, "failed to revoke role")
	}

	s.announceRoleChange(ctx, guildID, userID)
	return nil
}

// announceRoleChange invalidates the permission cache and broadcasts the
// member's new role set.
//
// The epoch bump happens FIRST and unconditionally: it is the security-relevant
// half, and it must survive a failure to read the role list back. Everything
// after it is presentation, so a read error simply means clients learn about the
// change from their next fetch rather than from an event.
//
// It is the delegated-grant twin of finishAssignment, which additionally builds
// the Member projection the interactive RPCs return. This one does not, because
// no automatic grant has a response to fill in.
func (s *Service) announceRoleChange(ctx context.Context, guildID, userID uuid.UUID) {
	s.perms.BumpEpoch(ctx, guildID)

	ids, err := s.repo.ListMemberRoleIDs(ctx, guildID, userID)
	if err != nil {
		return
	}
	roleIDs := make([]string, len(ids))
	for i, id := range ids {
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
}
