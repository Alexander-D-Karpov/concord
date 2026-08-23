package calendar

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// EventsWithReminders returns the live events that could need a reminder
// materialized for the horizon [from, to]: those that ask for at least one
// reminder and whose series can still produce an occurrence in it.
//
// The filter is intentionally loose — it narrows the driving set, it does not
// decide anything. Whether a series actually has an occurrence in the horizon is
// a zone-aware question, and the expander in Go is the only place allowed to
// answer it.
func (r *Repository) EventsWithReminders(ctx context.Context, from, to time.Time) ([]*Event, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+eventColumns+`
		FROM calendar_events e
		WHERE e.deleted_at IS NULL
		  AND e.reminder_minutes_before <> '{}'
		  AND e.starts_at <= $2
		  AND (
		        (e.recurrence_freq IS NULL AND e.ends_at >= $1)
		     OR (e.recurrence_freq IS NOT NULL
		         AND (e.recurrence_until IS NULL OR e.recurrence_until >= $1))
		  )
	`, from, to)
	if err != nil {
		return nil, errors.Internal("failed to list events with reminders", err)
	}
	defer rows.Close()

	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, errors.Internal("failed to scan event with reminders", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to list events with reminders", err)
	}
	return out, nil
}

// InsertReminderJobs materializes reminder delivery jobs and returns how many
// rows it created or re-scheduled.
//
// This is the anti-double-send guarantee, and it does not depend on the caller
// being careful. The primary key (event, recurrence-id, minutes_before) already
// names the job uniquely, so re-running the materializer — on every tick, on
// every replica, after a crash, or all three at once — cannot produce a second
// row for a reminder that already exists.
//
// The DO UPDATE exists only to follow an occurrence that an exception MOVED, and
// is guarded by status = 'pending': a job that has already been sent, failed
// permanently or expired is never resurrected by a re-materialization, which is
// what stops a moved occurrence from re-notifying everyone who was already told.
func (r *Repository) InsertReminderJobs(ctx context.Context, jobs []ReminderJob) (int64, error) {
	if len(jobs) == 0 {
		return 0, nil
	}

	eventIDs := make([]uuid.UUID, len(jobs))
	starts := make([]time.Time, len(jobs))
	minutes := make([]int32, len(jobs))
	fireAts := make([]time.Time, len(jobs))
	for i, j := range jobs {
		eventIDs[i] = j.EventID
		starts[i] = j.OccurrenceStart
		minutes[i] = j.MinutesBefore
		fireAts[i] = j.FireAt
	}

	tag, err := r.pool.Exec(ctx, `
		INSERT INTO calendar_reminder_deliveries (event_id, occurrence_start, minutes_before, fire_at)
		SELECT * FROM unnest($1::uuid[], $2::timestamptz[], $3::int[], $4::timestamptz[])
		ON CONFLICT (event_id, occurrence_start, minutes_before) DO UPDATE
		SET fire_at = EXCLUDED.fire_at, updated_at = NOW()
		WHERE calendar_reminder_deliveries.status = 'pending'
		  AND calendar_reminder_deliveries.fire_at <> EXCLUDED.fire_at
	`, eventIDs, starts, minutes, fireAts)
	if err != nil {
		return 0, errors.Internal("failed to materialize reminder jobs", err)
	}
	return tag.RowsAffected(), nil
}

// ClaimNextReminder atomically claims the oldest due job: it selects with
// FOR UPDATE SKIP LOCKED so concurrent workers never take the same row, flips the
// status to 'processing', stamps processing_started_at and increments
// attempt_count. It returns (nil, nil) when nothing is due.
//
// The claim is what makes delivery safe across replicas; the primary key is what
// makes it safe across crashes. Neither alone is enough: a lock does not survive
// the process, and a unique key does not stop two live workers.
func (r *Repository) ClaimNextReminder(ctx context.Context) (*ReminderJob, error) {
	var job ReminderJob
	err := r.pool.QueryRow(ctx, `
		WITH next_job AS (
			SELECT event_id, occurrence_start, minutes_before
			FROM calendar_reminder_deliveries
			WHERE status = 'pending' AND fire_at <= NOW()
			ORDER BY fire_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE calendar_reminder_deliveries d
		SET status = 'processing', processing_started_at = NOW(),
		    attempt_count = d.attempt_count + 1, updated_at = NOW()
		FROM next_job n
		WHERE d.event_id = n.event_id
		  AND d.occurrence_start = n.occurrence_start
		  AND d.minutes_before = n.minutes_before
		RETURNING d.event_id, d.occurrence_start, d.minutes_before, d.fire_at, d.attempt_count
	`).Scan(&job.EventID, &job.OccurrenceStart, &job.MinutesBefore, &job.FireAt, &job.AttemptCount)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Internal("failed to claim reminder job", err)
	}
	job.OccurrenceStart = job.OccurrenceStart.UTC()
	job.FireAt = job.FireAt.UTC()
	return &job, nil
}

// MarkReminderSent completes a claimed job. The row is kept rather than deleted:
// it is the record that says this reminder has already gone out, and deleting it
// would let the next materialization re-create and re-send it.
func (r *Repository) MarkReminderSent(ctx context.Context, job *ReminderJob) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE calendar_reminder_deliveries
		SET status = 'sent', processing_started_at = NULL, updated_at = NOW()
		WHERE event_id = $1 AND occurrence_start = $2 AND minutes_before = $3
	`, job.EventID, job.OccurrenceStart, job.MinutesBefore)
	if err != nil {
		return errors.Internal("failed to mark reminder sent", err)
	}
	return nil
}

// MarkReminderFailed records a delivery failure. When retry is true the job goes
// back to 'pending' unless it has already used up maxAttempts; when retry is
// false it fails outright. Either way processing_started_at is cleared, so the
// recovery sweep does not also pick it up.
func (r *Repository) MarkReminderFailed(ctx context.Context, job *ReminderJob, lastErr string, retry bool, maxAttempts int) error {
	status := "failed"
	if retry && job.AttemptCount < maxAttempts {
		status = "pending"
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE calendar_reminder_deliveries
		SET status = $4, last_error = $5, processing_started_at = NULL, updated_at = NOW()
		WHERE event_id = $1 AND occurrence_start = $2 AND minutes_before = $3
	`, job.EventID, job.OccurrenceStart, job.MinutesBefore, status, lastErr)
	if err != nil {
		return errors.Internal("failed to record reminder failure", err)
	}
	return nil
}

