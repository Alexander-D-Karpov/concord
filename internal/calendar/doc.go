// Package calendar owns the guild calendar: scheduled events, their recurrence
// rules, per-occurrence exceptions, RSVPs, and the reminder worker.
//
// It owns the calendar_events, calendar_event_exceptions, calendar_event_rsvps
// and calendar_reminder_deliveries tables (migration 039) and nothing else. It
// reads guild_members to fan out events and channels to validate that an event's
// channel belongs to its guild, but it never writes either.
//
// # The timezone model
//
// This is the part that is easy to get wrong and expensive to discover, so it is
// stated once, here, and implemented in exactly one file (recurrence.go).
//
// An event stores TWO things about when it happens:
//
//  1. StartsAt/EndsAt — true UTC instants (TIMESTAMPTZ), describing the FIRST
//     occurrence and nothing else.
//  2. Timezone — the organizer's IANA zone name, e.g. "Europe/Moscow".
//
// The second is not redundant with the first, and it is not a display hint. It
// is the frame the recurrence rule is interpreted in. A weekly meeting means
// "every Monday at 09:00 local", and 09:00 local is a DIFFERENT UTC instant
// before and after a DST transition. If later occurrences were derived by adding
// 7*24h to the anchor instant, a New York standup would silently move to 08:00
// or 10:00 local twice a year — and because the organizer's intent was never
// stored, there would be no way to tell afterwards which of the two the series
// was supposed to be.
//
// So occurrence N is derived like this, and only like this:
//
//	anchor instant -> local wall clock in Timezone (Y/M/D h:m:s)
//	                  advance the local CALENDAR by N rule steps, keeping h:m:s
//	                  re-resolve that local date-time to an instant in Timezone
//
// time.Date with a zoned *time.Location performs the last step, and that is
// where the DST offset change actually enters: the same 09:00 resolves to a
// different UTC instant on either side of the transition. That is the correct
// answer, not a bug.
//
// The END of an occurrence is derived the other way round: occurrence end =
// occurrence start + (EndsAt - StartsAt), an ABSOLUTE duration. An event's start
// is pinned to the wall clock; its length is not. A 60-minute meeting that
// straddles a spring-forward is still 60 minutes, and would otherwise appear to
// last two hours or none.
//
// Two edge cases in the local->instant step are inherited from time.Date and
// accepted deliberately:
//
//   - A local time that does not exist (inside a spring-forward gap, e.g. 02:30
//     on a US DST-start Sunday) is normalized forward out of the gap. This is
//     what most calendar implementations do.
//   - A local time that occurs twice (inside a fall-back overlap) resolves to
//     the first, pre-transition instant.
//
// A third case is NOT left to time.Date: month-end overflow. Go would normalize
// "31 February" to 3 March; a calendar must not. Monthly recurrence clamps the
// day to the last day of the target month, so a series anchored on the 31st
// falls on the 28th (or 29th) in February and returns to the 31st afterwards.
//
// # Recurrence: rules, not rows
//
// A recurring event is one row. Occurrences are never materialized; they are
// expanded on read over a bounded window, which is what makes an event that
// repeats forever storable at all. The ceilings are:
//
//   - MaxWindow (366 days) caps the span a caller may ask for.
//   - MaxOccurrencesPerEvent (500) caps one series' contribution to a window.
//   - MaxOccurrencesPerWindow (2000) caps the whole response.
//   - maxExpansionSteps bounds the generator loop itself, so a pathological rule
//     cannot spin.
//
// Expansion does not walk the series from its anchor. It computes the index of
// the first occurrence at or after the window with calendar arithmetic and
// starts there, so a daily event that began in 2019 costs the same to read as
// one that begins tomorrow.
//
// A single occurrence can be moved or cancelled without splitting the series,
// via calendar_event_exceptions. An exception is keyed by its RECURRENCE-ID: the
// instant the occurrence WOULD have started at under the rule alone. That id is
// stable across a move, which is what lets a moved occurrence still be
// identified, restored, and matched to its reminder job.
//
// Because the recurrence-id is derived from the anchor and the timezone,
// changing either re-bases every id in the series. Rather than leave exception
// rows naming occurrences that no longer exist, such an edit deletes the
// series' exceptions in the same transaction. This is stated in UpdateEvent's
// doc and in the migration.
//
// # Reminders
//
// Reminder delivery follows the pattern internal/features established for
// scheduled messages, because it is the same problem: a background worker, more
// than one API replica, and a hard requirement not to send twice.
//
//   - The worker materializes delivery JOBS into calendar_reminder_deliveries,
//     but only for occurrences inside a short lookahead horizon, so an infinite
//     series still produces a bounded number of rows.
//   - The job's primary key (event, recurrence-id, minutes_before) IS the
//     de-duplication guarantee. Materialization is INSERT ... ON CONFLICT DO
//     NOTHING, so it is idempotent under concurrency, retries and crashes.
//   - A job is taken with FOR UPDATE SKIP LOCKED and flipped to 'processing'
//     with processing_started_at and attempt_count, so two replicas never claim
//     the same row.
//   - A worker that dies holding a claim leaves the row in 'processing'; a
//     recovery sweep returns rows older than reminderStuckTimeout to 'pending'.
//   - Jobs that came due while the process was down and are now staler than
//     reminderMaxLateness are marked 'expired' rather than fired. Delivering a
//     day of backlogged reminders in one burst is worse than delivering none.
//
// Delivery goes to the members who said they are coming (RSVP going or maybe)
// plus the event's creator, re-checked against VIEW_EVENTS at delivery time —
// the same reasoning as features' re-authorization of a scheduled message: the
// world may have changed between scheduling and firing.
//
// # Authorization
//
// Every decision goes through a perms.Checker installed with
// SetPermissionChecker, and a Service with no checker installed denies every
// gated call. See Service.checker for why that direction is not negotiable.
//
//	VIEW_EVENTS    read the calendar, and RSVP to an event
//	CREATE_EVENTS  schedule a new event
//	MANAGE_EVENTS  edit, move or delete ANY event, including its occurrences
//
// The one exception is that an event's creator may always edit and delete their
// own event without MANAGE_EVENTS. They still need VIEW_EVENTS: a member who has
// been denied sight of the calendar should not keep mutating it.
//
// Non-membership needs no separate check — perms.Checker reports zero bits for a
// non-member, so every gate above fails closed for them.
//
// # Fan-out
//
// The events Hub has no guild topic (its subscription map is keyed by channel
// id), so guild-scoped events are fanned out per user, exactly as
// guilds.Service.broadcastToGuild does.
//
// This package does not import stream/v1's oneof wrappers. It emits a
// calendarv1.CalendarStreamEvent to a Publisher, and the composition root
// translates that into a stream.v1.ServerEvent. The wrapper types are generated
// as implementations of an unexported interface, so a package that constructs
// one has to be edited in lockstep with stream.proto; the envelope keeps that
// coupling in a single adapter.
package calendar
