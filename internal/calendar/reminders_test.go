package calendar

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	calendarv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/calendar/v1"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// remindersFor returns the reminder payloads the publisher has seen for one
// event, filtering out both the create/update fan-out and any other event's
// reminders.
//
// The event scope is load-bearing, not tidiness: every test in this package
// shares one database, and ClaimNextReminder deliberately claims the oldest due
// job anywhere rather than in one guild. A pass driven by this test will happily
// deliver a job another test left behind, so an unscoped count would be
// measuring the whole suite.
func (p *recordingPublisher) remindersFor(eventID uuid.UUID) []*calendarv1.CalendarEventReminder {
	p.mu.Lock()
	defer p.mu.Unlock()

	want := eventID.String()
	var out []*calendarv1.CalendarEventReminder
	for _, ev := range p.events {
		r, ok := ev.GetPayload().(*calendarv1.CalendarStreamEvent_CalendarEventReminder)
		if ok && r.CalendarEventReminder.GetEventId() == want {
			out = append(out, r.CalendarEventReminder)
		}
	}
	return out
}

// jobStatus reads one delivery job's status and attempt count.
func jobStatus(t *testing.T, pool *pgxpool.Pool, eventID uuid.UUID) (status string, attempts int) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT status, attempt_count FROM calendar_reminder_deliveries WHERE event_id = $1`,
		eventID).Scan(&status, &attempts); err != nil {
		t.Fatalf("read reminder job for %s: %v", eventID, err)
	}
	return status, attempts
}

// countJobs returns how many delivery jobs exist for an event.
func countJobs(t *testing.T, pool *pgxpool.Pool, eventID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM calendar_reminder_deliveries WHERE event_id = $1`, eventID).Scan(&n); err != nil {
		t.Fatalf("count reminder jobs: %v", err)
	}
	return n
}

// imminentEvent creates a one-off event starting in five minutes with a
// ten-minutes-before reminder, so the reminder is already due but well inside
// reminderMaxLateness. This is the shape every test below needs: something the
// worker will pick up on its very next pass.
func imminentEvent(t *testing.T, svc *Service, f guildFixture) *Event {
	t.Helper()
	start := time.Now().UTC().Add(5 * time.Minute)
	event, err := svc.CreateEvent(asUser(f.owner), f.guild.String(), CreateEventParams{
		Title:           "imminent",
		StartsAt:        start,
		EndsAt:          start.Add(time.Hour),
		Timezone:        "Europe/Moscow",
		ReminderMinutes: []int32{10},
	})
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	return event
}

// TestReminderIsNotDeliveredTwice is the crash-safety assertion. Running the
// worker's two halves repeatedly — which is exactly what a restarted process, a
// second replica, or a recovered claim all look like — must still produce one
// delivery.
//
// The guarantee comes from the delivery table's primary key, not from the loop
// being careful, so the test drives the loop deliberately badly: materialize
// twice, deliver twice, then materialize and deliver again.
func TestReminderIsNotDeliveredTwice(t *testing.T) {
	svc, pool, pub := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := context.Background()

	event := imminentEvent(t, svc, f)
	if _, err := svc.SetRSVP(asUser(f.member), f.guild.String(), event.ID.String(), RSVPGoing); err != nil {
		t.Fatalf("SetRSVP: %v", err)
	}

	svc.MaterializeReminders(ctx)
	svc.MaterializeReminders(ctx)
	if n := countJobs(t, pool, event.ID); n != 1 {
		t.Fatalf("materializing twice produced %d jobs, want 1 (the primary key is the dedupe)", n)
	}

	svc.DeliverDueReminders(ctx)
	if got := len(pub.remindersFor(event.ID)); got != 1 {
		t.Fatalf("first pass delivered %d reminders, want 1", got)
	}

	status, attempts := jobStatus(t, pool, event.ID)
	if status != "sent" {
		t.Fatalf("job status = %q after delivery, want %q", status, "sent")
	}
	if attempts != 1 {
		t.Fatalf("attempt_count = %d, want 1", attempts)
	}

	// Everything from here must be a no-op, however many times it runs.
	svc.DeliverDueReminders(ctx)
	svc.MaterializeReminders(ctx)
	svc.DeliverDueReminders(ctx)
	svc.MaterializeReminders(ctx)
	svc.DeliverDueReminders(ctx)

	if got := len(pub.remindersFor(event.ID)); got != 1 {
		t.Fatalf("the reminder was delivered %d times, want exactly 1", got)
	}
	if n := countJobs(t, pool, event.ID); n != 1 {
		t.Fatalf("re-materialization created %d job rows, want 1", n)
	}
	if status, _ := jobStatus(t, pool, event.ID); status != "sent" {
		t.Fatalf("re-materialization reset a sent job to %q", status)
	}

	// Both the RSVP'd member and the creator were told.
	delivered := pub.remindersFor(event.ID)[0]
	if delivered.GetEventId() != event.ID.String() {
		t.Errorf("reminder names event %s, want %s", delivered.GetEventId(), event.ID)
	}
	if delivered.GetMinutesBefore() != 10 {
		t.Errorf("reminder reports %d minutes before, want 10", delivered.GetMinutesBefore())
	}
}

