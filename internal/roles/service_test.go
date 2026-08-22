package roles

import (
	"fmt"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
)

// modPerms is the authority a typical role manager holds in these tests: they
// can administer roles and kick, but explicitly cannot ban. BanMembers is the
// bit every escalation attempt below tries to acquire.
const modPerms = permissions.ViewChannel | permissions.ManageRoles | permissions.KickMembers

// TestCreateRoleCannotGrantPermissionYouLack is the core anti-escalation test:
// ManageRoles lets you shape the hierarchy beneath you, never mint authority you
// were not given.
func TestCreateRoleCannotGrantPermissionYouLack(t *testing.T) {
	f := newFixture(t, nil)
	modRole := f.mustRole(t, "Mod", 5, modPerms)
	mod := f.join(t, "mod", modRole)
	ctx := f.as(mod)

	_, err := f.svc.CreateRole(ctx, f.guildID.String(), "Banner", 0,
		permissions.BanMembers.String(), false, false, 3)
	requireCode(t, err, codes.PermissionDenied, "create a role granting BanMembers")

	// The same call with a permission the actor does hold succeeds, proving the
	// denial above was about the bit and not about the request shape.
	role, err := f.svc.CreateRole(ctx, f.guildID.String(), "Kicker", 0,
		permissions.KickMembers.String(), false, false, 3)
	if err != nil {
		t.Fatalf("create a role granting KickMembers: %v", err)
	}
	if role.Permissions != permissions.KickMembers {
		t.Fatalf("stored permissions = %s, want %s", role.Permissions, permissions.KickMembers)
	}
}

// TestCreateRolePositionMustBeBelowOwnRank pins the strictness of the hierarchy
// comparison: equal rank is not allowed, so nobody can create a peer of their own
// top role.
func TestCreateRolePositionMustBeBelowOwnRank(t *testing.T) {
	f := newFixture(t, nil)
	modRole := f.mustRole(t, "Mod", 5, modPerms)
	mod := f.join(t, "mod", modRole)
	ctx := f.as(mod)

	for _, position := range []int32{5, 6, 20} {
		_, err := f.svc.CreateRole(ctx, f.guildID.String(), "Peer", 0, "0", false, false, position)
		requireCode(t, err, codes.PermissionDenied, fmt.Sprintf("create a role at position %d", position))
	}

	if _, err := f.svc.CreateRole(ctx, f.guildID.String(), "Below", 0, "0", false, false, 4); err != nil {
		t.Fatalf("create a role at position 4 (below rank 5): %v", err)
	}
}

// TestUpdateRoleRejectedAtOrAboveOwnRank covers both halves of "strictly below":
// a stronger role is untouchable, and so is the actor's own top role.
func TestUpdateRoleRejectedAtOrAboveOwnRank(t *testing.T) {
	f := newFixture(t, nil)
	modRole := f.mustRole(t, "Mod", 5, modPerms)
	adminRole := f.mustRole(t, "Admin", 9, permissions.All)
	mod := f.join(t, "mod", modRole)
	ctx := f.as(mod)

	newName := "renamed"

	_, err := f.svc.UpdateRole(ctx, f.guildID.String(), adminRole.String(), &newName, nil, nil, nil, nil)
	requireCode(t, err, codes.PermissionDenied, "edit a role above your rank")

	_, err = f.svc.UpdateRole(ctx, f.guildID.String(), modRole.String(), &newName, nil, nil, nil, nil)
	requireCode(t, err, codes.PermissionDenied, "edit your own top role")
}