// MarkReminderExpired retires a job that came due while nothing was running and
// is now too stale to be worth sending.
//
// This is a distinct status from 'failed' because it is not a failure: nothing
// went wrong, the moment simply passed. Keeping them apart is what lets an
// operator read last_error as "something is broken" instead of "we had an
// outage".
func (r *Repository) MarkReminderExpired(ctx context.Context, job *ReminderJob) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE calendar_reminder_deliveries
		SET status = 'expired', processing_started_at = NULL, updated_at = NOW()
		WHERE event_id = $1 AND occurrence_start = $2 AND minutes_before = $3
	`, job.EventID, job.OccurrenceStart, job.MinutesBefore)
	if err != nil {
		return errors.Internal("failed to expire reminder", err)
	}
	return nil
}

// RecoverStuckReminders returns jobs abandoned in 'processing' for longer than
// olderThan to 'pending', and reports how many. A worker that dies mid-delivery
// leaves its claim behind; without this sweep that job would never fire and
// never be visible as broken.
func (r *Repository) RecoverStuckReminders(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE calendar_reminder_deliveries
		SET status = 'pending', processing_started_at = NULL, updated_at = NOW()
		WHERE status = 'processing'
		  AND processing_started_at < NOW() - $1::interval
	`, olderThan)
	if err != nil {
		return 0, errors.Internal("failed to recover stuck reminders", err)
	}
	return tag.RowsAffected(), nil
}

// PurgeReminderJobs deletes completed jobs whose occurrence is far enough in the
// past that no materialization could re-create them.
//
// The cutoff is expressed against occurrence_start, not the row's age, and must
// stay comfortably beyond how far into the past materialization reaches
// (reminderMaxLateness). Delete a 'sent' row while its occurrence is still inside
// that reach and the next tick re-inserts it as 'pending' and sends it again —
// exactly the double-send this design exists to prevent.
func (r *Repository) PurgeReminderJobs(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM calendar_reminder_deliveries
		WHERE status IN ('sent','failed','expired')
		  AND occurrence_start < NOW() - $1::interval
	`, olderThan)
	if err != nil {
		return 0, errors.Internal("failed to purge reminder jobs", err)
	}
	return tag.RowsAffected(), nil
}

// DeletePendingReminders drops every not-yet-sent job of a series. It runs when
// the series changes in a way that invalidates its schedule — a new start, a new
// timezone, a new recurrence rule, a deletion — so that stale jobs computed from
// the old shape cannot fire.
//
// It touches only 'pending' rows, so the record of what has already been sent
// survives the edit and cannot be re-sent by the next materialization.
func (r *Repository) DeletePendingReminders(ctx context.Context, eventID uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM calendar_reminder_deliveries WHERE event_id = $1 AND status = 'pending'`,
		eventID)
	if err != nil {
		return errors.Internal("failed to clear pending reminders", err)
	}
	return nil
}

// DeletePendingReminderOccurrence drops the not-yet-sent jobs of one occurrence,
// used when that occurrence is cancelled. A cancelled meeting must not send a
// reminder for itself.
func (r *Repository) DeletePendingReminderOccurrence(ctx context.Context, eventID uuid.UUID, occurrenceStart time.Time) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM calendar_reminder_deliveries
		 WHERE event_id = $1 AND occurrence_start = $2 AND status = 'pending'`,
		eventID, occurrenceStart)
	if err != nil {
		return errors.Internal("failed to clear occurrence reminders", err)
	}
	return nil
}

// ReminderRecipients lists who should be told about an occurrence: the members
// who said they are coming or might be, plus the event's creator.
//
// Members who answered "not going" are excluded, and members who never answered
// are too — a reminder is a nudge to people who expressed interest, not a
// guild-wide announcement. The creator is always included, because an organizer
// who forgot to RSVP to their own event is the one person who most needs the
// reminder.
func (r *Repository) ReminderRecipients(ctx context.Context, eventID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT user_id FROM calendar_event_rsvps
		WHERE event_id = $1 AND status IN ('going','maybe')
		UNION
		SELECT creator_id FROM calendar_events WHERE id = $1 AND deleted_at IS NULL
	`, eventID)
	if err != nil {
		return nil, errors.Internal("failed to list reminder recipients", err)
	}
	defer rows.Close()

	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Internal("failed to scan reminder recipient", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to list reminder recipients", err)
	}
	return out, nil
}

// GetEventByID loads a live event without a guild scope. It exists for the
// reminder worker, which starts from a job row and therefore already knows the
// event id is real; every request-facing path must use GetEvent, whose guild
// scope is what stops an id from one guild being readable through another.
func (r *Repository) GetEventByID(ctx context.Context, eventID uuid.UUID) (*Event, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+eventColumns+`
		FROM calendar_events e
		WHERE e.id = $1 AND e.deleted_at IS NULL
	`, eventID)

	e, err := scanEvent(row)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("event not found")
	}
	if err != nil {
		return nil, errors.Internal("failed to load calendar event", err)
	}
	return e, nil
}
