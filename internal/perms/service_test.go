package perms

import (
	stderrors "errors"
	"math"
	"strings"
	"testing"

	apperr "github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
)

// TestGuildOwnerResolvesToAll pins the rule that ownership beats everything.
// The owner is not even seeded as a member here, because owner identity is
// checked before membership.
func TestGuildOwnerResolvesToAll(t *testing.T) {
	f := newFixture(t, nil)

	got, err := f.svc.Guild(f.ctx, f.guildID, f.owner)
	if err != nil {
		t.Fatalf("Guild: %v", err)
	}
	if got != permissions.All {
		t.Fatalf("owner got %d, want All (%d)", got, permissions.All)
	}
}

// TestGuildMemberWithOnlyEveryone checks the baseline: a member holding no
// explicit role resolves to exactly the @everyone bits, no more and no less.
func TestGuildMemberWithOnlyEveryone(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "plain")

	got, err := f.svc.Guild(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("Guild: %v", err)
	}
	if got != permissions.DefaultEveryone {
		t.Fatalf("member got %d, want DefaultEveryone (%d)", got, permissions.DefaultEveryone)
	}
}

// TestGuildNonMemberResolvesToZero proves a user outside the guild gets nothing
// rather than a NotFound, so callers can treat "no bits" uniformly as denial.
func TestGuildNonMemberResolvesToZero(t *testing.T) {
	f := newFixture(t, nil)
	stranger := f.mustJoin(t, "stranger")
	if _, err := f.pool.Exec(f.ctx,
		`DELETE FROM guild_members WHERE guild_id = $1 AND user_id = $2`, f.guildID, stranger); err != nil {
		t.Fatalf("remove membership: %v", err)
	}

	got, err := f.svc.Guild(f.ctx, f.guildID, stranger)
	if err != nil {
		t.Fatalf("Guild: %v", err)
	}
	if got != 0 {
		t.Fatalf("non-member got %d, want 0", got)
	}
}

// TestGuildRoleGrantAddsBits checks that an explicit role unions its bits on top
// of @everyone.
func TestGuildRoleGrantAddsBits(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "mod")
	roleID := f.mustRole(t, "Moderator", 1, permissions.ManageMessages|permissions.KickMembers, false)
	f.mustGrant(t, roleID, user)

	got, err := f.svc.Guild(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("Guild: %v", err)
	}
	want := permissions.DefaultEveryone | permissions.ManageMessages | permissions.KickMembers
	if got != want {
		t.Fatalf("role holder got %d, want %d", got, want)
	}
}

// TestChannelOverwriteAllowsBitLackedGuildWide is the private-channel case: a
// member-scoped overwrite grants a permission the member does not have anywhere
// else, and the guild-level answer must stay unchanged.
func TestChannelOverwriteAllowsBitLackedGuildWide(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "guest")
	f.mustOverwrite(t, user, TargetMember, permissions.ManageMessages, 0)

	guild, err := f.svc.Guild(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("Guild: %v", err)
	}
	if guild.Has(permissions.ManageMessages) {
		t.Fatalf("guild-wide permissions leaked the channel overwrite: %d", guild)
	}

	chn, err := f.svc.Channel(f.ctx, f.chanID, user)
	if err != nil {
		t.Fatalf("Channel: %v", err)
	}
	if !chn.Has(permissions.ManageMessages) {
		t.Fatalf("channel overwrite did not grant ManageMessages: %d", chn)
	}
	if want := permissions.DefaultEveryone | permissions.ManageMessages; chn != want {
		t.Fatalf("channel got %d, want %d", chn, want)
	}
}

// TestChannelOverwriteDenyRemovesBit checks that an @everyone role overwrite can
// take a permission away inside one channel without touching the guild answer.
func TestChannelOverwriteDenyRemovesBit(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "muted")
	f.mustOverwrite(t, f.everyID, TargetRole, 0, permissions.SendMessages)

	chn, err := f.svc.Channel(f.ctx, f.chanID, user)
	if err != nil {
		t.Fatalf("Channel: %v", err)
	}
	if chn.Has(permissions.SendMessages) {
		t.Fatalf("deny overwrite was ignored: %d", chn)
	}
	if want := permissions.DefaultEveryone &^ permissions.SendMessages; chn != want {
		t.Fatalf("channel got %d, want %d", chn, want)
	}

	guild, err := f.svc.Guild(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("Guild: %v", err)
	}
	if !guild.Has(permissions.SendMessages) {
		t.Fatalf("channel deny leaked into the guild answer: %d", guild)
	}
}