// TestUpdateRoleChecksOnlyChangedBits is the subtle half of the escalation rule.
//
// A role beneath the actor may hold permissions the actor lacks — someone
// stronger created it. Renaming or recoloring it changes no permission and must
// be allowed; adding a bit the actor holds must be allowed even though the role
// retains bits the actor lacks; touching the bits the actor lacks must not be.
func TestUpdateRoleChecksOnlyChangedBits(t *testing.T) {
	f := newFixture(t, nil)
	modRole := f.mustRole(t, "Mod", 5, modPerms)
	// Beneath the actor, but carrying a permission the actor does not have.
	special := f.mustRole(t, "Special", 3, permissions.BanMembers)
	mod := f.join(t, "mod", modRole)
	ctx := f.as(mod)

	newName := "Renamed"
	if _, err := f.svc.UpdateRole(ctx, f.guildID.String(), special.String(), &newName, nil, nil, nil, nil); err != nil {
		t.Fatalf("rename a lower role holding BanMembers: %v", err)
	}
	if got := f.role(t, special).Name; got != newName {
		t.Fatalf("name = %q, want %q", got, newName)
	}

	// Adding KickMembers (held) while BanMembers (not held) stays set: the delta
	// is KickMembers alone, so this is allowed.
	grow := (permissions.BanMembers | permissions.KickMembers).String()
	if _, err := f.svc.UpdateRole(ctx, f.guildID.String(), special.String(), nil, nil, &grow, nil, nil); err != nil {
		t.Fatalf("add a held permission to a role holding an unheld one: %v", err)
	}

	// Clearing BanMembers is a change to a bit the actor does not hold. Revoking
	// counts as escalation just as much as granting: it is authority the actor
	// was never trusted with.
	shrink := permissions.KickMembers.String()
	_, err := f.svc.UpdateRole(ctx, f.guildID.String(), special.String(), nil, nil, &shrink, nil, nil)
	requireCode(t, err, codes.PermissionDenied, "revoke a permission you lack")

	// Granting it to a role that did not have it is the plain escalation case.
	escalate := (permissions.BanMembers | permissions.KickMembers).String()
	lower := f.mustRole(t, "Lower", 2, 0)
	_, err = f.svc.UpdateRole(ctx, f.guildID.String(), lower.String(), nil, nil, &escalate, nil, nil)
	requireCode(t, err, codes.PermissionDenied, "grant a permission you lack")
}

// TestUpdateRoleRejectsMalformedPermissions checks that a bad bitfield is a
// BadRequest, not a silent zero — misreading a permission field as "no
// permissions" would look like a successful mass revocation.
func TestUpdateRoleRejectsMalformedPermissions(t *testing.T) {
	f := newFixture(t, nil)
	target := f.mustRole(t, "Target", 3, 0)
	ctx := f.as(f.owner)

	for _, bad := range []string{"not-a-number", "-1", "1.5", "0x10"} {
		raw := bad
		_, err := f.svc.UpdateRole(ctx, f.guildID.String(), target.String(), nil, nil, &raw, nil, nil)
		requireCode(t, err, codes.InvalidArgument, "permissions="+bad)
	}
}

// TestDeleteRoleHierarchy asserts a role at or above the actor's rank survives,
// and one below it does not.
func TestDeleteRoleHierarchy(t *testing.T) {
	f := newFixture(t, nil)
	modRole := f.mustRole(t, "Mod", 5, modPerms)
	adminRole := f.mustRole(t, "Admin", 9, permissions.All)
	lower := f.mustRole(t, "Lower", 2, 0)
	mod := f.join(t, "mod", modRole)
	ctx := f.as(mod)

	requireCode(t, f.svc.DeleteRole(ctx, f.guildID.String(), adminRole.String()),
		codes.PermissionDenied, "delete a role above your rank")
	requireCode(t, f.svc.DeleteRole(ctx, f.guildID.String(), modRole.String()),
		codes.PermissionDenied, "delete your own top role")

	if err := f.svc.DeleteRole(ctx, f.guildID.String(), lower.String()); err != nil {
		t.Fatalf("delete a role below your rank: %v", err)
	}
}

// TestEveryoneRoleCannotBeDeletedOrAssigned covers the two ways @everyone could
// be corrupted: removing it (membership implies it, so nothing would supply the
// permission floor) and handing it out through role_members (which the resolver
// ignores, so the row would look authoritative and do nothing).
func TestEveryoneRoleCannotBeDeletedOrAssigned(t *testing.T) {
	f := newFixture(t, nil)
	member := f.join(t, "member", uuid.Nil)
	ctx := f.as(f.owner) // the owner outranks everything and still cannot do this

	requireCode(t, f.svc.DeleteRole(ctx, f.guildID.String(), f.everyID.String()),
		codes.InvalidArgument, "delete @everyone")

	_, err := f.svc.AddMemberRole(ctx, f.guildID.String(), member.String(), f.everyID.String())
	requireCode(t, err, codes.InvalidArgument, "assign @everyone")
}

