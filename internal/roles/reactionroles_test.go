package roles

import (
	"math/rand"
	"strconv"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
)

// mustMessage inserts a message in the fixture's channel and returns its id.
//
// Reaction-role bindings carry a foreign key to messages, so a binding cannot be
// configured against an id that was never posted — which is itself part of the
// contract, since a binding pinned to nothing would be permanently dead.
//
// The id is random rather than sequential because messages.id is a snowflake
// assigned outside the database, and the tests in this package share one.
func (f *fixture) mustMessage(t *testing.T) int64 {
	t.Helper()
	id := rand.Int63n(1 << 62)
	if _, err := f.pool.Exec(f.ctx,
		`INSERT INTO messages (id, room_id, author_id, content) VALUES ($1, $2, $3, 'react here')`,
		id, f.chanID, f.owner,
	); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	return id
}

// holdsRole reports whether userID holds roleID in the fixture's guild.
func (f *fixture) holdsRole(t *testing.T, userID, roleID uuid.UUID) bool {
	t.Helper()
	var held bool
	if err := f.pool.QueryRow(f.ctx,
		`SELECT EXISTS(SELECT 1 FROM role_members WHERE role_id = $1 AND user_id = $2)`,
		roleID, userID).Scan(&held); err != nil {
		t.Fatalf("check role membership: %v", err)
	}
	return held
}

// TestReactionRoleToggleGrantsAndRevokes is the happy path for the default mode.
func TestReactionRoleToggleGrantsAndRevokes(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	roleID := f.mustRole(t, "Blue", 1, permissions.SendMessages)
	msgID := f.mustMessage(t)
	member := f.join(t, "member", uuid.Nil)

	if _, err := rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), "🔵", roleID.String(), ModeToggle, ""); err != nil {
		t.Fatalf("ConfigureReactionRole: %v", err)
	}

	effect, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, "🔵")
	if err != nil {
		t.Fatalf("OnReactionAdded: %v", err)
	}
	if !effect.Matched || !effect.Granted {
		t.Fatalf("expected a grant, got %+v", effect)
	}
	if !f.holdsRole(t, member, roleID) {
		t.Fatal("expected the member to hold the reaction role")
	}

	effect, err = rr.OnReactionRemoved(f.ctx, f.chanID, msgID, member, "🔵")
	if err != nil {
		t.Fatalf("OnReactionRemoved: %v", err)
	}
	if !effect.Revoked {
		t.Fatalf("expected a revoke, got %+v", effect)
	}
	if f.holdsRole(t, member, roleID) {
		t.Fatal("expected the reaction role to be revoked")
	}
}

// TestReactionRoleCannotGrantRoleAboveConfigurerRank is the central
// privilege-escalation test: the refusal happens at CONFIGURATION time, before
// any binding exists for anyone to react to.
func TestReactionRoleCannotGrantRoleAboveConfigurerRank(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	// A moderator who really may manage roles, at position 1.
	modRole := f.mustRole(t, "Moderator", 1, permissions.DefaultEveryone|permissions.ManageRoles)
	mod := f.join(t, "mod", modRole)

	// The role they would like to hand out sits above them.
	senior := f.mustRole(t, "Senior", 5, permissions.SendMessages)
	msgID := f.mustMessage(t)

	_, err := rr.ConfigureReactionRole(f.as(mod),
		f.chanID.String(), itoa(msgID), "⭐", senior.String(), ModeToggle, "")
	requireCode(t, err, codes.PermissionDenied, "reaction role above the configurer's rank")

	// And nothing was written, so a later reaction cannot pick it up either.
	effect, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, mod, "⭐")
	if err != nil {
		t.Fatalf("OnReactionAdded: %v", err)
	}
	if effect.Matched {
		t.Fatal("a refused configuration must leave no binding behind")
	}
}

// TestReactionRoleCannotGrantUnheldPermissions covers what the hierarchy check
// alone misses. The role here is BELOW the moderator's rank, so the rank rule
// passes; it carries ADMINISTRATOR, which the moderator does not hold, and
// without the "cannot grant what you lack" rule this would be a one-emoji route
// to owning the guild.
func TestReactionRoleCannotGrantUnheldPermissions(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	modRole := f.mustRole(t, "Moderator", 5, permissions.DefaultEveryone|permissions.ManageRoles)
	mod := f.join(t, "mod", modRole)

	sneaky := f.mustRole(t, "Secretly Admin", 1, permissions.Administrator)
	msgID := f.mustMessage(t)

	_, err := rr.ConfigureReactionRole(f.as(mod),
		f.chanID.String(), itoa(msgID), "😈", sneaky.String(), ModeToggle, "")
	requireCode(t, err, codes.PermissionDenied, "reaction role granting ADMINISTRATOR")
}