// TestRequireGuildNamesMissingPermission is the point of routing Require*
// through permissions.Missing: the error has to say which bit was lacking, and
// must not list bits the caller already held.
func TestRequireGuildNamesMissingPermission(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "hopeful")

	err := f.svc.RequireGuild(f.ctx, f.guildID, user,
		permissions.ViewChannel|permissions.ManageRoles|permissions.BanMembers)
	if err == nil {
		t.Fatal("RequireGuild allowed a member without ManageRoles or BanMembers")
	}

	var appErr *apperr.AppError
	if !stderrors.As(err, &appErr) {
		t.Fatalf("want *errors.AppError, got %T: %v", err, err)
	}
	msg := appErr.Message
	if !strings.Contains(msg, "MANAGE_ROLES") || !strings.Contains(msg, "BAN_MEMBERS") {
		t.Fatalf("error does not name the missing permissions: %q", msg)
	}
	// ViewChannel is part of DefaultEveryone, so it was held and must not appear.
	if strings.Contains(msg, "VIEW_CHANNEL") {
		t.Fatalf("error names a permission the member already had: %q", msg)
	}

	// A requirement the member does satisfy passes.
	if err := f.svc.RequireGuild(f.ctx, f.guildID, user, permissions.ViewChannel); err != nil {
		t.Fatalf("RequireGuild rejected a held permission: %v", err)
	}
}

// TestRequireChannelNamesMissingPermission mirrors the guild case for the
// channel path, using a deny so the missing bit is one the member holds
// guild-wide.
func TestRequireChannelNamesMissingPermission(t *testing.T) {
	f := newFixture(t, nil)
	user := f.mustJoin(t, "quiet")
	f.mustOverwrite(t, f.everyID, TargetRole, 0, permissions.SendMessages)

	err := f.svc.RequireChannel(f.ctx, f.chanID, user, permissions.SendMessages)
	if err == nil {
		t.Fatal("RequireChannel allowed a denied permission")
	}
	var appErr *apperr.AppError
	if !stderrors.As(err, &appErr) {
		t.Fatalf("want *errors.AppError, got %T: %v", err, err)
	}
	if !strings.Contains(appErr.Message, "SEND_MESSAGES") {
		t.Fatalf("error does not name SEND_MESSAGES: %q", appErr.Message)
	}
}

// TestTopRolePosition covers the three hierarchy cases: the owner outranks
// everything, a plain member sits at @everyone's floor, and a role holder
// reports their strongest role.
func TestTopRolePosition(t *testing.T) {
	f := newFixture(t, nil)

	owner, err := f.svc.TopRolePosition(f.ctx, f.guildID, f.owner)
	if err != nil {
		t.Fatalf("TopRolePosition(owner): %v", err)
	}
	if owner != math.MaxInt32 {
		t.Fatalf("owner position %d, want MaxInt32", owner)
	}

	plain := f.mustJoin(t, "plain")
	got, err := f.svc.TopRolePosition(f.ctx, f.guildID, plain)
	if err != nil {
		t.Fatalf("TopRolePosition(member): %v", err)
	}
	if got != 0 {
		t.Fatalf("plain member position %d, want 0", got)
	}

	holder := f.mustJoin(t, "holder")
	low := f.mustRole(t, "Low", 1, 0, false)
	high := f.mustRole(t, "High", 5, 0, false)
	f.mustGrant(t, low, holder)
	f.mustGrant(t, high, holder)

	got, err = f.svc.TopRolePosition(f.ctx, f.guildID, holder)
	if err != nil {
		t.Fatalf("TopRolePosition(holder): %v", err)
	}
	if got != 5 {
		t.Fatalf("role holder position %d, want 5", got)
	}
}

// TestTopRolePositionUnknownGuild checks that a missing guild is NotFound rather
// than a silent 0, which a hierarchy comparison would read as "outranked by
// everyone".
func TestTopRolePositionUnknownGuild(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.svc.TopRolePosition(f.ctx, uuid.New(), f.owner); !apperr.IsNotFound(err) {
		t.Fatalf("want NotFound, got %v", err)
	}
}

