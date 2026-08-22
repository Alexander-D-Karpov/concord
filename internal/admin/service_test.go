package admin

import (
	"context"
	"testing"
	"time"

	adminv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/admin/v1"
	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// newAuditTestService wires the real guilds service as the authorizer, so the
// test pins the actual rank check rather than a fake's idea of one. It returns
// the admin service, a moderator-authenticated context, the guild, and the actor
// whose entries were seeded.
func newAuditTestService(t *testing.T) (*Service, context.Context, uuid.UUID, uuid.UUID) {
	t.Helper()
	pool := testutil.Pool(t)

	guildsSvc := guilds.NewService(guilds.NewRepository(pool), nil, nil)
	// The checker is required, not optional: guilds fails closed without one, so
	// omitting it here would fail every call with "permission checker not
	// configured" rather than exercising the audit-log authorization.
	guildsSvc.SetPermissionChecker(perms.NewService(pool, nil))
	auditLogger := audit.NewLogger(pool, zap.NewNop())
	svc := NewService(guildsSvc, auditLogger)

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedGuildMembership(t, pool, guild, owner, "admin")

	ctx := interceptor.ContextWithAuth(context.Background(), owner.String(), "owner", nil)
	return svc, ctx, guild, owner
}

// TestListAuditLogFilters checks that each wire filter reaches the query and
// that the previously-dropped context fields come back out.
func TestListAuditLogFilters(t *testing.T) {
	svc, ctx, guild, owner := newAuditTestService(t)
	pool := testutil.Pool(t)
	al := audit.NewLogger(pool, zap.NewNop())
	other := testutil.SeedUser(t, pool, "other-"+uuid.NewString()[:8])

	if err := al.Log(ctx, audit.Event{
		GuildID: guild.String(), UserID: owner.String(), Action: guilds.AuditMemberBan,
		ResourceID: "victim", ResourceType: "user",
		IPAddress: "198.51.100.4", UserAgent: "grpc-go/test",
		Metadata: map[string]interface{}{"reason": "spam"},
	}); err != nil {
		t.Fatalf("seed ban entry: %v", err)
	}
	if err := al.Log(ctx, audit.Event{
		GuildID: guild.String(), UserID: other.String(), Action: guilds.AuditMemberKick,
		ResourceID: "victim", ResourceType: "user",
	}); err != nil {
		t.Fatalf("seed kick entry: %v", err)
	}

	all, err := svc.ListAuditLog(ctx, guild.String(), audit.Filter{})
	if err != nil {
		t.Fatalf("ListAuditLog: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(all))
	}

	byAction, err := svc.ListAuditLog(ctx, guild.String(), audit.Filter{Action: guilds.AuditMemberBan})
	if err != nil {
		t.Fatalf("ListAuditLog by action: %v", err)
	}
	if len(byAction) != 1 {
		t.Fatalf("expected 1 ban entry, got %d", len(byAction))
	}
	// The fields the old proto dropped on the floor must survive the round-trip.
	if byAction[0].IPAddress != "198.51.100.4" || byAction[0].UserAgent != "grpc-go/test" {
		t.Errorf("expected request context surfaced, got ip=%q ua=%q", byAction[0].IPAddress, byAction[0].UserAgent)
	}
	if byAction[0].Metadata["reason"] != "spam" {
		t.Errorf("expected metadata surfaced, got %v", byAction[0].Metadata)
	}

	byActor, err := svc.ListAuditLog(ctx, guild.String(), audit.Filter{ActorID: other.String()})
	if err != nil {
		t.Fatalf("ListAuditLog by actor: %v", err)
	}
	if len(byActor) != 1 || byActor[0].Action != guilds.AuditMemberKick {
		t.Errorf("expected only the other actor's kick, got %+v", byActor)
	}

	future := time.Now().Add(time.Hour)
	if entries, err := svc.ListAuditLog(ctx, guild.String(), audit.Filter{After: &future}); err != nil {
		t.Fatalf("ListAuditLog by time: %v", err)
	} else if len(entries) != 0 {
		t.Errorf("expected no entries after a future bound, got %d", len(entries))
	}
}

// TestListAuditLogRequiresModerator verifies the read is gated on guild rank, and
// that a non-member is refused rather than told whether the guild exists.
func TestListAuditLogRequiresModerator(t *testing.T) {
	svc, _, guild, _ := newAuditTestService(t)
	pool := testutil.Pool(t)

	stranger := testutil.SeedUser(t, pool, "stranger-"+uuid.NewString()[:8])
	strangerCtx := interceptor.ContextWithAuth(context.Background(), stranger.String(), "stranger", nil)
	if _, err := svc.ListAuditLog(strangerCtx, guild.String(), audit.Filter{}); err == nil {
		t.Error("expected a non-member audit read to be refused")
	}

	plain := testutil.SeedUser(t, pool, "plain-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, pool, guild, plain, "member")
	plainCtx := interceptor.ContextWithAuth(context.Background(), plain.String(), "plain", nil)
	if _, err := svc.ListAuditLog(plainCtx, guild.String(), audit.Filter{}); err == nil {
		t.Error("expected an ordinary member's audit read to be refused")
	}

	if _, err := svc.ListAuditLog(context.Background(), guild.String(), audit.Filter{}); err == nil {
		t.Error("expected an unauthenticated audit read to be refused")
	}
}

// TestListAuditLogHandlerWirePath drives the gRPC handler, covering the proto
// mapping (metadata as a Struct, the unix time bounds) that the service-level
// tests do not.
func TestListAuditLogHandlerWirePath(t *testing.T) {
	svc, ctx, guild, owner := newAuditTestService(t)
	h := NewHandler(svc)

	if err := audit.NewLogger(testutil.Pool(t), zap.NewNop()).Log(ctx, audit.Event{
		GuildID: guild.String(), UserID: owner.String(), Action: guilds.AuditMemberBan,
		ResourceID: "victim", ResourceType: "user",
		Metadata: map[string]interface{}{"duration_seconds": float64(3600)},
	}); err != nil {
		t.Fatalf("seed entry: %v", err)
	}

	resp, err := h.ListAuditLog(ctx, &adminv1.ListAuditLogRequest{GuildId: guild.String()})
	if err != nil {
		t.Fatalf("ListAuditLog handler: %v", err)
	}
	if len(resp.Entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(resp.Entries))
	}
	e := resp.Entries[0]
	if e.GuildId != guild.String() || e.ActorId != owner.String() || e.Action != guilds.AuditMemberBan {
		t.Errorf("entry did not map through: %+v", e)
	}
	if e.Metadata == nil || e.Metadata.Fields["duration_seconds"].GetNumberValue() != 3600 {
		t.Errorf("expected metadata carried as a Struct, got %v", e.Metadata)
	}
	if e.CreatedAt == 0 {
		t.Error("expected created_at to be set")
	}

	// A missing guild_id is rejected at the boundary.
	if _, err := h.ListAuditLog(ctx, &adminv1.ListAuditLogRequest{}); err == nil {
		t.Error("expected a missing guild_id to be rejected")
	}
	// An inverted time range is rejected before it reaches the database.
	if _, err := h.ListAuditLog(ctx, &adminv1.ListAuditLogRequest{
		GuildId: guild.String(), After: 2000, Before: 1000,
	}); err == nil {
		t.Error("expected an inverted after/before range to be rejected")
	}
}
