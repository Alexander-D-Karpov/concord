package guilds

import (
	"context"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
)

// recordingAuditLogger captures the events a Service writes, so the tests can
// assert on the record without a database round-trip.
type recordingAuditLogger struct {
	events []audit.Event
}

func (r *recordingAuditLogger) Log(_ context.Context, e audit.Event) error {
	r.events = append(r.events, e)
	return nil
}

// find returns the first recorded event with the given action, or nil.
func (r *recordingAuditLogger) find(action string) *audit.Event {
	for i := range r.events {
		if r.events[i].Action == action {
			return &r.events[i]
		}
	}
	return nil
}

// newAuditTestService builds a guilds Service with a recording audit sink and a
// live permission checker, plus a guild whose owner is a member and a plain member
// to act on.
//
// The owner needs no role: the resolver grants the guild owner every permission
// and ranks them above every role position, which is exactly the authority every
// moderation call below requires.
func newAuditTestService(t *testing.T) (*Service, *recordingAuditLogger, context.Context, uuid.UUID, uuid.UUID) {
	t.Helper()
	pool := testutil.Pool(t)

	svc := NewService(NewRepository(pool), nil, nil)
	rec := &recordingAuditLogger{}
	svc.SetAuditLogger(rec)
	// A nil cache is a supported perms.Service configuration: every call resolves
	// straight from Postgres, which is what a test wants anyway.
	svc.SetPermissionChecker(perms.NewService(pool, nil))

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	target := testutil.SeedUser(t, pool, "target-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")
	testutil.SeedGuildMembership(t, pool, guild, target, "member")

	ctx := interceptor.ContextWithAuth(context.Background(), owner.String(), "owner", nil)
	return svc, rec, ctx, guild, target
}

// TestModerationWritesAuditRecords covers the regression this wiring closes: the
// guilds service used to moderate without leaving any audit trail at all.
func TestModerationWritesAuditRecords(t *testing.T) {
	svc, rec, ctx, guild, target := newAuditTestService(t)

	if _, err := svc.TimeoutMember(ctx, guild.String(), target.String(), time.Minute, "cool off"); err != nil {
		t.Fatalf("TimeoutMember: %v", err)
	}
	if err := svc.VoiceMuteMember(ctx, guild.String(), target.String(), "shouting", time.Hour); err != nil {
		t.Fatalf("VoiceMuteMember: %v", err)
	}
	if err := svc.VoiceUnmuteMember(ctx, guild.String(), target.String()); err != nil {
		t.Fatalf("VoiceUnmuteMember: %v", err)
	}
	if err := svc.BanMember(ctx, guild.String(), target.String(), "spam", time.Hour); err != nil {
		t.Fatalf("BanMember: %v", err)
	}
	if err := svc.UnbanMember(ctx, guild.String(), target.String()); err != nil {
		t.Fatalf("UnbanMember: %v", err)
	}

	for _, action := range []string{
		AuditMemberTimeout, AuditMemberVoiceMute,
		AuditMemberVoiceUnmute, AuditMemberBan, AuditMemberUnban,
	} {
		e := rec.find(action)
		if e == nil {
			t.Fatalf("expected an audit record for %q", action)
		}
		if e.GuildID != guild.String() {
			t.Errorf("%s: expected guild %s, got %s", action, guild, e.GuildID)
		}
		if e.ResourceID != target.String() {
			t.Errorf("%s: expected target %s, got %s", action, target, e.ResourceID)
		}
	}
}

// TestKickRecordsReason pins the fix for reason being accepted and then dropped:
// the audit entry is the only place a kick leaves a trace, so the justification
// has to land there.
func TestKickRecordsReason(t *testing.T) {
	svc, rec, ctx, guild, target := newAuditTestService(t)

	if err := svc.KickMember(ctx, guild.String(), target.String(), "off-topic"); err != nil {
		t.Fatalf("KickMember: %v", err)
	}

	e := rec.find(AuditMemberKick)
	if e == nil {
		t.Fatal("expected an audit record for the kick")
	}
	if got := e.Metadata["reason"]; got != "off-topic" {
		t.Errorf("expected the kick reason recorded, got %v", got)
	}
}

// TestBanRecordsReasonAndDuration checks the time-bounded metadata shape.
func TestBanRecordsReasonAndDuration(t *testing.T) {
	svc, rec, ctx, guild, target := newAuditTestService(t)

	if err := svc.BanMember(ctx, guild.String(), target.String(), "raiding", 2*time.Hour); err != nil {
		t.Fatalf("BanMember: %v", err)
	}

	e := rec.find(AuditMemberBan)
	if e == nil {
		t.Fatal("expected an audit record for the ban")
	}
	if got := e.Metadata["reason"]; got != "raiding" {
		t.Errorf("expected the ban reason recorded, got %v", got)
	}
	if got := e.Metadata["duration_seconds"]; got != int64(7200) {
		t.Errorf("expected duration_seconds=7200, got %v", got)
	}
}

// TestNilAuditLoggerIsSafe verifies the sink really is optional — a Service built
// without one must still moderate.
func TestNilAuditLoggerIsSafe(t *testing.T) {
	pool := testutil.Pool(t)
	svc := NewService(NewRepository(pool), nil, nil)
	svc.SetPermissionChecker(perms.NewService(pool, nil))

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	target := testutil.SeedUser(t, pool, "target-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")
	testutil.SeedGuildMembership(t, pool, guild, target, "member")

	ctx := interceptor.ContextWithAuth(context.Background(), owner.String(), "owner", nil)
	if err := svc.KickMember(ctx, guild.String(), target.String(), "no logger"); err != nil {
		t.Fatalf("KickMember with no audit logger: %v", err)
	}
}

// TestNilPermissionCheckerDenies is the fail-closed guarantee: a Service whose
// checker was never installed must refuse moderation rather than perform it. The
// caller here is the guild OWNER, who outranks everyone and would sail through
// every check were one actually running — so a pass would mean no check ran at
// all.
func TestNilPermissionCheckerDenies(t *testing.T) {
	pool := testutil.Pool(t)
	svc := NewService(NewRepository(pool), nil, nil)

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	target := testutil.SeedUser(t, pool, "target-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")
	testutil.SeedGuildMembership(t, pool, guild, target, "member")

	ctx := interceptor.ContextWithAuth(context.Background(), owner.String(), "owner", nil)
	if err := svc.KickMember(ctx, guild.String(), target.String(), "unwired"); err == nil {
		t.Fatal("expected KickMember to fail closed with no permission checker installed")
	}
}