// TestChannelUnknownIsNotFound checks the channel path reports a missing channel
// instead of resolving it to zero bits.
func TestChannelUnknownIsNotFound(t *testing.T) {
	f := newFixture(t, nil)
	if _, err := f.svc.Channel(f.ctx, uuid.New(), f.owner); !apperr.IsNotFound(err) {
		t.Fatalf("want NotFound, got %v", err)
	}
}

// TestBumpEpochInvalidatesCachedDecision is the load-bearing cache test. It
// proves both halves of the contract: that a decision really is cached (a role
// edit made behind the Service's back is NOT observed), and that BumpEpoch makes
// the next read observe it.
func TestBumpEpochInvalidatesCachedDecision(t *testing.T) {
	c := newTestCache(t)
	f := newFixture(t, c)

	user := f.mustJoin(t, "promoted")
	roleID := f.mustRole(t, "Staff", 1, 0, false)
	f.mustGrant(t, roleID, user)

	before, err := f.svc.Guild(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("Guild (warm): %v", err)
	}
	if before != permissions.DefaultEveryone {
		t.Fatalf("initial permissions %d, want DefaultEveryone (%d)", before, permissions.DefaultEveryone)
	}

	// Change the role out from under the Service, deliberately bypassing
	// UpdateRole so nothing invalidates the cache.
	if _, err := f.pool.Exec(f.ctx,
		`UPDATE guild_roles SET permissions = $2 WHERE id = $1`,
		roleID, int64(permissions.BanMembers)); err != nil {
		t.Fatalf("update role permissions: %v", err)
	}

	stale, err := f.svc.Guild(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("Guild (cached): %v", err)
	}
	if stale != before {
		t.Fatalf("decision was not cached: got %d, want the cached %d", stale, before)
	}

	f.svc.BumpEpoch(f.ctx, f.guildID)

	after, err := f.svc.Guild(f.ctx, f.guildID, user)
	if err != nil {
		t.Fatalf("Guild (post-bump): %v", err)
	}
	want := permissions.DefaultEveryone | permissions.BanMembers
	if after != want {
		t.Fatalf("post-bump permissions %d, want %d", after, want)
	}
}

// TestBumpEpochInvalidatesChannelDecision checks that the guild-level epoch also
// governs per-channel keys, so one bump covers every channel in the guild.
func TestBumpEpochInvalidatesChannelDecision(t *testing.T) {
	c := newTestCache(t)
	f := newFixture(t, c)

	user := f.mustJoin(t, "chanuser")

	before, err := f.svc.Channel(f.ctx, f.chanID, user)
	if err != nil {
		t.Fatalf("Channel (warm): %v", err)
	}
	if before != permissions.DefaultEveryone {
		t.Fatalf("initial channel permissions %d, want DefaultEveryone", before)
	}

	f.mustOverwrite(t, user, TargetMember, 0, permissions.SendMessages)

	stale, err := f.svc.Channel(f.ctx, f.chanID, user)
	if err != nil {
		t.Fatalf("Channel (cached): %v", err)
	}
	if stale != before {
		t.Fatalf("channel decision was not cached: got %d, want %d", stale, before)
	}

	f.svc.BumpEpoch(f.ctx, f.guildID)

	after, err := f.svc.Channel(f.ctx, f.chanID, user)
	if err != nil {
		t.Fatalf("Channel (post-bump): %v", err)
	}
	if want := permissions.DefaultEveryone &^ permissions.SendMessages; after != want {
		t.Fatalf("post-bump channel permissions %d, want %d", after, want)
	}
}

// TestCachedBitsSurviveHighBits guards the decimal-string encoding: All sets
// bits above 2^53, which a JSON-number round trip through float64 would corrupt.
func TestCachedBitsSurviveHighBits(t *testing.T) {
	c := newTestCache(t)
	f := newFixture(t, c)

	high := permissions.Bits(int64(1) << 62)
	key := guildValueKey(1, f.guildID, f.owner)
	t.Cleanup(func() { _ = c.Delete(f.ctx, key) })

	f.svc.putBits(f.ctx, key, high)
	got, ok := f.svc.getBits(f.ctx, key)
	if !ok {
		t.Fatal("cached value did not read back")
	}
	if got != high {
		t.Fatalf("round-tripped %d, want %d", got, high)
	}
}
