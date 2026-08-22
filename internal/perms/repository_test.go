package perms

import (
	"strings"
	"testing"

	apperr "github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
)

// TestListRolesOrdersByPositionDesc pins the ordering contract: strongest first,
// @everyone last.
func TestListRolesOrdersByPositionDesc(t *testing.T) {
	f := newFixture(t, nil)
	f.mustRole(t, "Low", 1, 0, false)
	f.mustRole(t, "High", 9, 0, false)

	roles, err := f.repo.ListRoles(f.ctx, f.guildID)
	if err != nil {
		t.Fatalf("ListRoles: %v", err)
	}
	if len(roles) != 3 {
		t.Fatalf("got %d roles, want 3", len(roles))
	}
	if roles[0].Name != "High" || roles[1].Name != "Low" || !roles[2].IsDefault {
		t.Fatalf("unexpected order: %s, %s, %s", roles[0].Name, roles[1].Name, roles[2].Name)
	}
	if roles[2].Permissions != permissions.DefaultEveryone {
		t.Fatalf("@everyone permissions %d, want %d", roles[2].Permissions, permissions.DefaultEveryone)
	}
}

// TestCreateRolePositionCollisionIsConflict checks that the uniqueness that
// makes hierarchy comparisons total is reported as a Conflict rather than an
// opaque Internal.
func TestCreateRolePositionCollisionIsConflict(t *testing.T) {
	f := newFixture(t, nil)
	f.mustRole(t, "First", 1, 0, false)

	err := f.repo.CreateRole(f.ctx, &Role{GuildID: f.guildID, Name: "Second", Position: 1})
	if !apperr.IsConflict(err) {
		t.Fatalf("want Conflict, got %v", err)
	}
}

// TestAddMemberRoleRejectsEveryone is the invariant SQL cannot express:
// role_members would happily store a row granting @everyone, and the resolver
// would ignore it, so the write has to be refused here.
func TestAddMemberRoleRejectsEveryone(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "member")

	err := f.repo.AddMemberRole(f.ctx, f.everyID, f.guildID, user, f.owner)
	if err == nil {
		t.Fatal("AddMemberRole accepted the @everyone role")
	}
	if !strings.Contains(err.Error(), "@everyone") {
		t.Fatalf("unhelpful error: %v", err)
	}

	var n int
	if err := f.pool.QueryRow(f.ctx,
		`SELECT COUNT(*) FROM role_members WHERE role_id = $1`, f.everyID).Scan(&n); err != nil {
		t.Fatalf("count role_members: %v", err)
	}
	if n != 0 {
		t.Fatalf("%d @everyone grants were written", n)
	}
}

// TestAddMemberRoleRejectsNonMember stops a grant that would silently
// pre-authorize a user the moment they join.
func TestAddMemberRoleRejectsNonMember(t *testing.T) {
	f := newFixture(t, nil)
	outsider := f.mustJoin(t, "outsider")
	if _, err := f.pool.Exec(f.ctx,
		`DELETE FROM guild_members WHERE guild_id = $1 AND user_id = $2`, f.guildID, outsider); err != nil {
		t.Fatalf("remove membership: %v", err)
	}
	roleID := f.mustRole(t, "Staff", 1, 0, false)

	if err := f.repo.AddMemberRole(f.ctx, roleID, f.guildID, outsider, f.owner); err == nil {
		t.Fatal("AddMemberRole accepted a non-member")
	}
}

// TestAddMemberRoleIsIdempotent checks a repeated grant is a no-op, so a retried
// admin action does not surface as a spurious conflict.
func TestAddMemberRoleIsIdempotent(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "twice")
	roleID := f.mustRole(t, "Staff", 1, 0, false)

	f.mustGrant(t, roleID, user)
	f.mustGrant(t, roleID, user)

	ids, err := f.repo.ListMemberRoleIDs(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("ListMemberRoleIDs: %v", err)
	}
	if len(ids) != 1 || ids[0] != roleID {
		t.Fatalf("got %v, want [%s]", ids, roleID)
	}
}

