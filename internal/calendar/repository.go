package calendar

import (
	stderrors "errors"
	"time"

	"context"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Event is a calendar SERIES, not a single dated meeting. For a one-off event the
// series happens to have exactly one occurrence.
//
// StartsAt/EndsAt describe the anchor (first) occurrence as absolute instants;
// Timezone is the IANA frame its Recurrence is interpreted in. Neither is
// sufficient alone — see the package doc, which is the one place the model is
// explained.
//
// Location and ChannelID are mutually exclusive (a table CHECK enforces it):
// an event happens either somewhere described in words or in a channel.
//
// RSVPCounts and MyRSVP are read-side projections joined in by the repository,
// not columns. They are zero on a freshly constructed Event.
type Event struct {
	ID          uuid.UUID
	GuildID     uuid.UUID
	CreatorID   uuid.UUID
	Title       string
	Description string
	StartsAt    time.Time
	EndsAt      time.Time
	Timezone    string
	Location    string
	ChannelID   *uuid.UUID
	Recurrence  RecurrenceRule
	// ReminderMinutes are the lead times, in minutes before an occurrence starts,
	// at which a reminder fires. Empty means the event has no reminders.
	ReminderMinutes []int32
	CreatedAt       time.Time
	UpdatedAt       time.Time
	DeletedAt       *time.Time

	RSVPCounts RSVPCounts
	MyRSVP     RSVPStatus
}

// Exception is a single occurrence of a series moved or cancelled.
//
// OccurrenceStart is the RECURRENCE-ID — where the rule put the occurrence, not
// where it ended up. Every override field is a pointer because nil means
// "inherit from the series", which is a different thing from an empty string.
type Exception struct {
	EventID         uuid.UUID
	OccurrenceStart time.Time
	Cancelled       bool
	StartsAt        *time.Time
	EndsAt          *time.Time
	Title           *string
	Description     *string
	Location        *string
	ChannelID       *uuid.UUID
}

// RSVPStatus is a member's answer to an event. The zero value means they have
// not answered, which is deliberately distinct from RSVPNotGoing.
type RSVPStatus string

// The RSVP answers. The non-empty values are the strings stored in
// calendar_event_rsvps.status and constrained by its CHECK.
const (
	RSVPNone     RSVPStatus = ""
	RSVPGoing    RSVPStatus = "going"
	RSVPMaybe    RSVPStatus = "maybe"
	RSVPNotGoing RSVPStatus = "not_going"
)

// Valid reports whether s is a storable answer. RSVPNone is not: withdrawing an
// answer deletes the row rather than storing an empty status.
func (s RSVPStatus) Valid() bool {
	switch s {
	case RSVPGoing, RSVPMaybe, RSVPNotGoing:
		return true
	}
	return false
}

// RSVP is one member's answer to one event. The answer is per SERIES; see the
// migration for why per-occurrence RSVPs are not modelled.
type RSVP struct {
	EventID   uuid.UUID
	UserID    uuid.UUID
	Status    RSVPStatus
	UpdatedAt time.Time
}

// RSVPCounts is the tally of answers for an event.
type RSVPCounts struct {
	Going    int
	Maybe    int
	NotGoing int
}

// ReminderJob is one claimed reminder delivery: a specific lead time ahead of a
// specific occurrence of a specific event.
//
// AttemptCount comes back from the claim (which increments it) so the caller can
// decide whether a failure is worth retrying without a second query.
type ReminderJob struct {
	EventID         uuid.UUID
	OccurrenceStart time.Time
	MinutesBefore   int32
	FireAt          time.Time
	AttemptCount    int
}

// Repository owns the four calendar tables. It holds no cache: calendar reads
// are infrequent, and a cached series would have to be invalidated by every
// exception and every RSVP for a saving that nobody would notice.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository builds a calendar Repository over pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// eventColumns is the shared SELECT list for a calendar_events row, kept in one
// place so every query stays in step with scanEvent.
const eventColumns = `
	e.id, e.guild_id, e.creator_id, e.title, e.description,
	e.starts_at, e.ends_at, e.timezone, e.location, e.channel_id,
	e.recurrence_freq, e.recurrence_interval, e.recurrence_count, e.recurrence_until,
	e.reminder_minutes_before, e.created_at, e.updated_at, e.deleted_at
`

// rowScanner is satisfied by both pgx.Row and pgx.Rows, letting scanEvent serve
// single-row and multi-row queries alike.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanEvent reads one row selected with eventColumns.
//
// recurrence_freq and recurrence_count are nullable and are scanned through
// pointers, because the domain spells their absence as a zero value (FreqNone,
// count 0) rather than as a pointer — a rule with "no count" is a fact about the
// rule, not an optional field a caller has to nil-check.
func scanEvent(row rowScanner) (*Event, error) {
	var (
		e     Event
		freq  *string
		count *int
	)
	err := row.Scan(
		&e.ID, &e.GuildID, &e.CreatorID, &e.Title, &e.Description,
		&e.StartsAt, &e.EndsAt, &e.Timezone, &e.Location, &e.ChannelID,
		&freq, &e.Recurrence.Interval, &count, &e.Recurrence.Until,
		&e.ReminderMinutes, &e.CreatedAt, &e.UpdatedAt, &e.DeletedAt,
	)
	if err != nil {
		return nil, err
	}
	if freq != nil {
		e.Recurrence.Frequency = Frequency(*freq)
	}
	if count != nil {
		e.Recurrence.Count = *count
	}
	// Instants come back in the session zone; normalizing to UTC here means no
	// downstream comparison, map key or wire conversion has to think about it.
	e.StartsAt = e.StartsAt.UTC()
	e.EndsAt = e.EndsAt.UTC()
	if e.Recurrence.Until != nil {
		u := e.Recurrence.Until.UTC()
		e.Recurrence.Until = &u
	}
	return &e, nil
}

// nullableFreq maps FreqNone onto the NULL that calendar_events.recurrence_freq
// uses for a non-recurring event.
func nullableFreq(f Frequency) *string {
	if f == FreqNone {
		return nil
	}
	s := string(f)
	return &s
}

// nullableCount maps a zero Count onto NULL, since the column's CHECK requires a
// positive value when present.
func nullableCount(c int) *int {
	if c <= 0 {
		return nil
	}
	return &c
}

// reminderArray coerces a nil slice into an empty one.
//
// pgx encodes a nil []int32 as SQL NULL, and reminder_minutes_before is NOT NULL
// with a '{}' default — so "this event has no reminders", the commonest case,
// would fail the insert. The default only applies to an omitted column, not to an
// explicit NULL, so the coercion has to happen here.
func reminderArray(v []int32) []int32 {
	if v == nil {
		return []int32{}
	}
	return v
}

// CreateEvent inserts a series and fills in the generated id and timestamps. It
// performs no validation: every rule about what a well-formed event is lives in
// the service, so there is one place to read them.
func (r *Repository) CreateEvent(ctx context.Context, e *Event) error {
	if e.ID == uuid.Nil {
		e.ID = uuid.New()
	}
	err := r.pool.QueryRow(ctx, `
		INSERT INTO calendar_events (
			id, guild_id, creator_id, title, description,
			starts_at, ends_at, timezone, location, channel_id,
			recurrence_freq, recurrence_interval, recurrence_count, recurrence_until,
			reminder_minutes_before
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
		RETURNING created_at, updated_at
	`,
		e.ID, e.GuildID, e.CreatorID, e.Title, e.Description,
		e.StartsAt, e.EndsAt, e.Timezone, e.Location, e.ChannelID,
		nullableFreq(e.Recurrence.Frequency), e.Recurrence.EffectiveInterval(),
		nullableCount(e.Recurrence.Count), e.Recurrence.Until,
		reminderArray(e.ReminderMinutes),
	).Scan(&e.CreatedAt, &e.UpdatedAt)
	if err != nil {
		return errors.Internal("failed to create calendar event", err)
	}
	return nil
}

// GetEvent loads one live event scoped to its guild. Scoping the lookup by guild
// (rather than checking the guild after loading) means an id from another guild
// is indistinguishable from an id that does not exist, so it cannot be used to
// probe.
func (r *Repository) GetEvent(ctx context.Context, guildID, eventID uuid.UUID) (*Event, error) {
	row := r.pool.QueryRow(ctx, `
		SELECT `+eventColumns+`
		FROM calendar_events e
		WHERE e.id = $1 AND e.guild_id = $2 AND e.deleted_at IS NULL
	`, eventID, guildID)

	e, err := scanEvent(row)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("event not found")
	}
	if err != nil {
		return nil, errors.Internal("failed to load calendar event", err)
	}
	return e, nil
}

