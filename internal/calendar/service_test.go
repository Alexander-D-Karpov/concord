package calendar

import (
	"context"
	"sync"
	"testing"
	"time"

	calendarv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/calendar/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// recordingPublisher captures fan-out instead of delivering it, so a test can
// assert what a mutation announced without a Hub or a live stream.
type recordingPublisher struct {
	mu       sync.Mutex
	events   []*calendarv1.CalendarStreamEvent
	audience [][]uuid.UUID
}

// PublishToUsers records one fan-out.
func (p *recordingPublisher) PublishToUsers(_ context.Context, userIDs []uuid.UUID, ev *calendarv1.CalendarStreamEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.events = append(p.events, ev)
	p.audience = append(p.audience, append([]uuid.UUID(nil), userIDs...))
}

// count returns how many events have been published so far.
func (p *recordingPublisher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.events)
}

// newTestService builds a calendar Service against the isolated test database
// with a real permission checker, because the permission gates are most of what
// there is to test here and a fake checker would test nothing.
func newTestService(t *testing.T) (*Service, *pgxpool.Pool, *recordingPublisher) {
	t.Helper()
	pool := testutil.Pool(t)
	pub := &recordingPublisher{}
	svc := NewService(NewRepository(pool), pub, zap.NewNop())
	svc.SetPermissionChecker(perms.NewService(pool, nil))
	return svc, pool, pub
}

// asUser returns a context carrying an authenticated identity.
func asUser(id uuid.UUID) context.Context {
	return interceptor.ContextWithAuth(context.Background(), id.String(), "u-"+id.String()[:8], nil)
}

// guildFixture is a guild with an owner and one plain member, which is the shape
// almost every test below needs.
type guildFixture struct {
	pool   *pgxpool.Pool
	guild  uuid.UUID
	owner  uuid.UUID
	member uuid.UUID
}

// fixtureEveryone is the @everyone baseline these tests run on: the shipped
// default plus CREATE_EVENTS, and deliberately without MANAGE_EVENTS.
//
// permissions.DefaultEveryone grants VIEW_EVENTS but not CREATE_EVENTS, so a
// plain member cannot schedule anything out of the box. CREATE_EVENTS is added
// here because the interesting split — may create, may edit only their own — is
// invisible otherwise, and each test that is about losing a permission takes it
// away from this baseline explicitly.
const fixtureEveryone = permissions.DefaultEveryone | permissions.CreateEvents