// TestReactionRoleGrantRecheckedAfterDemotion is the grant-time half of the
// defence. The binding is configured legitimately and only then does its author
// lose the authority behind it — at which point the binding must stop working,
// rather than outliving the standing that justified it.
func TestReactionRoleGrantRecheckedAfterDemotion(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	modRole := f.mustRole(t, "Moderator", 5,
		permissions.DefaultEveryone|permissions.ManageRoles|permissions.ManageMessages)
	mod := f.join(t, "mod", modRole)
	target := f.mustRole(t, "Helper", 1, permissions.ManageMessages)
	msgID := f.mustMessage(t)

	if _, err := rr.ConfigureReactionRole(f.as(mod),
		f.chanID.String(), itoa(msgID), "🛠", target.String(), ModeToggle, ""); err != nil {
		t.Fatalf("ConfigureReactionRole: %v", err)
	}

	// The moderator is demoted out of their role entirely.
	if _, err := f.pool.Exec(f.ctx,
		`DELETE FROM role_members WHERE role_id = $1 AND user_id = $2`, modRole, mod); err != nil {
		t.Fatalf("demote moderator: %v", err)
	}

	member := f.join(t, "member", uuid.Nil)
	effect, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, "🛠")
	requireCode(t, err, codes.PermissionDenied, "grant by a demoted configurer")
	if effect.Granted {
		t.Fatal("a demoted configurer's binding must not grant")
	}
	if f.holdsRole(t, member, target) {
		t.Fatal("no role should have been granted")
	}
}

// TestReactionRolePickOneRemovesSibling covers the mutual-exclusion mode,
// including the part the caller has to finish: the sibling's now-meaningless
// reaction is reported so chat can clear it.
func TestReactionRolePickOneRemovesSibling(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	red := f.mustRole(t, "Red", 1, permissions.SendMessages)
	blue := f.mustRole(t, "Blue", 2, permissions.SendMessages)
	msgID := f.mustMessage(t)
	member := f.join(t, "member", uuid.Nil)

	for _, tc := range []struct {
		emoji string
		role  uuid.UUID
	}{{"🔴", red}, {"🔵", blue}} {
		if _, err := rr.ConfigureReactionRole(f.as(f.owner),
			f.chanID.String(), itoa(msgID), tc.emoji, tc.role.String(), ModePickOne, "colour"); err != nil {
			t.Fatalf("ConfigureReactionRole(%s): %v", tc.emoji, err)
		}
	}

	if _, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, "🔴"); err != nil {
		t.Fatalf("OnReactionAdded(red): %v", err)
	}
	if !f.holdsRole(t, member, red) {
		t.Fatal("expected the member to hold Red")
	}

	effect, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, "🔵")
	if err != nil {
		t.Fatalf("OnReactionAdded(blue): %v", err)
	}
	if !f.holdsRole(t, member, blue) {
		t.Fatal("expected the member to hold Blue")
	}
	if f.holdsRole(t, member, red) {
		t.Fatal("pick-one must revoke the sibling role")
	}

	if len(effect.StaleReactions) != 1 {
		t.Fatalf("expected exactly one stale reaction to clear, got %+v", effect.StaleReactions)
	}
	stale := effect.StaleReactions[0]
	if stale.Emoji != "🔴" || stale.MessageID != msgID || stale.UserID != member || stale.ChannelID != f.chanID {
		t.Fatalf("stale reaction does not identify the sibling: %+v", stale)
	}
}

// TestReactionRoleVerifyNeverRevokes: the add-only mode exists precisely so that
// a member tidying up their reactions cannot un-verify themselves.
func TestReactionRoleVerifyNeverRevokes(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	roleID := f.mustRole(t, "Verified", 1, permissions.SendMessages)
	msgID := f.mustMessage(t)
	member := f.join(t, "member", uuid.Nil)

	if _, err := rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), "✅", roleID.String(), ModeVerify, ""); err != nil {
		t.Fatalf("ConfigureReactionRole: %v", err)
	}

	if _, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, "✅"); err != nil {
		t.Fatalf("OnReactionAdded: %v", err)
	}

	effect, err := rr.OnReactionRemoved(f.ctx, f.chanID, msgID, member, "✅")
	if err != nil {
		t.Fatalf("OnReactionRemoved: %v", err)
	}
	if effect.Revoked {
		t.Fatal("a verify-only binding must never revoke")
	}
	if !effect.Matched {
		t.Fatal("a verify-only binding should still report the match, so a caller can tell it apart from a miss")
	}
	if !f.holdsRole(t, member, roleID) {
		t.Fatal("expected the member to keep the verified role")
	}
}

