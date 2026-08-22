package audit

import (
	"context"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// TestLogPersistsAndList verifies that Log writes an audit row that List reads back
// scoped to a guild, newest-first, with metadata and request context preserved —
// and that events for other guilds are excluded.
func TestLogPersistsAndList(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	al := NewLogger(pool, zap.NewNop())

	guildA := uuid.NewString()
	guildB := uuid.NewString()
	actor := uuid.NewString()

	// Two events in guildA, one in guildB.
	if err := al.Log(ctx, Event{
		GuildID: guildA, UserID: actor, Action: "member.kick",
		ResourceID: "target-1", ResourceType: "user",
	}); err != nil {
		t.Fatalf("Log 1: %v", err)
	}
	if err := al.Log(ctx, Event{
		GuildID: guildA, UserID: actor, Action: "member.ban",
		ResourceID: "target-2", ResourceType: "user",
		IPAddress: "203.0.113.7", UserAgent: "concord-test/1.0",
		Metadata: map[string]interface{}{"duration": float64(3600)},
	}); err != nil {
		t.Fatalf("Log 2: %v", err)
	}
	if err := al.Log(ctx, Event{
		GuildID: guildB, UserID: actor, Action: "member.voice_mute", ResourceID: "target-3",
	}); err != nil {
		t.Fatalf("Log 3: %v", err)
	}

	events, err := al.List(ctx, guildA, 10, 0)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 events for guildA, got %d", len(events))
	}
	// Newest first: the ban was logged after the kick.
	if events[0].Action != "member.ban" {
		t.Errorf("expected newest event first (member.ban), got %q", events[0].Action)
	}
	if events[1].Action != "member.kick" {
		t.Errorf("expected member.kick second, got %q", events[1].Action)
	}
	// Metadata and request context round-trip; these are exactly the fields the
	// API used to drop on the floor.
	if got := events[0].Metadata["duration"]; got != float64(3600) {
		t.Errorf("expected metadata duration=3600, got %v", got)
	}
	if events[0].IPAddress != "203.0.113.7" || events[0].UserAgent != "concord-test/1.0" {
		t.Errorf("expected request context preserved, got ip=%q ua=%q", events[0].IPAddress, events[0].UserAgent)
	}
	if events[0].GuildID != guildA {
		t.Errorf("expected guild id %q read back, got %q", guildA, events[0].GuildID)
	}
	// Guild scoping: guildB's event must not appear.
	for _, e := range events {
		if e.Action == "member.voice_mute" {
			t.Errorf("guildB event leaked into guildA listing")
		}
	}

	// Assigned fields are populated.
	if events[0].ID == uuid.Nil {
		t.Error("expected event ID to be assigned")
	}
	if events[0].Timestamp.IsZero() {
		t.Error("expected event Timestamp to be assigned")
	}
}

// TestListFiltered checks each filter dimension independently and in combination,
// since they are composed into one WHERE clause by hand.
func TestListFiltered(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	al := NewLogger(pool, zap.NewNop())

	guild := uuid.NewString()
	alice := uuid.NewString()
	bob := uuid.NewString()

	cutoff := time.Now().Add(-time.Hour)
	if err := al.Log(ctx, Event{
		GuildID: guild, UserID: alice, Action: "member.ban", ResourceID: "t1",
		Timestamp: cutoff.Add(-time.Hour), // old
	}); err != nil {
		t.Fatalf("Log old: %v", err)
	}
	if err := al.Log(ctx, Event{
		GuildID: guild, UserID: alice, Action: "member.kick", ResourceID: "t2",
	}); err != nil {
		t.Fatalf("Log alice kick: %v", err)
	}
	if err := al.Log(ctx, Event{
		GuildID: guild, UserID: bob, Action: "member.kick", ResourceID: "t3",
	}); err != nil {
		t.Fatalf("Log bob kick: %v", err)
	}

	byAction, err := al.ListFiltered(ctx, guild, Filter{Action: "member.kick"})
	if err != nil {
		t.Fatalf("ListFiltered by action: %v", err)
	}
	if len(byAction) != 2 {
		t.Errorf("expected 2 member.kick entries, got %d", len(byAction))
	}

	byActor, err := al.ListFiltered(ctx, guild, Filter{ActorID: bob})
	if err != nil {
		t.Fatalf("ListFiltered by actor: %v", err)
	}
	if len(byActor) != 1 || byActor[0].ResourceID != "t3" {
		t.Errorf("expected only bob's entry, got %+v", byActor)
	}

	recent, err := al.ListFiltered(ctx, guild, Filter{After: &cutoff})
	if err != nil {
		t.Fatalf("ListFiltered by after: %v", err)
	}
	if len(recent) != 2 {
		t.Errorf("expected the 2 recent entries, got %d", len(recent))
	}

	old, err := al.ListFiltered(ctx, guild, Filter{Before: &cutoff})
	if err != nil {
		t.Fatalf("ListFiltered by before: %v", err)
	}
	if len(old) != 1 || old[0].ResourceID != "t1" {
		t.Errorf("expected only the old entry, got %+v", old)
	}

	// Filters compose with AND.
	combined, err := al.ListFiltered(ctx, guild, Filter{Action: "member.kick", ActorID: alice, After: &cutoff})
	if err != nil {
		t.Fatalf("ListFiltered combined: %v", err)
	}
	if len(combined) != 1 || combined[0].ResourceID != "t2" {
		t.Errorf("expected alice's recent kick only, got %+v", combined)
	}
}