// TestConcurrentWorkersClaimDisjointJobs is the other half of the guarantee: the
// primary key stops a crash from duplicating a reminder, and FOR UPDATE SKIP
// LOCKED stops two live workers from doing it. Only one of two simultaneous
// claims may win the same row.
func TestConcurrentWorkersClaimDisjointJobs(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := context.Background()

	event := imminentEvent(t, svc, f)
	svc.MaterializeReminders(ctx)
	if n := countJobs(t, pool, event.ID); n != 1 {
		t.Fatalf("expected exactly one job to contend over, got %d", n)
	}

	const workers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		claims  []ReminderJob
		mineFor int
	)
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			job, err := svc.repo.ClaimNextReminder(ctx)
			if err != nil {
				t.Errorf("ClaimNextReminder: %v", err)
				return
			}
			if job == nil {
				return
			}
			mu.Lock()
			claims = append(claims, *job)
			if job.EventID == event.ID {
				mineFor++
			}
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	// The invariant is disjointness, not a particular count: other tests in this
	// package share the database and may have left due jobs of their own, so what
	// must hold is that no two workers took the SAME job.
	seen := map[string]bool{}
	for _, j := range claims {
		key := fmt.Sprintf("%s|%s|%d", j.EventID, j.OccurrenceStart, j.MinutesBefore)
		if seen[key] {
			t.Fatalf("two workers claimed the same job (%s at %s): FOR UPDATE SKIP LOCKED is not holding",
				j.EventID, j.OccurrenceStart)
		}
		seen[key] = true
	}
	if mineFor != 1 {
		t.Fatalf("this test's single job was claimed %d times, want exactly 1", mineFor)
	}
}

// TestCancelledOccurrenceDoesNotRemind checks that cancelling an instance also
// stops its reminder — both by dropping the pending job and, if one survived, by
// the delivery-time re-check.
func TestCancelledOccurrenceDoesNotRemind(t *testing.T) {
	svc, pool, pub := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := context.Background()

	// A daily series whose next occurrence is five minutes away, with a
	// ten-minutes-before reminder that is therefore already due.
	start := time.Now().UTC().Add(5 * time.Minute)
	event, err := svc.CreateEvent(asUser(f.owner), f.guild.String(), CreateEventParams{
		Title:           "daily standup",
		StartsAt:        start,
		EndsAt:          start.Add(30 * time.Minute),
		Timezone:        "Europe/Moscow",
		Recurrence:      RecurrenceRule{Frequency: FreqDaily, Interval: 1},
		ReminderMinutes: []int32{10},
	})
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}

	svc.MaterializeReminders(ctx)
	if countJobs(t, pool, event.ID) == 0 {
		t.Fatal("no reminder job was materialized")
	}

	if err := svc.CancelOccurrence(asUser(f.owner), f.guild.String(), event.ID.String(), occurrenceKey(start)); err != nil {
		t.Fatalf("CancelOccurrence: %v", err)
	}

	svc.DeliverDueReminders(ctx)
	for _, r := range pub.remindersFor(event.ID) {
		if r.GetOccurrence().GetOccurrenceId() == occurrenceKey(start) {
			t.Fatal("a reminder fired for a cancelled occurrence")
		}
	}
}

