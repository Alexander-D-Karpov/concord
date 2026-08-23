package automod

import (
	"context"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
)

// enableRaid turns anti-raid on for the fixture's guild with the given
// thresholds, through the service so the config write and its version bump are
// exercised.
func (f *fixture) enableRaid(t *testing.T, threshold, windowSecs, lockdownSecs, minAgeHours int) {
	t.Helper()
	cfg := DefaultConfig(f.guildID)
	cfg.RaidEnabled = true
	cfg.RaidJoinThreshold = threshold
	cfg.RaidJoinWindowSecs = windowSecs
	cfg.RaidLockdownSecs = lockdownSecs
	cfg.RaidMinAccountAgeHours = minAgeHours
	if _, err := f.svc.UpdateConfig(f.ownerCtx(), cfg); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
}

// joiner seeds a new user and reports them joining the fixture's guild.
func (f *fixture) joiner(t *testing.T) (uuid.UUID, JoinVerdict) {
	t.Helper()
	u := testutil.SeedUser(t, f.pool, "joiner-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, f.pool, f.guildID, u, "member")
	v, err := f.svc.ObserveJoin(context.Background(), f.guildID, u)
	if err != nil {
		t.Fatalf("ObserveJoin: %v", err)
	}
	return u, v
}

// TestJoinVelocityTriggersLockdown is the core anti-raid contract: joins under
// the threshold are ordinary, the join that crosses it engages a lockdown, and
// the lockdown then pauses invites and queues subsequent joiners.
func TestJoinVelocityTriggersLockdown(t *testing.T) {
	f := newFixture(t)
	f.enableRaid(t, 4, 60, 600, 0)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, v := f.joiner(t); v.LockdownEngaged || v.Queued {
			t.Fatalf("join %d is under the threshold and should be ordinary, got %+v", i+1, v)
		}
	}
	// Invites work right up to the moment the detector trips.
	if err := f.svc.InviteAllowed(ctx, f.guildID); err != nil {
		t.Fatalf("invites should work before a lockdown: %v", err)
	}

	_, v := f.joiner(t)
	if !v.LockdownEngaged {
		t.Fatal("the fourth join should have engaged the lockdown")
	}
	if !v.Queued {
		t.Error("the join that tripped the detector should itself be queued for review")
	}

	// LockdownEngaged is true exactly once, for the join that tripped it.
	_, next := f.joiner(t)
	if next.LockdownEngaged {
		t.Error("a later join must not re-report the lockdown as newly engaged")
	}
	if !next.Queued {
		t.Error("joins during a lockdown should be queued for review")
	}

	// Invites are paused for as long as it holds.
	if err := f.svc.InviteAllowed(ctx, f.guildID); err == nil {
		t.Error("invites must be paused during a lockdown")
	} else if !errors.IsForbidden(err) {
		t.Errorf("expected a Forbidden error, got %v", err)
	}

	l, err := f.svc.GetLockdown(f.ownerCtx(), f.guildID.String())
	if err != nil || l == nil {
		t.Fatalf("expected an engaged lockdown, got %v (%v)", l, err)
	}
	if l.ExpiresAt == nil {
		t.Error("an automatically engaged lockdown must carry a deadline so it can release itself")
	}
	if l.EngagedBy != nil {
		t.Error("a detector-engaged lockdown has no human actor")
	}

	// Every automatic action is auditable.
	actions := f.auditActions(t)
	if !contains(actions, AuditLockdownEngaged) {
		t.Errorf("the lockdown must be audited, got %v", actions)
	}
	if !contains(actions, AuditJoinQueued) {
		t.Errorf("queued joiners must be audited, got %v", actions)
	}

	// The queue holds the joiners a reviewer needs to see.
	entries, err := f.svc.ListJoinQueue(f.ownerCtx(), f.guildID.String(), true, 0, 0)
	if err != nil {
		t.Fatalf("ListJoinQueue: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected the two post-threshold joiners in the queue, got %d", len(entries))
	}
}

// TestLockdownAutoReleases checks the default policy: a lockdown with a deadline
// releases itself, and expiry is settled on read rather than by a sweeper.
func TestLockdownAutoReleases(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Engage directly with a deadline already in the past — the alternative is a
	// test that sleeps.
	past := time.Now().Add(-time.Minute)
	if _, err := f.repo.EngageLockdown(ctx, Lockdown{
		GuildID: f.guildID, ExpiresAt: &past, Reason: "expired", JoinCount: 9,
	}); err != nil {
		t.Fatalf("EngageLockdown: %v", err)
	}

	if err := f.svc.InviteAllowed(ctx, f.guildID); err != nil {
		t.Errorf("a lapsed lockdown must not keep pausing invites: %v", err)
	}
	l, err := f.repo.GetLockdown(ctx, f.guildID)
	if err != nil {
		t.Fatalf("GetLockdown: %v", err)
	}
	if l != nil {
		t.Error("reading past a lapsed lockdown should have cleared its row")
	}
	if actions := f.auditActions(t); !contains(actions, AuditLockdownReleased) {
		t.Errorf("the automatic release must be audited, got %v", actions)
	}
}