// TestAddMemberRoleHierarchy asserts a manager can hand out roles beneath them
// and nothing else — including not their own top role.
func TestAddMemberRoleHierarchy(t *testing.T) {
	f := newFixture(t, nil)
	modRole := f.mustRole(t, "Mod", 5, modPerms)
	adminRole := f.mustRole(t, "Admin", 9, permissions.All)
	lower := f.mustRole(t, "Lower", 2, 0)
	mod := f.join(t, "mod", modRole)
	target := f.join(t, "target", uuid.Nil)
	ctx := f.as(mod)

	_, err := f.svc.AddMemberRole(ctx, f.guildID.String(), target.String(), adminRole.String())
	requireCode(t, err, codes.PermissionDenied, "assign a role above your rank")

	_, err = f.svc.AddMemberRole(ctx, f.guildID.String(), target.String(), modRole.String())
	requireCode(t, err, codes.PermissionDenied, "assign your own top role")

	member, err := f.svc.AddMemberRole(ctx, f.guildID.String(), target.String(), lower.String())
	if err != nil {
		t.Fatalf("assign a role below your rank: %v", err)
	}
	if len(member.RoleIDs) != 1 || member.RoleIDs[0] != lower {
		t.Fatalf("resulting role ids = %v, want [%s]", member.RoleIDs, lower)
	}

	// Revoking follows the same rule, so a manager cannot strip a role they could
	// never have granted.
	_, err = f.svc.RemoveMemberRole(ctx, f.guildID.String(), target.String(), adminRole.String())
	requireCode(t, err, codes.PermissionDenied, "revoke a role above your rank")

	member, err = f.svc.RemoveMemberRole(ctx, f.guildID.String(), target.String(), lower.String())
	if err != nil {
		t.Fatalf("revoke a role below your rank: %v", err)
	}
	if len(member.RoleIDs) != 0 {
		t.Fatalf("resulting role ids = %v, want none", member.RoleIDs)
	}
}

// TestReorderRolesRejectsPartialList pins the all-or-nothing contract: a partial
// ordering is refused rather than interpreted, because inventing positions for
// the omitted roles would be a guess about authority.
func TestReorderRolesRejectsPartialList(t *testing.T) {
	f := newFixture(t, nil)
	a := f.mustRole(t, "A", 1, 0)
	b := f.mustRole(t, "B", 2, 0)
	ctx := f.as(f.owner)

	_, err := f.svc.ReorderRoles(ctx, f.guildID.String(), []string{f.everyID.String(), a.String()})
	requireCode(t, err, codes.InvalidArgument, "reorder omitting a role")

	_, err = f.svc.ReorderRoles(ctx, f.guildID.String(),
		[]string{f.everyID.String(), a.String(), a.String()})
	requireCode(t, err, codes.InvalidArgument, "reorder listing a role twice")

	_, err = f.svc.ReorderRoles(ctx, f.guildID.String(),
		[]string{f.everyID.String(), a.String(), b.String(), uuid.NewString()})
	requireCode(t, err, codes.InvalidArgument, "reorder listing a foreign role")

	// @everyone is pinned to position 0 by guild_roles_default_at_zero, so an
	// ordering that moves it is refused before any write happens.
	_, err = f.svc.ReorderRoles(ctx, f.guildID.String(),
		[]string{a.String(), f.everyID.String(), b.String()})
	requireCode(t, err, codes.InvalidArgument, "reorder moving @everyone off position 0")

	roles, err := f.svc.ReorderRoles(ctx, f.guildID.String(),
		[]string{f.everyID.String(), b.String(), a.String()})
	if err != nil {
		t.Fatalf("reorder with the full list: %v", err)
	}
	if len(roles) != 3 || roles[0].ID != a {
		t.Fatalf("after reorder the strongest role is %v, want %s", roles[0].ID, a)
	}
}