// TestRemoveMemberRoleNotFound checks that revoking a role the user never held
// is reported rather than silently succeeding.
func TestRemoveMemberRoleNotFound(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "nope")
	roleID := f.mustRole(t, "Staff", 1, 0, false)

	if err := f.repo.RemoveMemberRole(f.ctx, roleID, user); !apperr.IsNotFound(err) {
		t.Fatalf("want NotFound, got %v", err)
	}
}

// TestDeleteRoleRejectsEveryone: @everyone is implied by membership, so removing
// it would leave members with no baseline at all.
func TestDeleteRoleRejectsEveryone(t *testing.T) {
	f := newFixture(t, nil)
	if err := f.repo.DeleteRole(f.ctx, f.everyID); err == nil {
		t.Fatal("DeleteRole removed the @everyone role")
	}
	if _, err := f.repo.GetRole(f.ctx, f.everyID); err != nil {
		t.Fatalf("@everyone role disappeared: %v", err)
	}
}

// TestDeleteRoleClearsOverwrites: channel_overwrites.target_id is polymorphic
// and has no foreign key, so the cleanup has to be explicit or the rows leak
// forever.
func TestDeleteRoleClearsOverwrites(t *testing.T) {
	f := newFixture(t, nil)
	roleID := f.mustRole(t, "Doomed", 1, 0, false)
	f.mustOverwrite(t, roleID, TargetRole, permissions.ManageMessages, 0)

	if err := f.repo.DeleteRole(f.ctx, roleID); err != nil {
		t.Fatalf("DeleteRole: %v", err)
	}

	ows, err := f.repo.ListOverwrites(f.ctx, f.chanID)
	if err != nil {
		t.Fatalf("ListOverwrites: %v", err)
	}
	for _, o := range ows {
		if o.TargetID == roleID {
			t.Fatalf("overwrite for the deleted role survived: %+v", o)
		}
	}
}

// TestUpdateRoleIgnoresPosition documents that position is owned by
// ReorderRoles: a bulk renumber cannot be done one row at a time without
// transiently breaking the uniqueness constraint.
func TestUpdateRoleIgnoresPosition(t *testing.T) {
	f := newFixture(t, nil)
	roleID := f.mustRole(t, "Staff", 1, 0, false)

	role, err := f.repo.GetRole(f.ctx, roleID)
	if err != nil {
		t.Fatalf("GetRole: %v", err)
	}
	role.Name = "Renamed"
	role.Permissions = permissions.BanMembers
	role.Position = 7
	if err := f.repo.UpdateRole(f.ctx, role); err != nil {
		t.Fatalf("UpdateRole: %v", err)
	}

	got, err := f.repo.GetRole(f.ctx, roleID)
	if err != nil {
		t.Fatalf("GetRole: %v", err)
	}
	if got.Name != "Renamed" || got.Permissions != permissions.BanMembers {
		t.Fatalf("mutable fields not written: %+v", got)
	}
	if got.Position != 1 {
		t.Fatalf("position changed to %d; UpdateRole must leave it alone", got.Position)
	}
}

// TestReorderRolesRewritesPositions exercises the deferred-constraint path: the
// new ordering swaps two roles, which is only writable because the uniqueness
// check is postponed to commit.
func TestReorderRolesRewritesPositions(t *testing.T) {
	f := newFixture(t, nil)
	low := f.mustRole(t, "Low", 1, 0, false)
	high := f.mustRole(t, "High", 2, 0, false)

	if err := f.repo.ReorderRoles(f.ctx, f.guildID, []uuid.UUID{f.everyID, high, low}); err != nil {
		t.Fatalf("ReorderRoles: %v", err)
	}

	roles, err := f.repo.ListRoles(f.ctx, f.guildID)
	if err != nil {
		t.Fatalf("ListRoles: %v", err)
	}
	byID := map[uuid.UUID]int32{}
	for _, r := range roles {
		byID[r.ID] = r.Position
	}
	if byID[f.everyID] != 0 || byID[high] != 1 || byID[low] != 2 {
		t.Fatalf("positions after reorder: everyone=%d high=%d low=%d",
			byID[f.everyID], byID[high], byID[low])
	}
}