// TestManualLockdownHoldsUntilReleased checks the other policy: a lockdown
// engaged by hand with no duration holds until a moderator releases it.
func TestManualLockdownHoldsUntilReleased(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	l, err := f.svc.EngageLockdown(f.ownerCtx(), f.guildID.String(), 0, "raid in progress")
	if err != nil {
		t.Fatalf("EngageLockdown: %v", err)
	}
	if l.ExpiresAt != nil {
		t.Error("a manual lockdown with no duration must not expire on its own")
	}
	if l.EngagedBy == nil || *l.EngagedBy != f.owner {
		t.Error("a manual lockdown must record who engaged it")
	}
	if err := f.svc.InviteAllowed(ctx, f.guildID); err == nil {
		t.Error("invites should be paused")
	}

	if err := f.svc.ReleaseLockdown(f.ownerCtx(), f.guildID.String()); err != nil {
		t.Fatalf("ReleaseLockdown: %v", err)
	}
	if err := f.svc.InviteAllowed(ctx, f.guildID); err != nil {
		t.Errorf("invites should work again after release: %v", err)
	}
	if err := f.svc.ReleaseLockdown(f.ownerCtx(), f.guildID.String()); err == nil {
		t.Error("releasing when nothing is engaged should report NotFound")
	}
}

// TestRaidDetectorIgnoresEstablishedAccounts checks the account-age filter: with
// a minimum age configured, joins by older accounts are not counted, so a guild
// admitting a wave of long-standing members does not trip a detector aimed at
// throwaways.
func TestRaidDetectorIgnoresEstablishedAccounts(t *testing.T) {
	f := newFixture(t)
	f.enableRaid(t, 2, 60, 600, 24)
	ctx := context.Background()

	old := testutil.SeedUser(t, f.pool, "veteran-"+uuid.NewString()[:8])
	if _, err := f.pool.Exec(ctx,
		`UPDATE users SET created_at = NOW() - INTERVAL '30 days' WHERE id = $1`, old); err != nil {
		t.Fatalf("age the account: %v", err)
	}
	testutil.SeedGuildMembership(t, f.pool, f.guildID, old, "member")

	for i := 0; i < 5; i++ {
		v, err := f.svc.ObserveJoin(ctx, f.guildID, old)
		if err != nil {
			t.Fatalf("ObserveJoin: %v", err)
		}
		if v.LockdownEngaged {
			t.Fatalf("an established account must not count toward the raid threshold (join %d)", i+1)
		}
	}

	// A pair of brand-new accounts still trips it.
	f.joiner(t)
	if _, v := f.joiner(t); !v.LockdownEngaged {
		t.Fatal("two fresh accounts should trip a threshold of 2")
	}
}

// TestRaidDisabledDoesNothing checks that the detector is genuinely off by
// default: a guild that has not enabled it never engages a lockdown, however
// fast people join.
func TestRaidDisabledDoesNothing(t *testing.T) {
	f := newFixture(t)

	for i := 0; i < 20; i++ {
		if _, v := f.joiner(t); v.LockdownEngaged || v.Queued {
			t.Fatalf("anti-raid is off by default; got %+v on join %d", v, i+1)
		}
	}
	if err := f.svc.InviteAllowed(context.Background(), f.guildID); err != nil {
		t.Errorf("invites must not be affected: %v", err)
	}
}

// TestCounterOutageDoesNotBlockJoins checks that raid detection fails open: a
// guild nobody can join during a cache blip is a worse outcome than a raid that
// goes unnoticed for thirty seconds.
func TestCounterOutageDoesNotBlockJoins(t *testing.T) {
	f := newFixture(t)
	f.enableRaid(t, 2, 60, 600, 0)
	f.counter.failNext = true

	for i := 0; i < 5; i++ {
		if _, v := f.joiner(t); v.LockdownEngaged || v.Queued {
			t.Fatalf("a counter outage must not engage a lockdown, got %+v", v)
		}
	}
}

// TestResolveJoinRecordsTheDecision checks that reviewing a queued joiner
// records the outcome and audits it — and, by omission, that it does not itself
// remove the member.
func TestResolveJoinRecordsTheDecision(t *testing.T) {
	f := newFixture(t)
	f.enableRaid(t, 1+1, 60, 600, 0)

	f.joiner(t)
	user, v := f.joiner(t)
	if !v.Queued {
		t.Fatalf("precondition failed: the joiner should be queued, got %+v", v)
	}

	if err := f.svc.ResolveJoin(f.ownerCtx(), f.guildID.String(), user.String(), true); err != nil {
		t.Fatalf("ResolveJoin: %v", err)
	}
	if err := f.svc.ResolveJoin(f.ownerCtx(), f.guildID.String(), user.String(), true); err == nil {
		t.Error("resolving twice should report NotFound")
	}

	open, err := f.svc.ListJoinQueue(f.ownerCtx(), f.guildID.String(), true, 0, 0)
	if err != nil {
		t.Fatalf("ListJoinQueue: %v", err)
	}
	for _, e := range open {
		if e.UserID == user {
			t.Error("a resolved entry must leave the open queue")
		}
	}
	if actions := f.auditActions(t); !contains(actions, AuditJoinResolved) {
		t.Errorf("the review decision must be audited, got %v", actions)
	}
}

// TestRaidAdministrationRequiresManageGuild checks that the anti-raid surface
// fails closed like the rest of the configuration.
func TestRaidAdministrationRequiresManageGuild(t *testing.T) {
	f := newFixture(t)
	ctx := memberContext(f.member)

	if _, err := f.svc.EngageLockdown(ctx, f.guildID.String(), 0, "nope"); err == nil {
		t.Error("an ordinary member must not be able to lock a guild down")
	}
	if err := f.svc.ReleaseLockdown(ctx, f.guildID.String()); err == nil {
		t.Error("an ordinary member must not be able to release a lockdown")
	}
	if _, err := f.svc.ListJoinQueue(ctx, f.guildID.String(), true, 0, 0); err == nil {
		t.Error("an ordinary member must not be able to read the join queue")
	}
}