// TestReorderRolesRespectsHierarchy asserts a manager cannot move a role they
// could not otherwise touch, in either direction.
func TestReorderRolesRespectsHierarchy(t *testing.T) {
	f := newFixture(t, nil)
	low := f.mustRole(t, "Low", 1, 0)
	modRole := f.mustRole(t, "Mod", 2, modPerms)
	high := f.mustRole(t, "High", 3, 0)
	mod := f.join(t, "mod", modRole)
	ctx := f.as(mod)

	// Swapping Mod and High would move the actor's own top role.
	_, err := f.svc.ReorderRoles(ctx, f.guildID.String(),
		[]string{f.everyID.String(), low.String(), high.String(), modRole.String()})
	requireCode(t, err, codes.PermissionDenied, "reorder across your own rank")

	// The owner, who outranks everything, may perform the same move.
	if _, err := f.svc.ReorderRoles(f.as(f.owner), f.guildID.String(),
		[]string{f.everyID.String(), low.String(), high.String(), modRole.String()}); err != nil {
		t.Fatalf("owner reorder: %v", err)
	}
}

// TestChannelOverwriteCannotGrantPermissionYouLack applies the escalation rule
// to overwrites, where clearing a deny grants just as effectively as setting an
// allow.
func TestChannelOverwriteCannotGrantPermissionYouLack(t *testing.T) {
	f := newFixture(t, nil)
	modRole := f.mustRole(t, "Mod", 5, modPerms)
	target := f.mustRole(t, "Target", 2, 0)
	mod := f.join(t, "mod", modRole)
	ctx := f.as(mod)

	_, err := f.svc.SetChannelOverwrite(ctx, f.chanID.String(), target.String(), "role",
		permissions.BanMembers.String(), "0")
	requireCode(t, err, codes.PermissionDenied, "allow a permission you lack")

	if _, err := f.svc.SetChannelOverwrite(ctx, f.chanID.String(), target.String(), "role",
		permissions.KickMembers.String(), "0"); err != nil {
		t.Fatalf("allow a permission you hold: %v", err)
	}

	// A role at or above the actor's rank is off limits regardless of the bits.
	above := f.mustRole(t, "Above", 7, 0)
	_, err = f.svc.SetChannelOverwrite(ctx, f.chanID.String(), above.String(), "role", "0", "0")
	requireCode(t, err, codes.PermissionDenied, "overwrite for a role above your rank")

	// Removing an overwrite that hands back a bit the actor lacks is refused for
	// the same reason setting it would be.
	f.mustSetOverwrite(t, target, permissions.TargetRole, 0, permissions.BanMembers)
	requireCode(t,
		f.svc.DeleteChannelOverwrite(ctx, f.chanID.String(), target.String(), "role"),
		codes.PermissionDenied, "delete an overwrite denying a permission you lack")
}

// TestChannelOverwriteRejectsForeignRole asserts the channel's guild is resolved
// from the channel, so a role from another guild cannot be pointed at it.
func TestChannelOverwriteRejectsForeignRole(t *testing.T) {
	f := newFixture(t, nil)
	other := newFixture(t, nil)
	foreign := other.mustRole(t, "Foreign", 1, 0)

	_, err := f.svc.SetChannelOverwrite(f.as(f.owner), f.chanID.String(), foreign.String(), "role", "0", "0")
	requireCode(t, err, codes.NotFound, "overwrite for a role in another guild")
}

// TestListRolesRequiresMembership keeps a stranger from enumerating a guild's
// hierarchy.
func TestListRolesRequiresMembership(t *testing.T) {
	f := newFixture(t, nil)
	stranger := f.join(t, "stranger", uuid.Nil)
	if _, err := f.pool.Exec(f.ctx,
		`DELETE FROM guild_members WHERE guild_id = $1 AND user_id = $2`, f.guildID, stranger); err != nil {
		t.Fatalf("remove membership: %v", err)
	}

	_, err := f.svc.ListRoles(f.as(stranger), f.guildID.String())
	requireCode(t, err, codes.PermissionDenied, "list roles as a non-member")

	roles, err := f.svc.ListRoles(f.as(f.owner), f.guildID.String())
	if err != nil {
		t.Fatalf("list roles as the owner: %v", err)
	}
	if len(roles) != 1 || roles[0].ID != f.everyID {
		t.Fatalf("roles = %v, want just @everyone", roles)
	}
}

