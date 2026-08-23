package calendar

import (
	"context"
	"time"

	calendarv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/calendar/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Reminder worker timings. They are constants rather than configuration because
// they are not independent: the horizon must exceed the longest reminder lead,
// the stuck timeout must exceed the longest plausible delivery, and the purge
// cutoff must exceed the horizon. Exposing four knobs that must be tuned
// together is an invitation to set them incorrectly.
const (
	// reminderTickInterval is how often due jobs are claimed and delivered. It
	// bounds how late a reminder can be under normal operation.
	reminderTickInterval = 15 * time.Second

	// reminderMaterializeInterval is how often the lookahead window is expanded
	// into job rows. It is far slower than the tick because materialization is
	// the expensive half and its results stay valid for the whole horizon.
	reminderMaterializeInterval = time.Minute

	// reminderHorizon is how far ahead of MaxReminderMinutes jobs are
	// materialized. It has to be comfortably longer than
	// reminderMaterializeInterval, or a reminder could come due in the gap
	// between two materializations and never be written at all.
	reminderHorizon = 15 * time.Minute

	// reminderStuckTimeout is how long a claim may be held before the recovery
	// sweep assumes the worker holding it died and returns the job to 'pending'.
	reminderStuckTimeout = 5 * time.Minute

	// reminderMaxLateness is how stale a due job may be and still be delivered.
	// Past it the job is marked 'expired': after an outage, firing a backlog of
	// reminders for meetings that already happened is worse than firing none.
	reminderMaxLateness = time.Hour

	// reminderRetention is how long after its occurrence a completed job row is
	// kept.
	//
	// It MUST exceed reminderMaxLateness, which is how far into the PAST
	// materialization reaches. A 'sent' row deleted while its occurrence is still
	// inside that backward reach would be re-created as 'pending' by the next
	// materialization and delivered a second time — the record of what has been
	// sent is the only thing standing between a re-materialization and a
	// duplicate.
	reminderRetention = 24 * time.Hour

	// reminderPurgeInterval is how often completed jobs are swept.
	reminderPurgeInterval = time.Hour

	// reminderMaxAttempts is how many times a transient delivery failure is
	// retried before the job is given up on.
	reminderMaxAttempts = 3

	// reminderBatchSize caps how many jobs one tick delivers, so a backlog is
	// drained over several ticks instead of monopolizing the loop.
	reminderBatchSize = 25
)

// RunReminderWorker is the long-running reminder loop; it blocks until ctx is
// cancelled. Start it once per process from the composition root, in a goroutine,
// exactly as retention.Service.RunPurger and features.Service.RunScheduler are
// started.
//
// Running it on more than one replica is safe and is the expected deployment:
// materialization is idempotent under the delivery table's primary key, and
// claiming uses FOR UPDATE SKIP LOCKED, so two workers divide the work rather
// than duplicating it.
//
// The four cadences are separate because they cost different amounts.
// Materialization expands recurrence rules and runs once a minute; claiming is a
// single indexed query and runs every 15 seconds; recovery and purging are
// housekeeping and run rarely. Every branch logs and continues on error — a
// transient database problem must not kill the loop, because nothing restarts it
// short of a process restart.
func (s *Service) RunReminderWorker(ctx context.Context) {
	tick := time.NewTicker(reminderTickInterval)
	defer tick.Stop()
	materialize := time.NewTicker(reminderMaterializeInterval)
	defer materialize.Stop()
	recovery := time.NewTicker(reminderStuckTimeout)
	defer recovery.Stop()
	purge := time.NewTicker(reminderPurgeInterval)
	defer purge.Stop()

	// Materialize once up front rather than waiting a minute: a process that has
	// just started may be the only one running, and the reminders due in the next
	// minute have to exist before they can be claimed.
	s.MaterializeReminders(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-materialize.C:
			s.MaterializeReminders(ctx)
		case <-tick.C:
			s.DeliverDueReminders(ctx)
		case <-recovery.C:
			if n, err := s.repo.RecoverStuckReminders(ctx, reminderStuckTimeout); err != nil {
				s.logger.Warn("calendar: recovering stuck reminders failed", zap.Error(err))
			} else if n > 0 {
				s.logger.Info("calendar: recovered stuck reminders", zap.Int64("count", n))
			}
		case <-purge.C:
			if _, err := s.repo.PurgeReminderJobs(ctx, reminderRetention); err != nil {
				s.logger.Warn("calendar: purging reminder jobs failed", zap.Error(err))
			}
		}
	}
}