// UpdateEvent writes back every mutable column of a series. It is a full
// overwrite, not a patch: the service has already merged the caller's partial
// update onto the loaded row, so there is exactly one merge implementation.
func (r *Repository) UpdateEvent(ctx context.Context, e *Event) error {
	err := r.pool.QueryRow(ctx, `
		UPDATE calendar_events SET
			title = $2, description = $3, starts_at = $4, ends_at = $5,
			timezone = $6, location = $7, channel_id = $8,
			recurrence_freq = $9, recurrence_interval = $10,
			recurrence_count = $11, recurrence_until = $12,
			reminder_minutes_before = $13, updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL
		RETURNING updated_at
	`,
		e.ID, e.Title, e.Description, e.StartsAt, e.EndsAt,
		e.Timezone, e.Location, e.ChannelID,
		nullableFreq(e.Recurrence.Frequency), e.Recurrence.EffectiveInterval(),
		nullableCount(e.Recurrence.Count), e.Recurrence.Until,
		reminderArray(e.ReminderMinutes),
	).Scan(&e.UpdatedAt)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return errors.NotFound("event not found")
	}
	if err != nil {
		return errors.Internal("failed to update calendar event", err)
	}
	return nil
}

// DeleteEvent soft-deletes a series. Soft, so that a mis-click by someone holding
// MANAGE_EVENTS is recoverable and the audit question "what was this reminder
// for" stays answerable; every read filters deleted_at IS NULL.
func (r *Repository) DeleteEvent(ctx context.Context, eventID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx,
		`UPDATE calendar_events SET deleted_at = NOW(), updated_at = NOW()
		 WHERE id = $1 AND deleted_at IS NULL`, eventID)
	if err != nil {
		return errors.Internal("failed to delete calendar event", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.NotFound("event not found")
	}
	return nil
}