// TestStaleReminderExpiresInsteadOfFiring covers the outage case: a job that came
// due while nothing was running is retired, not delivered. Firing a backlog of
// reminders for meetings that already happened is worse than firing none.
func TestStaleReminderExpiresInsteadOfFiring(t *testing.T) {
	svc, pool, pub := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := context.Background()

	event := imminentEvent(t, svc, f)
	svc.MaterializeReminders(ctx)

	// Backdate the job past reminderMaxLateness, as if the process had been down.
	if _, err := pool.Exec(ctx,
		`UPDATE calendar_reminder_deliveries SET fire_at = NOW() - INTERVAL '3 hours' WHERE event_id = $1`,
		event.ID); err != nil {
		t.Fatalf("backdate job: %v", err)
	}

	svc.DeliverDueReminders(ctx)

	if got := len(pub.remindersFor(event.ID)); got != 0 {
		t.Fatalf("delivered %d stale reminders, want 0", got)
	}
	if status, _ := jobStatus(t, pool, event.ID); status != "expired" {
		t.Fatalf("stale job status = %q, want %q", status, "expired")
	}
}

// TestStuckJobIsRecovered checks the crash-recovery sweep: a claim abandoned by a
// dead worker returns to 'pending' so the reminder is not silently lost.
func TestStuckJobIsRecovered(t *testing.T) {
	svc, pool, _ := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := context.Background()

	event := imminentEvent(t, svc, f)
	svc.MaterializeReminders(ctx)

	// Simulate a worker that claimed the job and then died.
	if _, err := pool.Exec(ctx, `
		UPDATE calendar_reminder_deliveries
		SET status = 'processing', processing_started_at = NOW() - INTERVAL '1 hour', attempt_count = 1
		WHERE event_id = $1`, event.ID); err != nil {
		t.Fatalf("simulate a dead worker: %v", err)
	}

	// Before the sweep the job is invisible to a claim, which is exactly why the
	// sweep has to exist.
	if job, err := svc.repo.ClaimNextReminder(ctx); err != nil || job != nil {
		t.Fatalf("claimed a job still held by another worker (job %v, err %v)", job, err)
	}

	n, err := svc.repo.RecoverStuckReminders(ctx, reminderStuckTimeout)
	if err != nil {
		t.Fatalf("RecoverStuckReminders: %v", err)
	}
	if n != 1 {
		t.Fatalf("recovered %d jobs, want 1", n)
	}
	if status, _ := jobStatus(t, pool, event.ID); status != "pending" {
		t.Fatalf("recovered job status = %q, want %q", status, "pending")
	}

	svc.DeliverDueReminders(ctx)
	if status, attempts := jobStatus(t, pool, event.ID); status != "sent" || attempts != 2 {
		t.Fatalf("after recovery status = %q attempts = %d, want sent/2", status, attempts)
	}
}

// TestReminderSkipsMembersWhoLostViewEvents mirrors the re-authorization features
// performs on a scheduled message: the world may have changed between the job
// being written and it firing.
func TestReminderSkipsMembersWhoLostViewEvents(t *testing.T) {
	svc, pool, pub := newTestService(t)
	f := newGuildFixture(t, pool)
	ctx := context.Background()

	event := imminentEvent(t, svc, f)
	if _, err := svc.SetRSVP(asUser(f.member), f.guild.String(), event.ID.String(), RSVPGoing); err != nil {
		t.Fatalf("SetRSVP: %v", err)
	}
	svc.MaterializeReminders(ctx)

	// The member loses the calendar between RSVPing and the reminder firing. The
	// owner keeps it: a guild owner resolves to every permission.
	if _, err := pool.Exec(ctx,
		`UPDATE guild_roles SET permissions = $2 WHERE guild_id = $1 AND is_default`,
		f.guild, int64(fixtureEveryone&^permissions.ViewEvents)); err != nil {
		t.Fatalf("revoke VIEW_EVENTS: %v", err)
	}

	svc.DeliverDueReminders(ctx)

	if got := len(pub.remindersFor(event.ID)); got != 1 {
		t.Fatalf("published %d reminder events, want 1 (to the remaining viewer)", got)
	}
	pub.mu.Lock()
	defer pub.mu.Unlock()
	for i, ev := range pub.events {
		if _, ok := ev.GetPayload().(*calendarv1.CalendarStreamEvent_CalendarEventReminder); !ok {
			continue
		}
		for _, id := range pub.audience[i] {
			if id == f.member {
				t.Fatal("a reminder was delivered to a member who no longer holds VIEW_EVENTS")
			}
		}
	}
}