// MaterializeReminders writes delivery jobs for every reminder that comes due
// inside the lookahead horizon. It is exported so the worker's two halves can be
// driven directly by a test without waiting on tickers.
//
// Only a bounded window is materialized. An event that repeats forever has
// infinitely many reminders, and the whole point of storing a rule rather than
// rows is that nothing ever tries to enumerate them; the horizon is what keeps
// that promise on the delivery side too.
//
// Calling it repeatedly, concurrently, or after a crash is safe: the insert is
// keyed by (event, recurrence-id, minutes_before) and conflicts do nothing except
// re-schedule a job that has not yet been sent.
func (s *Service) MaterializeReminders(ctx context.Context) {
	now := time.Now().UTC()
	// Jobs slightly in the past are still materialized so that a reminder which
	// came due during a brief outage can be delivered (or explicitly expired)
	// rather than vanishing.
	from := now.Add(-reminderMaxLateness)
	to := now.Add(time.Duration(MaxReminderMinutes)*time.Minute + reminderHorizon)

	events, err := s.repo.EventsWithReminders(ctx, from, to)
	if err != nil {
		s.logger.Warn("calendar: loading events with reminders failed", zap.Error(err))
		return
	}
	if len(events) == 0 {
		return
	}

	ids := make([]uuid.UUID, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	exceptions, err := s.repo.ListExceptions(ctx, ids)
	if err != nil {
		s.logger.Warn("calendar: loading exceptions for reminders failed", zap.Error(err))
		return
	}

	var jobs []ReminderJob
	for _, e := range events {
		occurrences, _, err := ExpandOccurrences(e, exceptions[e.ID], from, to, MaxOccurrencesPerEvent)
		if err != nil {
			s.logger.Warn("calendar: skipping reminders for an event that cannot be expanded",
				zap.String("event_id", e.ID.String()), zap.Error(err))
			continue
		}
		for _, occ := range occurrences {
			for _, minutes := range e.ReminderMinutes {
				fireAt := occ.StartsAt.Add(-time.Duration(minutes) * time.Minute)
				if fireAt.Before(from) || fireAt.After(to) {
					continue
				}
				jobs = append(jobs, ReminderJob{
					EventID: e.ID,
					// Keyed by the recurrence-id, not the effective start, so a
					// job survives its occurrence being moved.
					OccurrenceStart: occ.OccurrenceStart,
					MinutesBefore:   minutes,
					FireAt:          fireAt,
				})
			}
		}
	}

	if _, err := s.repo.InsertReminderJobs(ctx, jobs); err != nil {
		s.logger.Warn("calendar: materializing reminder jobs failed", zap.Error(err))
	}
}

// DeliverDueReminders claims and delivers up to reminderBatchSize due jobs. It is
// exported for the same reason MaterializeReminders is: so a test can drive one
// pass deterministically.
//
// It stops early when nothing is due or a claim errors, so an empty calendar
// costs one query per tick.
func (s *Service) DeliverDueReminders(ctx context.Context) {
	for i := 0; i < reminderBatchSize; i++ {
		job, err := s.repo.ClaimNextReminder(ctx)
		if err != nil {
			s.logger.Warn("calendar: claiming a reminder failed", zap.Error(err))
			return
		}
		if job == nil {
			return
		}
		s.deliverReminder(ctx, job)
	}
}

// deliverReminder delivers one claimed job and records its outcome.
//
// The claim has already been taken and attempt_count incremented by the time this
// runs, so every path out of it must terminate the job — mark it sent, failed or
// expired — or the recovery sweep will eventually retry it. That is the safe
// direction to fail in: a reminder retried after a crash is better than one
// silently dropped, and the primary key is what stops the retry becoming a
// duplicate delivery.
//
// The state of the world is re-read here rather than trusted from
// materialization time, exactly as features re-authorizes a scheduled message
// before delivering it. Between the job being written and it firing, the event
// may have been deleted, the occurrence cancelled, or a recipient's permission
// revoked.
func (s *Service) deliverReminder(ctx context.Context, job *ReminderJob) {
	if time.Since(job.FireAt) > reminderMaxLateness {
		if err := s.repo.MarkReminderExpired(ctx, job); err != nil {
			s.logger.Warn("calendar: expiring a stale reminder failed", zap.Error(err))
		}
		return
	}

	event, err := s.repo.GetEventByID(ctx, job.EventID)
	if err != nil {
		// A deleted event is a permanent outcome, not a transient one: no number
		// of retries will bring it back.
		s.failReminder(ctx, job, "event unavailable: "+err.Error(), !errors.IsNotFound(err))
		return
	}

	exceptions, err := s.repo.ListExceptions(ctx, []uuid.UUID{event.ID})
	if err != nil {
		s.failReminder(ctx, job, "exceptions unavailable: "+err.Error(), true)
		return
	}

	occ, err := s.occurrenceFor(event, exceptions[event.ID], job.OccurrenceStart)
	if err != nil {
		s.failReminder(ctx, job, err.Error(), false)
		return
	}

	recipients, err := s.repo.ReminderRecipients(ctx, event.ID)
	if err != nil {
		s.failReminder(ctx, job, "recipients unavailable: "+err.Error(), true)
		return
	}
	recipients = s.filterViewers(ctx, event.GuildID, recipients)

	if len(recipients) > 0 {
		s.publishReminder(ctx, event, occ, job.MinutesBefore, recipients)
	}

	if err := s.repo.MarkReminderSent(ctx, job); err != nil {
		// The reminder is already out. Leaving the row claimed would have the
		// recovery sweep re-send it, so this is logged loudly: it is the one
		// failure mode that can produce a duplicate.
		s.logger.Error("calendar: reminder delivered but not marked sent; the recovery sweep may re-send it",
			zap.String("event_id", event.ID.String()),
			zap.Time("occurrence", job.OccurrenceStart),
			zap.Error(err))
	}
}

// occurrenceFor resolves the effective occurrence a job refers to, refusing to
// deliver when the occurrence has been cancelled since the job was written.
func (s *Service) occurrenceFor(e *Event, exceptions []Exception, ruleStart time.Time) (Occurrence, error) {
	loc, err := e.zone()
	if err != nil {
		return Occurrence{}, err
	}

	byID := make(map[int64]Exception, len(exceptions))
	for _, x := range exceptions {
		byID[occurrenceKey(x.OccurrenceStart)] = x
	}

	occ, live := e.materialize(loc, ruleStart, byID)
	if !live {
		return Occurrence{}, errors.BadRequest("occurrence cancelled")
	}
	return occ, nil
}

// filterViewers drops recipients who no longer hold VIEW_EVENTS. A member who was
// removed from the guild or had the calendar taken away between RSVPing and the
// reminder firing must not be told about the event.
func (s *Service) filterViewers(ctx context.Context, guildID uuid.UUID, candidates []uuid.UUID) []uuid.UUID {
	pc, err := s.checker()
	if err != nil {
		// Fail closed, consistently with every other authorization path here: an
		// unwired checker means nobody is notified, not everybody.
		s.logger.Error("calendar: reminder suppressed, no permission checker configured")
		return nil
	}

	out := make([]uuid.UUID, 0, len(candidates))
	for _, id := range candidates {
		bits, err := pc.Guild(ctx, guildID, id)
		if err != nil {
			continue
		}
		if bits.Has(permissions.ViewEvents) {
			out = append(out, id)
		}
	}
	return out
}

// publishReminder delivers a reminder over the stream and, if one is wired, over
// push. The two are independent: a push failure is logged, never retried here,
// and never fails the job — the stream delivery has already happened, and
// retrying the job would re-deliver it.
func (s *Service) publishReminder(ctx context.Context, e *Event, occ Occurrence, minutes int32, recipients []uuid.UUID) {
	if s.publisher != nil {
		s.publisher.PublishToUsers(ctx, recipients, &calendarv1.CalendarStreamEvent{
			Payload: &calendarv1.CalendarStreamEvent_CalendarEventReminder{
				CalendarEventReminder: &calendarv1.CalendarEventReminder{
					EventId:       e.ID.String(),
					GuildId:       e.GuildID.String(),
					Occurrence:    toProtoOccurrence(&occ),
					MinutesBefore: minutes,
					Title:         occ.Title,
				},
			},
		})
	}

	if s.notifier == nil {
		return
	}
	n := ReminderNotification{
		GuildID:       e.GuildID,
		EventID:       e.ID,
		Title:         occ.Title,
		StartsAt:      occ.StartsAt,
		LocalStartsAt: occ.LocalStartsAt,
		Timezone:      occ.Timezone,
		MinutesBefore: minutes,
	}
	for _, id := range recipients {
		if err := s.notifier.NotifyEventReminder(ctx, id, n); err != nil {
			s.logger.Debug("calendar: push reminder failed",
				zap.String("user_id", id.String()), zap.Error(err))
		}
	}
}

// failReminder records a delivery failure, retrying only when the cause could
// plausibly go away. A deleted event or a cancelled occurrence is permanent, and
// three retries of a doomed job is three log lines of noise.
func (s *Service) failReminder(ctx context.Context, job *ReminderJob, reason string, retry bool) {
	if err := s.repo.MarkReminderFailed(ctx, job, reason, retry, reminderMaxAttempts); err != nil {
		s.logger.Warn("calendar: recording a reminder failure failed", zap.Error(err))
	}
}