// ListEventsInWindow returns every live event of a guild that could produce an
// occurrence in [from, to].
//
// The two halves of the WHERE clause are not symmetric, and cannot be. A
// non-recurring event is selected by its own interval overlapping the window. A
// recurring one cannot be: its stored starts_at is the anchor, which may be years
// before the window, so the only thing the database can rule out is a series that
// begins after the window ends or provably ended before it began. Everything else
// is handed to the expander, which decides in Go.
//
// recurrence_count is deliberately not used to bound a series here: turning a
// count into a last-occurrence instant requires the same zone-aware arithmetic
// the expander does, and duplicating it in SQL would be a second implementation
// of the model this package exists to keep in one place.
func (r *Repository) ListEventsInWindow(
	ctx context.Context,
	guildID uuid.UUID,
	from, to time.Time,
	channelID *uuid.UUID,
) ([]*Event, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+eventColumns+`
		FROM calendar_events e
		WHERE e.guild_id = $1
		  AND e.deleted_at IS NULL
		  AND ($4::uuid IS NULL OR e.channel_id = $4)
		  AND (
		        (e.recurrence_freq IS NULL AND e.ends_at >= $2 AND e.starts_at <= $3)
		     OR (e.recurrence_freq IS NOT NULL
		         AND e.starts_at <= $3
		         AND (e.recurrence_until IS NULL OR e.recurrence_until >= $2))
		  )
		ORDER BY e.starts_at
	`, guildID, from, to, channelID)
	if err != nil {
		return nil, errors.Internal("failed to list calendar events", err)
	}
	defer rows.Close()

	var out []*Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, errors.Internal("failed to scan calendar event", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to list calendar events", err)
	}
	return out, nil
}