// newGuildFixture seeds a guild with an owner and one plain member on the
// fixtureEveryone baseline.
func newGuildFixture(t *testing.T, pool *pgxpool.Pool) guildFixture {
	t.Helper()
	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	member := testutil.SeedUser(t, pool, "member-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	testutil.SeedEveryoneRole(t, pool, guild, int64(fixtureEveryone))
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")
	testutil.SeedGuildMembership(t, pool, guild, member, "member")
	return guildFixture{pool: pool, guild: guild, owner: owner, member: member}
}

// weeklyParams is a one-hour weekly event anchored at 09:00 local in zone.
func weeklyParams(t *testing.T, zone string, year int, month time.Month, day int) CreateEventParams {
	t.Helper()
	loc := mustZone(t, zone)
	start := time.Date(year, month, day, 9, 0, 0, 0, loc)
	return CreateEventParams{
		Title:      "standup",
		StartsAt:   start.UTC(),
		EndsAt:     start.Add(time.Hour).UTC(),
		Timezone:   zone,
		Recurrence: RecurrenceRule{Frequency: FreqWeekly, Interval: 1},
	}
}

// TestCreateEventRequiresCreateEvents is the first gate: a member whose
// @everyone role has had CREATE_EVENTS taken away may still read the calendar but
// may not add to it.
func TestCreateEventRequiresCreateEvents(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)

	testutil.SeedEveryoneRole(t, pool, f.guild, int64(fixtureEveryone&^permissions.CreateEvents))

	_, err := svc.CreateEvent(asUser(f.member), f.guild.String(),
		weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err == nil {
		t.Fatal("a member without CREATE_EVENTS created an event")
	}
	if !errors.IsForbidden(err) {
		t.Fatalf("err = %v, want Forbidden", err)
	}
}

// TestReadRequiresViewEvents checks that taking VIEW_EVENTS away hides the
// calendar, rather than merely hiding the buttons in a client.
func TestReadRequiresViewEvents(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)

	event, err := svc.CreateEvent(asUser(f.owner), f.guild.String(),
		weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	testutil.SeedEveryoneRole(t, pool, f.guild, int64(fixtureEveryone&^permissions.ViewEvents))

	if _, err := svc.GetEvent(asUser(f.member), f.guild.String(), event.ID.String()); !errors.IsForbidden(err) {
		t.Fatalf("GetEvent err = %v, want Forbidden", err)
	}
	if _, err := svc.ListEvents(asUser(f.member), f.guild.String(), nil, nil, ""); !errors.IsForbidden(err) {
		t.Fatalf("ListEvents err = %v, want Forbidden", err)
	}
	if _, err := svc.SetRSVP(asUser(f.member), f.guild.String(), event.ID.String(), RSVPGoing); !errors.IsForbidden(err) {
		t.Fatalf("SetRSVP err = %v, want Forbidden", err)
	}
}

// TestNonMemberIsRefused checks the gate that has no explicit code behind it: a
// non-member resolves to zero bits, so every permission this package asks for
// fails closed without a membership lookup of its own.
func TestNonMemberIsRefused(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	stranger := testutil.SeedUser(t, pool, "stranger-"+uuid.NewString()[:8])

	if _, err := svc.ListEvents(asUser(stranger), f.guild.String(), nil, nil, ""); !errors.IsForbidden(err) {
		t.Fatalf("a non-member listing events got %v, want Forbidden", err)
	}
}

// TestCreatorMayEditOwnEventWithoutManageEvents is the own-event carve-out. The
// creator holds only the default permissions — no MANAGE_EVENTS — and must still
// be able to edit and delete what they scheduled.
func TestCreatorMayEditOwnEventWithoutManageEvents(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := asUser(f.member)

	bits, err := perms.NewService(pool, nil).Guild(context.Background(), f.guild, f.member)
	if err != nil {
		t.Fatalf("resolve permissions: %v", err)
	}
	if bits.Has(permissions.ManageEvents) {
		t.Fatal("fixture member holds MANAGE_EVENTS; the carve-out would be untested")
	}

	event, err := svc.CreateEvent(ctx, f.guild.String(), weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	title := "renamed by its creator"
	updated, err := svc.UpdateEvent(ctx, f.guild.String(), event.ID.String(), UpdateEventParams{Title: &title})
	if err != nil {
		t.Fatalf("a creator could not edit their own event: %v", err)
	}
	if updated.Title != title {
		t.Fatalf("title = %q, want %q", updated.Title, title)
	}

	if err := svc.DeleteEvent(ctx, f.guild.String(), event.ID.String()); err != nil {
		t.Fatalf("a creator could not delete their own event: %v", err)
	}
}

// TestEditingSomeoneElsesEventRequiresManageEvents is the other side of the
// carve-out: it applies to the creator only, and holding MANAGE_EVENTS is what
// extends it to everyone else's events.
func TestEditingSomeoneElsesEventRequiresManageEvents(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)

	event, err := svc.CreateEvent(asUser(f.owner), f.guild.String(),
		weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	title := "hijacked"
	_, err = svc.UpdateEvent(asUser(f.member), f.guild.String(), event.ID.String(), UpdateEventParams{Title: &title})
	if !errors.IsForbidden(err) {
		t.Fatalf("a member without MANAGE_EVENTS edited someone else's event: err = %v", err)
	}
	if err := svc.DeleteEvent(asUser(f.member), f.guild.String(), event.ID.String()); !errors.IsForbidden(err) {
		t.Fatalf("a member without MANAGE_EVENTS deleted someone else's event: err = %v", err)
	}

	// Granting MANAGE_EVENTS through a role is what makes the same call succeed.
	role := testutil.SeedRole(t, pool, f.guild, "Event Staff", 1,
		int64(fixtureEveryone|permissions.ManageEvents))
	testutil.SeedMemberRole(t, pool, role, f.guild, f.member)

	if _, err := svc.UpdateEvent(asUser(f.member), f.guild.String(), event.ID.String(),
		UpdateEventParams{Title: &title}); err != nil {
		t.Fatalf("a member holding MANAGE_EVENTS could not edit another's event: %v", err)
	}
}

// TestServiceWithoutCheckerDeniesEverything pins the fail-closed contract. A
// service wired without a permission checker must refuse, not allow — a missing
// line in the composition root has to look like an outage, not like a calendar
// anyone can rewrite.
func TestServiceWithoutCheckerDeniesEverything(t *testing.T) {
	pool := testutil.Pool(t)
	f := newGuildFixture(t, pool)
	svc := NewService(NewRepository(pool), nil, zap.NewNop()) // no SetPermissionChecker

	if _, err := svc.CreateEvent(asUser(f.owner), f.guild.String(),
		weeklyParams(t, "Europe/Moscow", 2026, time.March, 2)); err == nil {
		t.Fatal("an unwired service created an event")
	}
	if _, err := svc.ListEvents(asUser(f.owner), f.guild.String(), nil, nil, ""); err == nil {
		t.Fatal("an unwired service listed events")
	}
}

// TestCancelOccurrenceLeavesTheSeriesIntact is the exceptions contract end to
// end, through the service and the database rather than in memory: cancelling one
// instance removes exactly that instance.
func TestCancelOccurrenceLeavesTheSeriesIntact(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := asUser(f.owner)

	event, err := svc.CreateEvent(ctx, f.guild.String(), weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	from := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC)

	before, err := svc.ListEvents(ctx, f.guild.String(), &from, &to, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(before.Occurrences) != 5 {
		t.Fatalf("got %d occurrences in March, want 5", len(before.Occurrences))
	}

	victim := before.Occurrences[2]
	if err := svc.CancelOccurrence(ctx, f.guild.String(), event.ID.String(), occurrenceKey(victim.OccurrenceStart)); err != nil {
		t.Fatalf("CancelOccurrence: %v", err)
	}

	after, err := svc.ListEvents(ctx, f.guild.String(), &from, &to, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(after.Occurrences) != 4 {
		t.Fatalf("got %d occurrences after cancelling one, want 4", len(after.Occurrences))
	}
	for _, occ := range after.Occurrences {
		if occ.OccurrenceStart.Equal(victim.OccurrenceStart) {
			t.Fatal("the cancelled occurrence is still listed")
		}
	}

	// Every survivor kept its original instant: a cancellation must not shift the
	// series.
	surviving := map[int64]bool{}
	for _, occ := range after.Occurrences {
		surviving[occurrenceKey(occ.OccurrenceStart)] = true
	}
	for i, occ := range before.Occurrences {
		if i == 2 {
			continue
		}
		if !surviving[occurrenceKey(occ.OccurrenceStart)] {
			t.Errorf("occurrence %d (%s) disappeared along with the cancelled one", i, occ.StartsAt)
		}
	}

	// And restoring it brings back exactly one occurrence.
	if err := svc.RestoreOccurrence(ctx, f.guild.String(), event.ID.String(), occurrenceKey(victim.OccurrenceStart)); err != nil {
		t.Fatalf("RestoreOccurrence: %v", err)
	}
	restored, err := svc.ListEvents(ctx, f.guild.String(), &from, &to, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(restored.Occurrences) != 5 {
		t.Fatalf("got %d occurrences after restoring, want 5", len(restored.Occurrences))
	}
}

// TestMoveOccurrenceLeavesTheSeriesIntact checks the same for a move, and that
// the moved instance keeps its recurrence-id so it stays addressable.
func TestMoveOccurrenceLeavesTheSeriesIntact(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := asUser(f.owner)

	event, err := svc.CreateEvent(ctx, f.guild.String(), weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	from := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC)

	before, err := svc.ListEvents(ctx, f.guild.String(), &from, &to, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}

	target := before.Occurrences[1]
	moved := target.StartsAt.Add(26 * time.Hour)
	title := "moved and renamed"

	occ, err := svc.UpdateOccurrence(ctx, f.guild.String(), event.ID.String(),
		occurrenceKey(target.OccurrenceStart),
		UpdateOccurrenceParams{StartsAt: &moved, Title: &title})
	if err != nil {
		t.Fatalf("UpdateOccurrence: %v", err)
	}
	if !occ.StartsAt.Equal(moved) {
		t.Fatalf("moved occurrence starts at %s, want %s", occ.StartsAt, moved)
	}
	if !occ.OccurrenceStart.Equal(target.OccurrenceStart) {
		t.Fatalf("the move changed the recurrence-id (%s -> %s); the occurrence is no longer addressable",
			target.OccurrenceStart, occ.OccurrenceStart)
	}

	after, err := svc.ListEvents(ctx, f.guild.String(), &from, &to, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(after.Occurrences) != len(before.Occurrences) {
		t.Fatalf("moving one occurrence changed the count from %d to %d",
			len(before.Occurrences), len(after.Occurrences))
	}

	var found bool
	for _, o := range after.Occurrences {
		switch {
		case o.OccurrenceStart.Equal(target.OccurrenceStart):
			found = true
			if !o.StartsAt.Equal(moved) || o.Title != title {
				t.Errorf("moved occurrence reads back as %s %q, want %s %q", o.StartsAt, o.Title, moved, title)
			}
		default:
			if o.Title != "standup" {
				t.Errorf("occurrence at %s picked up the override's title %q", o.StartsAt, o.Title)
			}
		}
	}
	if !found {
		t.Fatal("the moved occurrence is missing from the window it was moved into")
	}
}

// TestOccurrenceOverrideRequiresAKnownOccurrence checks that an id which is not a
// real instance of the series is refused, so a typo cannot attach an exception to
// a date the event never falls on — an invisible row that no window would ever
// surface.
func TestOccurrenceOverrideRequiresAKnownOccurrence(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := asUser(f.owner)

	event, err := svc.CreateEvent(ctx, f.guild.String(), weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	// A Tuesday, which a Monday series never falls on.
	bogus := time.Date(2026, time.March, 10, 6, 0, 0, 0, time.UTC)
	if err := svc.CancelOccurrence(ctx, f.guild.String(), event.ID.String(), occurrenceKey(bogus)); !errors.IsNotFound(err) {
		t.Fatalf("cancelling a non-occurrence returned %v, want NotFound", err)
	}
}

// TestUpdatingTheAnchorDropsExceptions pins the re-basing rule. Changing the
// series' start changes every recurrence-id, so exceptions keyed by the old ids
// must go rather than linger as rows naming occurrences that no longer exist.
func TestUpdatingTheAnchorDropsExceptions(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := asUser(f.owner)

	event, err := svc.CreateEvent(ctx, f.guild.String(), weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	second := time.Date(2026, time.March, 9, 6, 0, 0, 0, time.UTC)
	if err := svc.CancelOccurrence(ctx, f.guild.String(), event.ID.String(), occurrenceKey(second)); err != nil {
		t.Fatalf("CancelOccurrence: %v", err)
	}

	stored, err := svc.repo.ListExceptions(context.Background(), []uuid.UUID{event.ID})
	if err != nil || len(stored[event.ID]) != 1 {
		t.Fatalf("expected one stored exception, got %d (err %v)", len(stored[event.ID]), err)
	}

	newStart := event.StartsAt.Add(24 * time.Hour)
	newEnd := event.EndsAt.Add(24 * time.Hour)
	if _, err := svc.UpdateEvent(ctx, f.guild.String(), event.ID.String(),
		UpdateEventParams{StartsAt: &newStart, EndsAt: &newEnd}); err != nil {
		t.Fatalf("UpdateEvent: %v", err)
	}

	stored, err = svc.repo.ListExceptions(context.Background(), []uuid.UUID{event.ID})
	if err != nil {
		t.Fatalf("ListExceptions: %v", err)
	}
	if len(stored[event.ID]) != 0 {
		t.Fatalf("%d exceptions survived an anchor change; they name occurrences that no longer exist",
			len(stored[event.ID]))
	}
}

// TestRSVPTallyAndWithdrawal covers the RSVP lifecycle, including that an
// UNSPECIFIED answer withdraws rather than storing an empty status.
func TestRSVPTallyAndWithdrawal(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)

	event, err := svc.CreateEvent(asUser(f.owner), f.guild.String(),
		weeklyParams(t, "Europe/Moscow", 2026, time.March, 2))
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	if _, err := svc.SetRSVP(asUser(f.owner), f.guild.String(), event.ID.String(), RSVPGoing); err != nil {
		t.Fatalf("SetRSVP: %v", err)
	}
	got, err := svc.SetRSVP(asUser(f.member), f.guild.String(), event.ID.String(), RSVPMaybe)
	if err != nil {
		t.Fatalf("SetRSVP: %v", err)
	}
	if got.RSVPCounts.Going != 1 || got.RSVPCounts.Maybe != 1 {
		t.Fatalf("counts = %+v, want 1 going and 1 maybe", got.RSVPCounts)
	}
	if got.MyRSVP != RSVPMaybe {
		t.Fatalf("my_rsvp = %q, want %q", got.MyRSVP, RSVPMaybe)
	}

	got, err = svc.SetRSVP(asUser(f.member), f.guild.String(), event.ID.String(), RSVPNone)
	if err != nil {
		t.Fatalf("withdrawing an rsvp: %v", err)
	}
	if got.RSVPCounts.Maybe != 0 || got.MyRSVP != RSVPNone {
		t.Fatalf("after withdrawal counts = %+v my_rsvp = %q, want zero maybes and no answer",
			got.RSVPCounts, got.MyRSVP)
	}
}

// TestCreateEventValidation covers the input rules that protect the model itself
// — above all the required timezone, without which a recurring event cannot be
// expanded correctly at all.
func TestCreateEventValidation(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := asUser(f.owner)

	base := func() CreateEventParams { return weeklyParams(t, "Europe/Moscow", 2026, time.March, 2) }

	cases := []struct {
		name   string
		mutate func(*CreateEventParams)
	}{
		{"no timezone", func(p *CreateEventParams) { p.Timezone = "" }},
		{"unknown timezone", func(p *CreateEventParams) { p.Timezone = "Mars/Olympus_Mons" }},
		{"empty title", func(p *CreateEventParams) { p.Title = "" }},
		{"end before start", func(p *CreateEventParams) { p.EndsAt = p.StartsAt.Add(-time.Hour) }},
		{"count and until together", func(p *CreateEventParams) {
			until := p.StartsAt.Add(30 * 24 * time.Hour)
			p.Recurrence.Count = 5
			p.Recurrence.Until = &until
		}},
		{"reminder too far ahead", func(p *CreateEventParams) {
			p.ReminderMinutes = []int32{MaxReminderMinutes + 1}
		}},
		{"too many reminders", func(p *CreateEventParams) {
			p.ReminderMinutes = []int32{1, 2, 3, 4, 5, 6}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := base()
			tc.mutate(&p)
			if _, err := svc.CreateEvent(ctx, f.guild.String(), p); !errors.IsBadRequest(err) {
				t.Fatalf("err = %v, want BadRequest", err)
			}
		})
	}
}

// TestEventChannelMustBelongToTheGuild checks the one cross-package rule this
// service enforces: an event may only point at a channel in its own guild.
func TestEventChannelMustBelongToTheGuild(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)

	mine := testutil.SeedChannel(t, pool, f.guild, f.owner, 0)
	other := newGuildFixture(t, pool)
	theirs := testutil.SeedChannel(t, pool, other.guild, other.owner, 0)

	p := weeklyParams(t, "Europe/Moscow", 2026, time.March, 2)
	p.ChannelID = &mine
	if _, err := svc.CreateEvent(asUser(f.owner), f.guild.String(), p); err != nil {
		t.Fatalf("an event in this guild's own channel was refused: %v", err)
	}

	p = weeklyParams(t, "Europe/Moscow", 2026, time.March, 2)
	p.ChannelID = &theirs
	if _, err := svc.CreateEvent(asUser(f.owner), f.guild.String(), p); !errors.IsBadRequest(err) {
		t.Fatalf("an event pointing at another guild's channel got %v, want BadRequest", err)
	}

	p = weeklyParams(t, "Europe/Moscow", 2026, time.March, 2)
	p.ChannelID = &mine
	p.Location = "the pub"
	if _, err := svc.CreateEvent(asUser(f.owner), f.guild.String(), p); !errors.IsBadRequest(err) {
		t.Fatalf("an event with both a location and a channel got %v, want BadRequest", err)
	}
}

// TestListWindowIsClamped checks that an absurd window is bounded rather than
// expanded, which is what keeps an infinite series readable.
func TestListWindowIsClamped(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := asUser(f.owner)

	p := weeklyParams(t, "Europe/Moscow", 2026, time.March, 2)
	p.Recurrence.Frequency = FreqDaily
	if _, err := svc.CreateEvent(ctx, f.guild.String(), p); err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	from := time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC)
	far := from.Add(50 * 365 * 24 * time.Hour)

	result, err := svc.ListEvents(ctx, f.guild.String(), &from, &far, "")
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	// A daily series over a clamped one-year window: bounded, and well under the
	// per-event ceiling.
	if n := len(result.Occurrences); n == 0 || n > MaxOccurrencesPerEvent {
		t.Fatalf("got %d occurrences for a 50-year request, want a clamped, non-empty window", n)
	}

	backwards := from.Add(-time.Hour)
	if _, err := svc.ListEvents(ctx, f.guild.String(), &from, &backwards, ""); !errors.IsBadRequest(err) {
		t.Fatalf("an inverted window got %v, want BadRequest", err)
	}
}

// TestBroadcastReachesOnlyMembersWithViewEvents checks the fan-out filter: a role
// that has had the calendar taken away must not receive event pushes.
func TestBroadcastReachesOnlyMembersWithViewEvents(t *testing.T) {
	svc, pool, pub := newTestService(t)
	f := newGuildFixture(t, pool)

	// The whole guild loses VIEW_EVENTS except the owner, who is exempt because a
	// guild owner resolves to every permission.
	testutil.SeedEveryoneRole(t, pool, f.guild, int64(fixtureEveryone&^permissions.ViewEvents))

	if _, err := svc.CreateEvent(asUser(f.owner), f.guild.String(),
		weeklyParams(t, "Europe/Moscow", 2026, time.March, 2)); err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	// The fan-out is detached; give it a moment to run.
	deadline := time.Now().Add(3 * time.Second)
	for pub.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if pub.count() == 0 {
		t.Fatal("no event was published")
	}

	pub.mu.Lock()
	audience := pub.audience[0]
	pub.mu.Unlock()

	for _, id := range audience {
		if id == f.member {
			t.Fatal("an event was pushed to a member who does not hold VIEW_EVENTS")
		}
	}
	if len(audience) != 1 || audience[0] != f.owner {
		t.Fatalf("audience = %v, want just the owner", audience)
	}
}