// TestUnauthenticatedIsRejected asserts no RPC falls back to an anonymous
// identity when the interceptor did not populate one.
func TestUnauthenticatedIsRejected(t *testing.T) {
	f := newFixture(t, nil)

	_, err := f.svc.ListRoles(f.ctx, f.guildID.String())
	requireCode(t, err, codes.Unauthenticated, "list roles without auth")

	_, err = f.svc.CreateRole(f.ctx, f.guildID.String(), "X", 0, "0", false, false, 1)
	requireCode(t, err, codes.Unauthenticated, "create a role without auth")
}

// TestEpochIsBumpedOnMutation is the cache-invalidation test, written
// behaviourally rather than by peeking at the epoch key: a permission answer is
// warmed into the cache, the role behind it is changed, and the next answer must
// reflect the change. Without the BumpEpoch call the stale ALLOW would survive
// for the full 30-second value TTL.
func TestEpochIsBumpedOnMutation(t *testing.T) {
	c := newTestCache(t)
	f := newFixture(t, c)

	role := f.mustRole(t, "Kicker", 3, permissions.ViewChannel|permissions.KickMembers)
	member := f.join(t, "member", role)

	before, err := f.perms.Guild(f.ctx, f.guildID, member)
	if err != nil {
		t.Fatalf("resolve permissions: %v", err)
	}
	if !before.Has(permissions.KickMembers) {
		t.Fatalf("setup: member should start with KickMembers, got %s", before.Names())
	}

	// Revoke it through the service, as the owner (who outranks everything).
	cleared := permissions.ViewChannel.String()
	if _, err := f.svc.UpdateRole(f.as(f.owner), f.guildID.String(), role.String(),
		nil, nil, &cleared, nil, nil); err != nil {
		t.Fatalf("update role: %v", err)
	}

	after, err := f.perms.Guild(f.ctx, f.guildID, member)
	if err != nil {
		t.Fatalf("re-resolve permissions: %v", err)
	}
	if after.Has(permissions.KickMembers) {
		t.Fatal("permission cache was not invalidated: KickMembers survived the revocation")
	}

	// Role assignment must invalidate too.
	other := f.mustRole(t, "Banner", 4, permissions.BanMembers)
	if _, err := f.svc.AddMemberRole(f.as(f.owner), f.guildID.String(), member.String(), other.String()); err != nil {
		t.Fatalf("assign role: %v", err)
	}
	grown, err := f.perms.Guild(f.ctx, f.guildID, member)
	if err != nil {
		t.Fatalf("re-resolve permissions: %v", err)
	}
	if !grown.Has(permissions.BanMembers) {
		t.Fatal("permission cache was not invalidated: the newly granted role is not visible")
	}
}

// TestListPermissionDefinitions asserts the catalog RPC exposes every allocated
// bit, in a stable order, with a group — a client's permission editor is built
// from this and must not reshuffle between refreshes.
func TestListPermissionDefinitions(t *testing.T) {
	defs := ListPermissionDefinitions()

	if len(defs) != len(permissions.Named) {
		t.Fatalf("got %d definitions, want %d", len(defs), len(permissions.Named))
	}

	var union permissions.Bits
	for i, d := range defs {
		if d.Name == "" {
			t.Fatalf("definition %d has no name", i)
		}
		if d.Group == "" {
			t.Fatalf("definition %q has no group", d.Name)
		}
		if d.Bit == 0 || d.Bit&(d.Bit-1) != 0 {
			t.Fatalf("definition %q has %d bits set, want exactly 1", d.Name, d.Bit)
		}
		if i > 0 && defs[i-1].Bit >= d.Bit {
			t.Fatalf("definitions are not sorted ascending at index %d (%s after %s)",
				i, d.Name, defs[i-1].Name)
		}
		union |= d.Bit
	}
	if union != permissions.All {
		t.Fatalf("definitions cover %s, want permissions.All (%s)", union, permissions.All)
	}

	// Repeated calls must agree: the source is a Go map, whose iteration order is
	// randomized per range.
	for i := 0; i < 5; i++ {
		again := ListPermissionDefinitions()
		for j := range defs {
			if again[j] != defs[j] {
				t.Fatalf("ListPermissionDefinitions is not deterministic at index %d", j)
			}
		}
	}
}