// ListExceptions returns every exception for the given events, keyed by event id.
// It takes a slice rather than one id so ListEvents fetches the whole window's
// overrides in a single round trip instead of one per series.
func (r *Repository) ListExceptions(ctx context.Context, eventIDs []uuid.UUID) (map[uuid.UUID][]Exception, error) {
	out := make(map[uuid.UUID][]Exception, len(eventIDs))
	if len(eventIDs) == 0 {
		return out, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT event_id, occurrence_start, cancelled, starts_at, ends_at,
		       title, description, location, channel_id
		FROM calendar_event_exceptions
		WHERE event_id = ANY($1)
		ORDER BY occurrence_start
	`, eventIDs)
	if err != nil {
		return nil, errors.Internal("failed to list event exceptions", err)
	}
	defer rows.Close()

	for rows.Next() {
		var x Exception
		if err := rows.Scan(&x.EventID, &x.OccurrenceStart, &x.Cancelled, &x.StartsAt, &x.EndsAt,
			&x.Title, &x.Description, &x.Location, &x.ChannelID); err != nil {
			return nil, errors.Internal("failed to scan event exception", err)
		}
		x.OccurrenceStart = x.OccurrenceStart.UTC()
		out[x.EventID] = append(out[x.EventID], x)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to list event exceptions", err)
	}
	return out, nil
}

// UpsertException writes a single-occurrence override or cancellation.
//
// The whole row is replaced on conflict rather than merged: an exception is
// small, and a partial merge would make "clear this override" unexpressible.
func (r *Repository) UpsertException(ctx context.Context, x *Exception) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO calendar_event_exceptions (
			event_id, occurrence_start, cancelled, starts_at, ends_at,
			title, description, location, channel_id
		)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		ON CONFLICT (event_id, occurrence_start) DO UPDATE SET
			cancelled = EXCLUDED.cancelled,
			starts_at = EXCLUDED.starts_at,
			ends_at = EXCLUDED.ends_at,
			title = EXCLUDED.title,
			description = EXCLUDED.description,
			location = EXCLUDED.location,
			channel_id = EXCLUDED.channel_id,
			updated_at = NOW()
	`, x.EventID, x.OccurrenceStart, x.Cancelled, x.StartsAt, x.EndsAt,
		x.Title, x.Description, x.Location, x.ChannelID)
	if err != nil {
		return errors.Internal("failed to save event exception", err)
	}
	return nil
}

// DeleteException removes an override, returning the occurrence to whatever the
// rule says. It reports whether a row was actually removed so the service can
// answer NotFound instead of silently succeeding.
func (r *Repository) DeleteException(ctx context.Context, eventID uuid.UUID, occurrenceStart time.Time) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM calendar_event_exceptions WHERE event_id = $1 AND occurrence_start = $2`,
		eventID, occurrenceStart)
	if err != nil {
		return false, errors.Internal("failed to delete event exception", err)
	}
	return tag.RowsAffected() > 0, nil
}

// DeleteExceptionsForEvent drops every override of a series. It is called when an
// edit re-bases the series' recurrence ids (a changed anchor or timezone), which
// would otherwise leave rows naming occurrences that no longer exist.
func (r *Repository) DeleteExceptionsForEvent(ctx context.Context, eventID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM calendar_event_exceptions WHERE event_id = $1`, eventID)
	if err != nil {
		return errors.Internal("failed to clear event exceptions", err)
	}
	return nil
}

// SetRSVP records or replaces a member's answer.
func (r *Repository) SetRSVP(ctx context.Context, eventID, userID uuid.UUID, status RSVPStatus) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO calendar_event_rsvps (event_id, user_id, status)
		VALUES ($1, $2, $3)
		ON CONFLICT (event_id, user_id) DO UPDATE SET status = EXCLUDED.status, updated_at = NOW()
	`, eventID, userID, string(status))
	if err != nil {
		return errors.Internal("failed to save rsvp", err)
	}
	return nil
}

// DeleteRSVP withdraws a member's answer, returning them to "has not responded".
func (r *Repository) DeleteRSVP(ctx context.Context, eventID, userID uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM calendar_event_rsvps WHERE event_id = $1 AND user_id = $2`, eventID, userID)
	if err != nil {
		return errors.Internal("failed to withdraw rsvp", err)
	}
	return nil
}

// GetRSVP returns one member's answer, or RSVPNone when they have not answered.
// A missing row is not an error: "no answer" is a legitimate state, and making
// callers distinguish NotFound from it would put the same branch in every one.
func (r *Repository) GetRSVP(ctx context.Context, eventID, userID uuid.UUID) (RSVPStatus, error) {
	var status string
	err := r.pool.QueryRow(ctx,
		`SELECT status FROM calendar_event_rsvps WHERE event_id = $1 AND user_id = $2`,
		eventID, userID).Scan(&status)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return RSVPNone, nil
	}
	if err != nil {
		return RSVPNone, errors.Internal("failed to load rsvp", err)
	}
	return RSVPStatus(status), nil
}