// TestReorderRolesRejectsBadInput covers the three ways a caller can hand over
// an ordering that is not a permutation of the guild's roles, plus moving
// @everyone off position 0.
func TestReorderRolesRejectsBadInput(t *testing.T) {
	f := newFixture(t, nil)
	a := f.mustRole(t, "A", 1, 0, false)
	b := f.mustRole(t, "B", 2, 0, false)

	cases := map[string][]uuid.UUID{
		"partial list":       {f.everyID, a},
		"duplicate":          {f.everyID, a, a},
		"foreign role":       {f.everyID, a, uuid.New()},
		"everyone not first": {a, f.everyID, b},
	}
	for name, ids := range cases {
		t.Run(name, func(t *testing.T) {
			if err := f.repo.ReorderRoles(f.ctx, f.guildID, ids); err == nil {
				t.Fatal("ReorderRoles accepted an invalid ordering")
			}
		})
	}

	// The original ordering must be untouched after every rejection.
	roles, err := f.repo.ListRoles(f.ctx, f.guildID)
	if err != nil {
		t.Fatalf("ListRoles: %v", err)
	}
	for _, r := range roles {
		switch r.ID {
		case f.everyID:
			if r.Position != 0 {
				t.Fatalf("@everyone moved to %d", r.Position)
			}
		case a:
			if r.Position != 1 {
				t.Fatalf("role A moved to %d", r.Position)
			}
		case b:
			if r.Position != 2 {
				t.Fatalf("role B moved to %d", r.Position)
			}
		}
	}
}

// TestSetOverwriteUpsertsAndRejectsOverlap checks the replace-in-place behaviour
// and that the database's disjointness CHECK surfaces as BadRequest.
func TestSetOverwriteUpsertsAndRejectsOverlap(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "target")

	f.mustOverwrite(t, user, TargetMember, permissions.ManageMessages, 0)
	f.mustOverwrite(t, user, TargetMember, 0, permissions.SendMessages)

	ows, err := f.repo.ListOverwrites(f.ctx, f.chanID)
	if err != nil {
		t.Fatalf("ListOverwrites: %v", err)
	}
	if len(ows) != 1 {
		t.Fatalf("got %d overwrites, want 1 (upsert, not insert)", len(ows))
	}
	if ows[0].Allow != 0 || ows[0].Deny != permissions.SendMessages {
		t.Fatalf("overwrite not replaced: %+v", ows[0])
	}

	err = f.repo.SetOverwrite(f.ctx, &Overwrite{
		ChannelID:  f.chanID,
		TargetID:   user,
		TargetType: TargetMember,
		Allow:      permissions.SendMessages,
		Deny:       permissions.SendMessages,
	})
	if err == nil {
		t.Fatal("SetOverwrite accepted an allow/deny overlap")
	}

	if err := f.repo.SetOverwrite(f.ctx, &Overwrite{
		ChannelID:  f.chanID,
		TargetID:   user,
		TargetType: "everyone",
	}); err == nil {
		t.Fatal("SetOverwrite accepted an unknown target type")
	}
}

// TestDeleteOverwrite checks removal and the NotFound on a second attempt.
func TestDeleteOverwrite(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "target")
	f.mustOverwrite(t, user, TargetMember, permissions.ManageMessages, 0)

	if err := f.repo.DeleteOverwrite(f.ctx, f.chanID, user, TargetMember); err != nil {
		t.Fatalf("DeleteOverwrite: %v", err)
	}
	if err := f.repo.DeleteOverwrite(f.ctx, f.chanID, user, TargetMember); !apperr.IsNotFound(err) {
		t.Fatalf("want NotFound on second delete, got %v", err)
	}
}
