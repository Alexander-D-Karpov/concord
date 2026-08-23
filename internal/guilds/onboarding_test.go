package guilds

import (
	"context"
	stderrors "errors"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	apperrors "github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/roles"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// The composition root installs *roles.Service as the RoleAuthority with no
// adapter in between, which only works if the signatures line up. Asserting it
// here rather than in the production package keeps guilds free of an import of
// roles while still breaking this build the moment either side drifts.
var _ RoleAuthority = (*roles.Service)(nil)

// onboardFixture is a guild with a live permission checker and a real role
// authority, which is the only configuration in which onboarding does anything:
// with either one missing the service is designed to refuse rather than guess.
type onboardFixture struct {
	pool      *pgxpool.Pool
	svc       *Service
	perms     *perms.Service
	owner     uuid.UUID
	guildID   uuid.UUID
	channelID uuid.UUID
}

// newOnboardFixture seeds an owner who is also a member (so member-only reads
// work), a guild with its @everyone role, and one channel to use as the welcome
// target.
func newOnboardFixture(t *testing.T) *onboardFixture {
	t.Helper()

	pool := testutil.Pool(t)
	permsSvc := perms.NewService(pool, nil)

	f := &onboardFixture{pool: pool, perms: permsSvc}
	f.owner = testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	f.guildID = testutil.SeedGuild(t, pool, f.owner)
	f.channelID = testutil.SeedChannel(t, pool, f.guildID, f.owner, 0)
	testutil.SeedGuildMembership(t, pool, f.guildID, f.owner, "member")

	f.svc = NewService(NewRepository(pool), nil, nil)
	f.svc.SetPermissionChecker(permsSvc)
	f.svc.SetRoleAuthority(roles.NewService(pool, permsSvc, nil))
	return f
}

// as returns a context authenticated as userID, the shape every RPC expects.
func (f *onboardFixture) as(userID uuid.UUID) context.Context {
	return interceptor.ContextWithAuth(context.Background(), userID.String(), "", nil)
}

// newcomer seeds a user who is NOT yet a member, so a test can drive them
// through the real join path.
func (f *onboardFixture) newcomer(t *testing.T) uuid.UUID {
	t.Helper()
	return testutil.SeedUser(t, f.pool, "newcomer-"+uuid.NewString()[:8])
}

// holdsRole reports whether userID holds roleID in the fixture's guild.
func (f *onboardFixture) holdsRole(t *testing.T, userID, roleID uuid.UUID) bool {
	t.Helper()
	var held bool
	err := f.pool.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM role_members WHERE role_id = $1 AND user_id = $2)`,
		roleID, userID).Scan(&held)
	if err != nil {
		t.Fatalf("check role membership: %v", err)
	}
	return held
}

// requireCode asserts err carries the expected gRPC code. The code is asserted
// rather than the message so a reworded error does not break a security test,
// while a downgraded one still does.
func requireCode(t *testing.T, err error, want codes.Code, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected %s, got nil error", what, want)
	}
	var appErr *apperrors.AppError
	if !stderrors.As(err, &appErr) {
		t.Fatalf("%s: expected an *errors.AppError, got %T: %v", what, err, err)
	}
	if appErr.Code != want {
		t.Fatalf("%s: expected %s, got %s (%v)", what, want, appErr.Code, err)
	}
}

// strPtr and boolPtr build the optional fields of an OnboardingUpdate.
func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

// TestAutoRoleGrantedOnJoin is the happy path: a configured auto-role reaches a
// member through the ordinary join path, with no interactive role assignment
// anywhere in it.
func TestAutoRoleGrantedOnJoin(t *testing.T) {
	f := newOnboardFixture(t)

	roleID := testutil.SeedRole(t, f.pool, f.guildID, "Newcomer", 1, int64(permissions.SendMessages))
	if _, err := f.svc.UpdateOnboarding(f.as(f.owner), f.guildID.String(), OnboardingUpdate{
		AutoRoleIDs: &[]string{roleID.String()},
	}); err != nil {
		t.Fatalf("UpdateOnboarding: %v", err)
	}

	joiner := f.newcomer(t)
	if err := f.svc.AddMember(context.Background(), f.guildID, joiner); err != nil {
		t.Fatalf("AddMember: %v", err)
	}

	if !f.holdsRole(t, joiner, roleID) {
		t.Fatal("expected the auto-role to be granted on join")
	}
}

// TestAutoRoleAboveConfigurerRankRefused pins the configuration-time half of the
// escalation defence: an administrator may not wire up a role they could not
// assign by hand.
func TestAutoRoleAboveConfigurerRankRefused(t *testing.T) {
	f := newOnboardFixture(t)

	// A moderator who genuinely may administer the guild and its roles...
	modRole := testutil.SeedRole(t, f.pool, f.guildID, "Moderator", 1,
		int64(permissions.ManageGuild|permissions.ManageRoles))
	mod := testutil.SeedUser(t, f.pool, "mod-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, f.pool, f.guildID, mod, "member")
	testutil.SeedMemberRole(t, f.pool, modRole, f.guildID, mod)

	// ...but the role they want to hand out sits above them.
	senior := testutil.SeedRole(t, f.pool, f.guildID, "Senior", 5, int64(permissions.SendMessages))

	_, err := f.svc.UpdateOnboarding(f.as(mod), f.guildID.String(), OnboardingUpdate{
		AutoRoleIDs: &[]string{senior.String()},
	})
	requireCode(t, err, codes.PermissionDenied, "auto-role above the configurer's rank")
}

// TestAutoRoleCarryingUnheldPermissionsRefused is the case the hierarchy check
// alone does NOT catch, and the reason AuthorizeRoleGrant compares the role's
// whole permission set rather than a delta: role position and role power are
// independent, so a low-positioned role can carry ADMINISTRATOR.
func TestAutoRoleCarryingUnheldPermissionsRefused(t *testing.T) {
	f := newOnboardFixture(t)

	modRole := testutil.SeedRole(t, f.pool, f.guildID, "Moderator", 5,
		int64(permissions.ManageGuild|permissions.ManageRoles))
	mod := testutil.SeedUser(t, f.pool, "mod-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, f.pool, f.guildID, mod, "member")
	testutil.SeedMemberRole(t, f.pool, modRole, f.guildID, mod)

	// Below the moderator's rank, so the hierarchy rule passes — and carrying a
	// permission they do not hold, so the escalation rule must not.
	sneaky := testutil.SeedRole(t, f.pool, f.guildID, "Secretly Admin", 1,
		int64(permissions.Administrator))

	_, err := f.svc.UpdateOnboarding(f.as(mod), f.guildID.String(), OnboardingUpdate{
		AutoRoleIDs: &[]string{sneaky.String()},
	})
	requireCode(t, err, codes.PermissionDenied, "auto-role granting ADMINISTRATOR to a non-administrator's config")
}

// TestScreeningGatesParticipation is the load-bearing test for the screening
// design: "cannot participate" is not a flag anyone has to remember to check, it
// is the ordinary permission answer. A member who has joined but not accepted
// resolves without SEND_MESSAGES; accepting is what changes the answer.
func TestScreeningGatesParticipation(t *testing.T) {
	f := newOnboardFixture(t)
	ctx := context.Background()

	// The guild moves participation off @everyone, which is the step that makes
	// screening a gate rather than a decoration.
	gated := permissions.DefaultEveryone &^ roles.ScreeningGatedPermissions
	testutil.SeedEveryoneRole(t, f.pool, f.guildID, int64(gated))
	verified := testutil.SeedRole(t, f.pool, f.guildID, "Verified", 1, int64(permissions.DefaultEveryone))

	if _, err := f.svc.UpdateOnboarding(f.as(f.owner), f.guildID.String(), OnboardingUpdate{
		ScreeningEnabled: boolPtr(true),
		ScreeningRules:   strPtr("be excellent to each other"),
		ScreenedRoleID:   strPtr(verified.String()),
	}); err != nil {
		t.Fatalf("UpdateOnboarding: %v", err)
	}

	joiner := f.newcomer(t)
	if err := f.svc.AddMember(ctx, f.guildID, joiner); err != nil {
		t.Fatalf("AddMember: %v", err)
	}

	before, err := f.perms.Guild(ctx, f.guildID, joiner)
	if err != nil {
		t.Fatalf("resolve permissions before acceptance: %v", err)
	}
	if before.Has(permissions.SendMessages) {
		t.Fatal("an unscreened member must not resolve with SEND_MESSAGES")
	}

	// The rules must be readable by the very member the gate is holding back.
	sc, err := f.svc.GetMemberScreening(f.as(joiner), f.guildID.String())
	if err != nil {
		t.Fatalf("GetMemberScreening: %v", err)
	}
	if !sc.Required || sc.Accepted || sc.Rules == "" {
		t.Fatalf("expected required, unaccepted, non-empty rules; got %+v", sc)
	}

	if _, err := f.svc.AcceptMemberScreening(f.as(joiner), f.guildID.String()); err != nil {
		t.Fatalf("AcceptMemberScreening: %v", err)
	}

	after, err := f.perms.Guild(ctx, f.guildID, joiner)
	if err != nil {
		t.Fatalf("resolve permissions after acceptance: %v", err)
	}
	if !after.Has(permissions.SendMessages) {
		t.Fatal("a screened member must resolve with SEND_MESSAGES")
	}
	if !f.holdsRole(t, joiner, verified) {
		t.Fatal("expected the screened role to be granted on acceptance")
	}
}

// TestScreeningRefusedWhileEveryoneStillParticipates is the check that stops
// this feature from becoming the fourth inert setting: guild-wide permissions
// are a union with no deny, so screening cannot take back what @everyone already
// hands out, and enabling it in that state would be a promise the server cannot
// keep.
func TestScreeningRefusedWhileEveryoneStillParticipates(t *testing.T) {
	f := newOnboardFixture(t)

	// @everyone is left at the stock baseline, which grants SEND_MESSAGES.
	verified := testutil.SeedRole(t, f.pool, f.guildID, "Verified", 1,
		int64(permissions.DefaultEveryone|permissions.ManageMessages))

	_, err := f.svc.UpdateOnboarding(f.as(f.owner), f.guildID.String(), OnboardingUpdate{
		ScreeningEnabled: boolPtr(true),
		ScreeningRules:   strPtr("rules"),
		ScreenedRoleID:   strPtr(verified.String()),
	})
	requireCode(t, err, codes.InvalidArgument, "screening enabled while @everyone still grants participation")
}

// TestScreenedRoleCannotAlsoBeAutoRole: granting the screened role on arrival
// would walk every joiner straight past the gate without showing them the rules.
func TestScreenedRoleCannotAlsoBeAutoRole(t *testing.T) {
	f := newOnboardFixture(t)

	gated := permissions.DefaultEveryone &^ roles.ScreeningGatedPermissions
	testutil.SeedEveryoneRole(t, f.pool, f.guildID, int64(gated))
	verified := testutil.SeedRole(t, f.pool, f.guildID, "Verified", 1, int64(permissions.DefaultEveryone))

	_, err := f.svc.UpdateOnboarding(f.as(f.owner), f.guildID.String(), OnboardingUpdate{
		ScreeningEnabled: boolPtr(true),
		ScreeningRules:   strPtr("rules"),
		ScreenedRoleID:   strPtr(verified.String()),
		AutoRoleIDs:      &[]string{verified.String()},
	})
	requireCode(t, err, codes.InvalidArgument, "screened role configured as an auto-role")
}

// TestWelcomeChannelMustBelongToGuild: the channel id arrives from a client, so
// it is a claim rather than a fact, and a welcome posted into somebody else's
// guild would announce the joiner's arrival to strangers.
func TestWelcomeChannelMustBelongToGuild(t *testing.T) {
	f := newOnboardFixture(t)

	stranger := testutil.SeedUser(t, f.pool, "stranger-"+uuid.NewString()[:8])
	otherGuild := testutil.SeedGuild(t, f.pool, stranger)
	otherChannel := testutil.SeedChannel(t, f.pool, otherGuild, stranger, 0)

	_, err := f.svc.UpdateOnboarding(f.as(f.owner), f.guildID.String(), OnboardingUpdate{
		WelcomeEnabled:   boolPtr(true),
		WelcomeChannelID: strPtr(otherChannel.String()),
		WelcomeMessage:   strPtr("welcome {user}"),
	})
	requireCode(t, err, codes.InvalidArgument, "welcome channel in another guild")
}

// TestWelcomeMessageRendersPlaceholders covers the substitution in isolation, so
// a change to the placeholder set fails here rather than in whatever a guild
// happened to have configured.
func TestWelcomeMessageRendersPlaceholders(t *testing.T) {
	f := newOnboardFixture(t)

	joiner := f.newcomer(t)
	if err := f.svc.AddMember(context.Background(), f.guildID, joiner); err != nil {
		t.Fatalf("AddMember: %v", err)
	}

	got, err := f.svc.renderWelcome(context.Background(), f.guildID, joiner,
		"hi {user}, welcome to {guild} — you are member {member_count}")
	if err != nil {
		t.Fatalf("renderWelcome: %v", err)
	}

	var handle, name string
	if err := f.pool.QueryRow(context.Background(),
		`SELECT u.handle, g.name FROM users u, guilds g WHERE u.id = $1 AND g.id = $2`,
		joiner, f.guildID).Scan(&handle, &name); err != nil {
		t.Fatalf("load expected values: %v", err)
	}

	want := "hi @" + handle + ", welcome to " + name + " — you are member 2"
	if got != want {
		t.Fatalf("expected %q, got %q", want, got)
	}
}

// TestOnboardingWithoutRoleAuthorityFailsClosed is the fail-closed guarantee for
// the injected granter, matching TestNilPermissionCheckerDenies: the caller here
// is the guild OWNER, who would sail through every real check, so a pass would
// mean no check ran.
func TestOnboardingWithoutRoleAuthorityFailsClosed(t *testing.T) {
	pool := testutil.Pool(t)
	svc := NewService(NewRepository(pool), nil, nil)
	svc.SetPermissionChecker(perms.NewService(pool, nil))

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	guildID := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guildID, owner, "member")
	roleID := testutil.SeedRole(t, pool, guildID, "Newcomer", 1, int64(permissions.SendMessages))

	ctx := interceptor.ContextWithAuth(context.Background(), owner.String(), "", nil)
	_, err := svc.UpdateOnboarding(ctx, guildID.String(), OnboardingUpdate{
		AutoRoleIDs: &[]string{roleID.String()},
	})
	requireCode(t, err, codes.Internal, "auto-role configured with no role authority wired")
}