// ListRSVPs returns every answer for an event, optionally filtered to one status.
func (r *Repository) ListRSVPs(ctx context.Context, eventID uuid.UUID, filter RSVPStatus) ([]RSVP, error) {
	var statusArg *string
	if filter.Valid() {
		s := string(filter)
		statusArg = &s
	}

	rows, err := r.pool.Query(ctx, `
		SELECT event_id, user_id, status, updated_at
		FROM calendar_event_rsvps
		WHERE event_id = $1 AND ($2::text IS NULL OR status = $2)
		ORDER BY updated_at
	`, eventID, statusArg)
	if err != nil {
		return nil, errors.Internal("failed to list rsvps", err)
	}
	defer rows.Close()

	var out []RSVP
	for rows.Next() {
		var v RSVP
		var status string
		if err := rows.Scan(&v.EventID, &v.UserID, &status, &v.UpdatedAt); err != nil {
			return nil, errors.Internal("failed to scan rsvp", err)
		}
		v.Status = RSVPStatus(status)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to list rsvps", err)
	}
	return out, nil
}

// CountRSVPs tallies answers for the given events in one query, keyed by event
// id. Events with no answers are absent from the map, which reads as a zero
// RSVPCounts at the call site.
func (r *Repository) CountRSVPs(ctx context.Context, eventIDs []uuid.UUID) (map[uuid.UUID]RSVPCounts, error) {
	out := make(map[uuid.UUID]RSVPCounts, len(eventIDs))
	if len(eventIDs) == 0 {
		return out, nil
	}

	rows, err := r.pool.Query(ctx, `
		SELECT event_id,
		       COUNT(*) FILTER (WHERE status = 'going'),
		       COUNT(*) FILTER (WHERE status = 'maybe'),
		       COUNT(*) FILTER (WHERE status = 'not_going')
		FROM calendar_event_rsvps
		WHERE event_id = ANY($1)
		GROUP BY event_id
	`, eventIDs)
	if err != nil {
		return nil, errors.Internal("failed to count rsvps", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id uuid.UUID
		var c RSVPCounts
		if err := rows.Scan(&id, &c.Going, &c.Maybe, &c.NotGoing); err != nil {
			return nil, errors.Internal("failed to scan rsvp counts", err)
		}
		out[id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to count rsvps", err)
	}
	return out, nil
}

// MyRSVPs returns one user's answers across the given events, so a list response
// can carry each event's own button state without N queries.
func (r *Repository) MyRSVPs(ctx context.Context, userID uuid.UUID, eventIDs []uuid.UUID) (map[uuid.UUID]RSVPStatus, error) {
	out := make(map[uuid.UUID]RSVPStatus, len(eventIDs))
	if len(eventIDs) == 0 {
		return out, nil
	}

	rows, err := r.pool.Query(ctx,
		`SELECT event_id, status FROM calendar_event_rsvps WHERE user_id = $1 AND event_id = ANY($2)`,
		userID, eventIDs)
	if err != nil {
		return nil, errors.Internal("failed to load rsvps", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id uuid.UUID
		var status string
		if err := rows.Scan(&id, &status); err != nil {
			return nil, errors.Internal("failed to scan rsvp", err)
		}
		out[id] = RSVPStatus(status)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to load rsvps", err)
	}
	return out, nil
}

// ChannelGuild returns the guild a channel belongs to. The calendar needs it for
// exactly one rule — an event may only point at a channel in its own guild — and
// asking the channels package for a full record to read one column would create
// a dependency this package does not otherwise have.
func (r *Repository) ChannelGuild(ctx context.Context, channelID uuid.UUID) (uuid.UUID, error) {
	var guildID *uuid.UUID
	err := r.pool.QueryRow(ctx,
		`SELECT guild_id FROM channels WHERE id = $1 AND deleted_at IS NULL`, channelID).Scan(&guildID)
	if stderrors.Is(err, pgx.ErrNoRows) || (err == nil && guildID == nil) {
		return uuid.Nil, errors.NotFound("channel not found")
	}
	if err != nil {
		return uuid.Nil, errors.Internal("failed to resolve channel", err)
	}
	return *guildID, nil
}

// GuildMemberIDs lists a guild's members, used for per-user event fan-out.
//
// The Hub has no guild topic — its subscriptions are keyed by channel id — so a
// guild-scoped event has no key to broadcast on and must be delivered to each
// member individually. This mirrors guilds.Service.broadcastToGuild; replace both
// when the Hub grows a guild topic.
func (r *Repository) GuildMemberIDs(ctx context.Context, guildID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT user_id FROM guild_members WHERE guild_id = $1`, guildID)
	if err != nil {
		return nil, errors.Internal("failed to list guild members", err)
	}
	defer rows.Close()

	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Internal("failed to scan guild member", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to list guild members", err)
	}
	return out, nil
}