// TestReactionRoleCustomEmoji: custom emoji reach chat as "custom:<uuid>", and a
// binding must match that form as readily as a unicode cluster.
func TestReactionRoleCustomEmoji(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	var emojiID uuid.UUID
	if err := f.pool.QueryRow(f.ctx, `
		INSERT INTO custom_emojis (guild_id, name, file_url, content_type, creator_id)
		VALUES ($1, 'party', 'http://example.invalid/party.png', 'image/png', $2)
		RETURNING id
	`, f.guildID, f.owner).Scan(&emojiID); err != nil {
		t.Fatalf("seed custom emoji: %v", err)
	}

	roleID := f.mustRole(t, "Partygoer", 1, permissions.SendMessages)
	msgID := f.mustMessage(t)
	member := f.join(t, "member", uuid.Nil)

	// Configured in the upper-case form a sloppy client might send; it must be
	// canonicalized on the way in, or the lookup below would miss.
	raw := "custom:" + emojiID.String()
	if _, err := rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), raw, roleID.String(), ModeToggle, ""); err != nil {
		t.Fatalf("ConfigureReactionRole: %v", err)
	}

	effect, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, raw)
	if err != nil {
		t.Fatalf("OnReactionAdded: %v", err)
	}
	if !effect.Granted {
		t.Fatalf("expected a custom-emoji reaction to grant, got %+v", effect)
	}
}

// TestUnboundReactionIsNotAnError: the overwhelmingly common case is a reaction
// that means nothing, and it must cost one lookup and produce no error — this
// runs inside chat's reaction handler.
func TestUnboundReactionIsNotAnError(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	msgID := f.mustMessage(t)
	member := f.join(t, "member", uuid.Nil)

	effect, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, "👍")
	if err != nil {
		t.Fatalf("OnReactionAdded on an unbound reaction: %v", err)
	}
	if effect.Matched {
		t.Fatal("an unbound reaction must not report a match")
	}
}

// TestReactionRoleGrantBumpsEpoch is the cache-invalidation guarantee, asserted
// behaviourally rather than by peeking at the epoch key: a decision cached before
// the grant must not survive it. Without the BumpEpoch in the grant path the
// stale answer would be served for the full 30-second value TTL, which is a
// member holding a role the server refuses to honour.
func TestReactionRoleGrantBumpsEpoch(t *testing.T) {
	c := newTestCache(t)
	f := newFixture(t, c)
	rr := NewReactionRoleService(f.svc)

	roleID := f.mustRole(t, "Helper", 1, permissions.ManageMessages)
	msgID := f.mustMessage(t)
	member := f.join(t, "member", uuid.Nil)

	// Warm the cache with the pre-grant answer.
	before, err := f.perms.Guild(f.ctx, f.guildID, member)
	if err != nil {
		t.Fatalf("resolve permissions before the grant: %v", err)
	}
	if before.Has(permissions.ManageMessages) {
		t.Fatal("fixture is wrong: the member should not start with MANAGE_MESSAGES")
	}

	if _, err := rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), "🧹", roleID.String(), ModeToggle, ""); err != nil {
		t.Fatalf("ConfigureReactionRole: %v", err)
	}
	if _, err := rr.OnReactionAdded(f.ctx, f.chanID, msgID, member, "🧹"); err != nil {
		t.Fatalf("OnReactionAdded: %v", err)
	}

	after, err := f.perms.Guild(f.ctx, f.guildID, member)
	if err != nil {
		t.Fatalf("resolve permissions after the grant: %v", err)
	}
	if !after.Has(permissions.ManageMessages) {
		t.Fatal("the cached pre-grant decision survived the grant: the permission epoch was not bumped")
	}
}

// TestPickOneRequiresGroupKey pins the mode/group_key pairing, which the schema
// also CHECKs. A group on a toggle binding would be a setting that does nothing.
func TestPickOneRequiresGroupKey(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	roleID := f.mustRole(t, "Red", 1, permissions.SendMessages)
	msgID := f.mustMessage(t)

	_, err := rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), "🔴", roleID.String(), ModePickOne, "")
	requireCode(t, err, codes.InvalidArgument, "pick_one with no group_key")

	_, err = rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), "🔴", roleID.String(), ModeToggle, "colour")
	requireCode(t, err, codes.InvalidArgument, "group_key on a toggle binding")
}

// TestDuplicateBindingIsRefused: silently retargeting an existing binding would
// let one administrator redirect another's without leaving a trace of the role
// that used to be there.
func TestDuplicateBindingIsRefused(t *testing.T) {
	f := newFixture(t, nil)
	rr := NewReactionRoleService(f.svc)

	first := f.mustRole(t, "First", 1, permissions.SendMessages)
	second := f.mustRole(t, "Second", 2, permissions.SendMessages)
	msgID := f.mustMessage(t)

	if _, err := rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), "🎉", first.String(), ModeToggle, ""); err != nil {
		t.Fatalf("ConfigureReactionRole: %v", err)
	}

	_, err := rr.ConfigureReactionRole(f.as(f.owner),
		f.chanID.String(), itoa(msgID), "🎉", second.String(), ModeToggle, "")
	requireCode(t, err, codes.AlreadyExists, "rebinding an emoji already in use on the message")
}

// itoa renders a message id the way the wire carries it.
func itoa(id int64) string { return strconv.FormatInt(id, 10) }
