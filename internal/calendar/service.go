package calendar

import (
	"context"
	"sort"
	"time"

	calendarv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/calendar/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// Publisher hands a calendar stream event to whatever transport the composition
// root wired up — in practice the events Hub, one BroadcastToUser per recipient.
//
// The calendar service does not talk to the Hub directly because that would mean
// constructing stream/v1 ServerEvent oneof wrappers, whose types are generated as
// implementations of an unexported interface and therefore cannot be built
// outside a package that is edited in lockstep with stream.proto. Translating a
// CalendarStreamEvent into a ServerEvent is a dozen mechanical lines in one
// adapter; spreading that coupling through this package is not.
//
// Implementations must not block: callers invoke Publish from a detached
// goroutine but with a short deadline.
type Publisher interface {
	// PublishToUsers delivers ev to each of userIDs. Delivery is best-effort:
	// a recipient with no live connection simply misses it, exactly as the Hub
	// already behaves.
	PublishToUsers(ctx context.Context, userIDs []uuid.UUID, ev *calendarv1.CalendarStreamEvent)
}

// ReminderNotification is what a reminder says, in transport-neutral terms.
type ReminderNotification struct {
	GuildID       uuid.UUID
	EventID       uuid.UUID
	Title         string
	StartsAt      time.Time
	LocalStartsAt string
	Timezone      string
	MinutesBefore int32
}

// Notifier is the optional out-of-band delivery path for reminders — push
// notifications, in practice.
//
// It is deliberately one narrow method rather than a dependency on
// internal/push: a reminder is the only thing this package ever needs to send,
// and the composition root is where the decision about how to send it belongs. A
// nil Notifier means reminders are delivered through the stream only, which is
// the correct degraded behaviour rather than an error.
type Notifier interface {
	NotifyEventReminder(ctx context.Context, userID uuid.UUID, n ReminderNotification) error
}

// Service holds the calendar business logic: event CRUD, recurrence expansion,
// per-occurrence exceptions, RSVPs, and the reminder worker's decisions. It
// enforces every authorization rule in this package — handlers do input
// translation only.
//
// publisher and notifier may be nil, disabling stream fan-out and push
// respectively. perms is NOT optional: with no checker installed every gated
// method is refused. See SetPermissionChecker.
type Service struct {
	repo      *Repository
	publisher Publisher
	notifier  Notifier
	perms     perms.Checker
	logger    *zap.Logger
}

// NewService assembles the calendar Service. A nil publisher disables event
// fan-out; the logger must not be nil (use zap.NewNop in tests).
//
// The permission checker and the push notifier are installed separately, because
// they are wired at a different point in the composition root than the
// repository is. The consequence of forgetting the checker is deliberately
// harsh: see checker.
func NewService(repo *Repository, publisher Publisher, logger *zap.Logger) *Service {
	return &Service{repo: repo, publisher: publisher, logger: logger}
}

// SetPermissionChecker installs the permission checker every authorization
// decision in this package runs through. The composition root must call it.
func (s *Service) SetPermissionChecker(c perms.Checker) { s.perms = c }

// SetNotifier installs the optional push delivery path for reminders.
func (s *Service) SetNotifier(n Notifier) { s.notifier = n }

// checker returns the installed permission checker, or an error if there is none.
//
// An unwired checker denies everything. Treating "no checker" as "no
// restrictions" would turn one missing line in the composition root into a
// silent, total authorization bypass — here, a calendar any member could delete
// and an event list visible to people a guild explicitly hid it from. A calendar
// that refuses to work is a reported outage; a calendar anyone can rewrite is
// not.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// Limits on a single event, applied on every create and update.
const (
	// maxTitleLen, maxDescriptionLen and maxLocationLen mirror the CHECK
	// constraints in migration 039. They are duplicated here so a caller gets a
	// BadRequest naming the field instead of an opaque constraint violation.
	maxTitleLen       = 200
	maxDescriptionLen = 4000
	maxLocationLen    = 500

	// maxEventDuration bounds one occurrence's length. It exists because the
	// expander pads its search window by the duration in order to find
	// occurrences already in progress, so an unbounded duration would mean an
	// unbounded search.
	maxEventDuration = 366 * 24 * time.Hour

	// maxRecurrenceInterval mirrors the column CHECK.
	maxRecurrenceInterval = 1000

	// maxRemindersPerEvent caps the reminder fan-out per occurrence. Five lead
	// times is more than any calendar UI offers, and each one materializes a job
	// row for every occurrence in the worker's horizon.
	maxRemindersPerEvent = 5

	// MaxReminderMinutes is the furthest ahead a reminder may fire: 28 days,
	// mirroring the column CHECK. The materializer's lookahead is derived from
	// it, so raising it here without raising that horizon would silently stop the
	// longest reminders from ever being materialized in time.
	MaxReminderMinutes = 40320
)

// errInvalidTimezone is the single error for an unusable IANA zone. It is a
// BadRequest even when it comes from a stored row: a zone this binary cannot
// resolve means the event cannot be expanded at all, and reporting it as an
// internal error would hide which event is broken.
func errInvalidTimezone(name string) error {
	if name == "" {
		return errors.BadRequest("timezone is required (an IANA name such as Europe/Moscow)")
	}
	return errors.BadRequest("unknown timezone " + name + " (expected an IANA name such as Europe/Moscow)")
}

// callerID returns the authenticated caller's UUID, or Unauthorized when the
// request carries no identity.
func callerID(ctx context.Context) (uuid.UUID, error) {
	raw := interceptor.GetUserID(ctx)
	if raw == "" {
		return uuid.Nil, errors.Unauthorized("user not authenticated")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid user id")
	}
	return id, nil
}

// parseID parses a UUID from the wire, naming the field in the error so a client
// sending the right id in the wrong slot can tell.
func parseID(raw, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid " + field)
	}
	return id, nil
}

// actor is the resolved authorization state of one request.
type actor struct {
	guildID uuid.UUID
	userID  uuid.UUID
}

// resolve identifies the caller and the guild they are acting in. It performs no
// permission check of its own — every caller follows it with one, and a resolve
// that also authorized would make it easy to write a path that only resolves.
func (s *Service) resolve(ctx context.Context, guildID string) (actor, error) {
	gid, err := parseID(guildID, "guild_id")
	if err != nil {
		return actor{}, err
	}
	uid, err := callerID(ctx)
	if err != nil {
		return actor{}, err
	}
	return actor{guildID: gid, userID: uid}, nil
}

// require resolves the request and rejects callers who lack p guild-wide.
//
// Membership needs no separate check: perms.Checker reports zero bits for a
// non-member, so every permission this package asks for already fails closed for
// one. A missing or deleted guild surfaces as NotFound from the checker.
func (s *Service) require(ctx context.Context, guildID string, p permissions.Bits) (actor, error) {
	a, err := s.resolve(ctx, guildID)
	if err != nil {
		return actor{}, err
	}
	pc, err := s.checker()
	if err != nil {
		return actor{}, err
	}
	if err := pc.RequireGuild(ctx, a.guildID, a.userID, p); err != nil {
		return actor{}, err
	}
	return a, nil
}

// requireWritable resolves a request that mutates one event and returns both the
// actor and the event.
//
// The rule: a member holding MANAGE_EVENTS may edit anyone's event; the event's
// own creator may always edit theirs. The creator path still demands VIEW_EVENTS,
// because a member the guild has denied sight of the calendar should not keep
// rewriting it — losing the right to see an event is a strictly stronger
// statement than losing the right to manage one.
//
// The event is loaded before the MANAGE_EVENTS decision because the answer
// depends on who created it. It is loaded with a guild scope, so an event id
// from another guild reads as NotFound rather than as a permission failure.
func (s *Service) requireWritable(ctx context.Context, guildID, eventID string) (actor, *Event, error) {
	a, err := s.require(ctx, guildID, permissions.ViewEvents)
	if err != nil {
		return actor{}, nil, err
	}

	eid, err := parseID(eventID, "event_id")
	if err != nil {
		return actor{}, nil, err
	}

	event, err := s.repo.GetEvent(ctx, a.guildID, eid)
	if err != nil {
		return actor{}, nil, err
	}

	if event.CreatorID == a.userID {
		return a, event, nil
	}

	pc, err := s.checker()
	if err != nil {
		return actor{}, nil, err
	}
	if err := pc.RequireGuild(ctx, a.guildID, a.userID, permissions.ManageEvents); err != nil {
		return actor{}, nil, err
	}
	return a, event, nil
}

// CreateEventParams is the validated input to CreateEvent. It is a struct rather
// than a long parameter list because half the fields are optional and several are
// the same type, which is exactly the shape that produces silent argument-order
// bugs.
type CreateEventParams struct {
	Title           string
	Description     string
	StartsAt        time.Time
	EndsAt          time.Time
	Timezone        string
	Location        string
	ChannelID       *uuid.UUID
	Recurrence      RecurrenceRule
	ReminderMinutes []int32
}

// CreateEvent schedules a new event in a guild. Requires CREATE_EVENTS.
//
// Timezone is required and is not defaulted to UTC. Defaulting it would produce
// an event that looks right today and drifts by an hour at the next DST
// transition, with no record of what the organizer meant — the one failure this
// package is built to prevent.
func (s *Service) CreateEvent(ctx context.Context, guildID string, p CreateEventParams) (*Event, error) {
	a, err := s.require(ctx, guildID, permissions.CreateEvents)
	if err != nil {
		return nil, err
	}

	event := &Event{
		ID:              uuid.New(),
		GuildID:         a.guildID,
		CreatorID:       a.userID,
		Title:           p.Title,
		Description:     p.Description,
		StartsAt:        p.StartsAt.UTC(),
		EndsAt:          p.EndsAt.UTC(),
		Timezone:        p.Timezone,
		Location:        p.Location,
		ChannelID:       p.ChannelID,
		Recurrence:      p.Recurrence,
		ReminderMinutes: p.ReminderMinutes,
	}

	if err := s.validate(ctx, event); err != nil {
		return nil, err
	}
	if err := s.repo.CreateEvent(ctx, event); err != nil {
		return nil, err
	}

	s.broadcast(ctx, a.guildID, &calendarv1.CalendarStreamEvent{
		Payload: &calendarv1.CalendarStreamEvent_CalendarEventCreated{
			CalendarEventCreated: &calendarv1.CalendarEventCreated{Event: toProtoEvent(event)},
		},
	})

	return event, nil
}

// validate enforces every rule about a well-formed event, on the merged row
// rather than on a caller's patch, so create and update cannot disagree about
// what is legal.
//
// It normalizes as well as checks: instants become UTC and reminder lead times
// are de-duplicated and sorted, so two clients that send the same intent in a
// different order store the same row.
func (s *Service) validate(ctx context.Context, e *Event) error {
	if l := len([]rune(e.Title)); l == 0 || l > maxTitleLen {
		return errors.BadRequest("title must be between 1 and 200 characters")
	}
	if len([]rune(e.Description)) > maxDescriptionLen {
		return errors.BadRequest("description must be at most 4000 characters")
	}
	if len([]rune(e.Location)) > maxLocationLen {
		return errors.BadRequest("location must be at most 500 characters")
	}

	if _, err := LoadZone(e.Timezone); err != nil {
		return err
	}

	// Truncated to milliseconds, because the recurrence-id that addresses an
	// occurrence IS the anchor-derived instant in Unix milliseconds. An anchor
	// stored with finer precision (time.Now gives nanoseconds; Postgres keeps
	// microseconds) would produce ids that do not round-trip: the client would
	// send back a truncated value that matches no occurrence, and every
	// per-occurrence operation on the series would fail with "no occurrence at
	// that time". Truncating once, here, is what makes the id lossless.
	e.StartsAt = e.StartsAt.UTC().Truncate(time.Millisecond)
	e.EndsAt = e.EndsAt.UTC().Truncate(time.Millisecond)
	if e.StartsAt.IsZero() {
		return errors.BadRequest("starts_at is required")
	}
	if e.EndsAt.Before(e.StartsAt) {
		return errors.BadRequest("ends_at must not be before starts_at")
	}
	if e.EndsAt.Sub(e.StartsAt) > maxEventDuration {
		return errors.BadRequest("an event may not last longer than a year")
	}

	if e.ChannelID != nil && e.Location != "" {
		return errors.BadRequest("an event has either a location or a channel, not both")
	}
	if e.ChannelID != nil {
		owner, err := s.repo.ChannelGuild(ctx, *e.ChannelID)
		if err != nil {
			return err
		}
		if owner != e.GuildID {
			return errors.BadRequest("channel_id must name a channel in this guild")
		}
	}

	if err := validateRecurrence(&e.Recurrence, e.StartsAt); err != nil {
		return err
	}
	reminders, err := normalizeReminders(e.ReminderMinutes)
	if err != nil {
		return err
	}
	e.ReminderMinutes = reminders

	return nil
}

// validateRecurrence checks and normalizes a rule against the anchor it will be
// expanded from.
func validateRecurrence(r *RecurrenceRule, startsAt time.Time) error {
	if !r.Frequency.Valid() {
		return errors.BadRequest("unsupported recurrence frequency")
	}
	if !r.Recurs() {
		// A one-off event must not carry bounds; the table's CHECK says the same,
		// and clearing them here means a client that switches an event back to
		// one-off does not have to remember to clear them itself.
		*r = RecurrenceRule{}
		return nil
	}
	if r.Interval < 1 {
		r.Interval = 1
	}
	if r.Interval > maxRecurrenceInterval {
		return errors.BadRequest("recurrence interval must be at most 1000")
	}
	if r.Count > 0 && r.Until != nil {
		return errors.BadRequest("a recurrence has either a count or an until, not both")
	}
	if r.Until != nil {
		// Truncated for the same reason the anchor is: an Until that falls a few
		// microseconds before an occurrence would silently drop it.
		u := r.Until.UTC().Truncate(time.Millisecond)
		if u.Before(startsAt) {
			return errors.BadRequest("recurrence until must not be before starts_at")
		}
		r.Until = &u
	}
	return nil
}

// normalizeReminders validates lead times and returns them de-duplicated and
// sorted. A nil result (not an empty slice) is returned for "no reminders", which
// is what the INT[] column's default stores.
func normalizeReminders(mins []int32) ([]int32, error) {
	if len(mins) == 0 {
		return nil, nil
	}

	seen := make(map[int32]struct{}, len(mins))
	out := make([]int32, 0, len(mins))
	for _, m := range mins {
		if m < 0 || m > MaxReminderMinutes {
			return nil, errors.BadRequest("a reminder must be between 0 and 40320 minutes before the event")
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	if len(out) > maxRemindersPerEvent {
		return nil, errors.BadRequest("an event may have at most 5 reminders")
	}
	sort.Slice(out, func(i, j int) bool { return out[i] > out[j] })
	return out, nil
}

// GetEvent returns one event with its RSVP tally and the caller's own answer.
// Requires VIEW_EVENTS.
func (s *Service) GetEvent(ctx context.Context, guildID, eventID string) (*Event, error) {
	a, err := s.require(ctx, guildID, permissions.ViewEvents)
	if err != nil {
		return nil, err
	}
	eid, err := parseID(eventID, "event_id")
	if err != nil {
		return nil, err
	}

	event, err := s.repo.GetEvent(ctx, a.guildID, eid)
	if err != nil {
		return nil, err
	}
	if err := s.attachRSVPs(ctx, a.userID, []*Event{event}); err != nil {
		return nil, err
	}
	return event, nil
}

// attachRSVPs fills in the read-side RSVP projections for a page of events in two
// queries, rather than two per event.
func (s *Service) attachRSVPs(ctx context.Context, userID uuid.UUID, events []*Event) error {
	if len(events) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}

	counts, err := s.repo.CountRSVPs(ctx, ids)
	if err != nil {
		return err
	}
	mine, err := s.repo.MyRSVPs(ctx, userID, ids)
	if err != nil {
		return err
	}
	for _, e := range events {
		e.RSVPCounts = counts[e.ID]
		e.MyRSVP = mine[e.ID]
	}
	return nil
}

// ListEventsResult is a window of the calendar: the series that appear in it, the
// expanded occurrences, and whether an expansion ceiling cut the list short.
type ListEventsResult struct {
	Events      []*Event
	Occurrences []Occurrence
	Truncated   bool
}

// ListEvents expands every event of a guild over a bounded window. Requires
// VIEW_EVENTS.
//
// The window is mandatory in substance even though both arguments are optional:
// an omitted start means now and an omitted end means DefaultWindow later, and
// the span is clamped to MaxWindow. There is no unbounded mode, because a
// recurring event has infinitely many occurrences and "all of them" is not an
// answer that can be returned.
//
// Occurrences are sorted by effective start across all events, so a client can
// render an agenda without merging.
func (s *Service) ListEvents(
	ctx context.Context,
	guildID string,
	windowStart, windowEnd *time.Time,
	channelID string,
) (*ListEventsResult, error) {
	a, err := s.require(ctx, guildID, permissions.ViewEvents)
	if err != nil {
		return nil, err
	}

	from, to, err := clampWindow(windowStart, windowEnd)
	if err != nil {
		return nil, err
	}

	var channelFilter *uuid.UUID
	if channelID != "" {
		cid, err := parseID(channelID, "channel_id")
		if err != nil {
			return nil, err
		}
		channelFilter = &cid
	}

	events, err := s.repo.ListEventsInWindow(ctx, a.guildID, from, to, channelFilter)
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return &ListEventsResult{}, nil
	}

	ids := make([]uuid.UUID, len(events))
	for i, e := range events {
		ids[i] = e.ID
	}
	exceptions, err := s.repo.ListExceptions(ctx, ids)
	if err != nil {
		return nil, err
	}
	if err := s.attachRSVPs(ctx, a.userID, events); err != nil {
		return nil, err
	}

	result := &ListEventsResult{Events: make([]*Event, 0, len(events))}
	budget := MaxOccurrencesPerWindow

	for _, e := range events {
		limit := MaxOccurrencesPerEvent
		if budget < limit {
			limit = budget
		}
		if limit <= 0 {
			result.Truncated = true
			break
		}

		occurrences, truncated, err := ExpandOccurrences(e, exceptions[e.ID], from, to, limit)
		if err != nil {
			// One event with an unresolvable zone must not blank the whole
			// calendar: log it, skip it, and let the rest of the guild's events
			// render.
			s.logger.Warn("calendar: skipping event that cannot be expanded",
				zap.String("event_id", e.ID.String()), zap.Error(err))
			continue
		}

		result.Truncated = result.Truncated || truncated
		budget -= len(occurrences)
		result.Events = append(result.Events, e)
		result.Occurrences = append(result.Occurrences, occurrences...)
	}

	sort.SliceStable(result.Occurrences, func(i, j int) bool {
		return result.Occurrences[i].StartsAt.Before(result.Occurrences[j].StartsAt)
	})

	return result, nil
}

// clampWindow resolves the optional window bounds into a concrete, bounded span.
func clampWindow(start, end *time.Time) (time.Time, time.Time, error) {
	from := time.Now().UTC()
	if start != nil {
		from = start.UTC()
	}

	to := from.Add(DefaultWindow)
	if end != nil {
		to = end.UTC()
	}

	if to.Before(from) {
		return time.Time{}, time.Time{}, errors.BadRequest("window_end must not be before window_start")
	}
	if to.Sub(from) > MaxWindow {
		to = from.Add(MaxWindow)
	}
	return from, to, nil
}

// UpdateEventParams is a partial update: a nil pointer leaves the field
// unchanged. The pointer-to-empty-string case is meaningful for location and
// channel_id, where it means "clear it".
type UpdateEventParams struct {
	Title       *string
	Description *string
	StartsAt    *time.Time
	EndsAt      *time.Time
	Timezone    *string
	Location    *string
	ChannelID   *string

	// Recurrence replaces the whole rule when non-nil. ClearRecurrence turns a
	// recurring event back into a one-off; setting both is a BadRequest rather
	// than a silent precedence rule.
	Recurrence      *RecurrenceRule
	ClearRecurrence bool

	// ReminderMinutes replaces the list when ReplaceReminders is true. The flag
	// exists so an empty list can mean "remove all reminders" instead of being
	// indistinguishable from "unchanged".
	ReminderMinutes  []int32
	ReplaceReminders bool
}

// UpdateEvent patches a series. Requires MANAGE_EVENTS, or that the caller is the
// event's creator (see requireWritable).
//
// # Re-basing
//
// Changing StartsAt or Timezone changes every occurrence's recurrence-id, because
// that id is derived from the anchor's local wall clock. The exceptions and the
// pending reminder jobs of the series are keyed by those ids, so both are dropped
// in the same operation. The alternative — leaving them — is worse than losing
// them: an exception whose id names no occurrence is invisible and un-deletable
// through the API, and a stale reminder job fires at a time the event is no
// longer at.
//
// Already-sent reminder jobs are NOT dropped. They are the record of what has
// been delivered, and deleting them would let the materializer re-create and
// re-send them.
func (s *Service) UpdateEvent(ctx context.Context, guildID, eventID string, p UpdateEventParams) (*Event, error) {
	a, event, err := s.requireWritable(ctx, guildID, eventID)
	if err != nil {
		return nil, err
	}

	oldStart, oldZone := event.StartsAt, event.Timezone
	oldRule := event.Recurrence

	if p.Title != nil {
		event.Title = *p.Title
	}
	if p.Description != nil {
		event.Description = *p.Description
	}
	if p.StartsAt != nil {
		event.StartsAt = p.StartsAt.UTC()
	}
	if p.EndsAt != nil {
		event.EndsAt = p.EndsAt.UTC()
	}
	if p.Timezone != nil {
		event.Timezone = *p.Timezone
	}
	if p.Location != nil {
		event.Location = *p.Location
		if event.Location != "" {
			// Location and channel are exclusive; setting one clears the other
			// rather than failing, because "move it out of the voice channel to
			// this address" is one intent, not two.
			event.ChannelID = nil
		}
	}
	if p.ChannelID != nil {
		if *p.ChannelID == "" {
			event.ChannelID = nil
		} else {
			cid, err := parseID(*p.ChannelID, "channel_id")
			if err != nil {
				return nil, err
			}
			event.ChannelID = &cid
			event.Location = ""
		}
	}

	switch {
	case p.ClearRecurrence && p.Recurrence != nil:
		return nil, errors.BadRequest("recurrence and clear_recurrence are mutually exclusive")
	case p.ClearRecurrence:
		event.Recurrence = RecurrenceRule{}
	case p.Recurrence != nil:
		event.Recurrence = *p.Recurrence
	}

	if p.ReplaceReminders {
		event.ReminderMinutes = p.ReminderMinutes
	}

	if err := s.validate(ctx, event); err != nil {
		return nil, err
	}
	if err := s.repo.UpdateEvent(ctx, event); err != nil {
		return nil, err
	}

	rebased := !event.StartsAt.Equal(oldStart) || event.Timezone != oldZone
	if rebased {
		if err := s.repo.DeleteExceptionsForEvent(ctx, event.ID); err != nil {
			return nil, err
		}
	}
	if rebased || !event.Recurrence.Equal(oldRule) || p.ReplaceReminders || p.EndsAt != nil {
		if err := s.repo.DeletePendingReminders(ctx, event.ID); err != nil {
			return nil, err
		}
	}

	if err := s.attachRSVPs(ctx, a.userID, []*Event{event}); err != nil {
		return nil, err
	}

	s.broadcast(ctx, a.guildID, &calendarv1.CalendarStreamEvent{
		Payload: &calendarv1.CalendarStreamEvent_CalendarEventUpdated{
			CalendarEventUpdated: &calendarv1.CalendarEventUpdated{Event: toProtoEvent(event)},
		},
	})

	return event, nil
}

// DeleteEvent soft-deletes a series and drops its not-yet-sent reminders.
// Requires MANAGE_EVENTS, or that the caller is the creator.
func (s *Service) DeleteEvent(ctx context.Context, guildID, eventID string) error {
	a, event, err := s.requireWritable(ctx, guildID, eventID)
	if err != nil {
		return err
	}

	if err := s.repo.DeleteEvent(ctx, event.ID); err != nil {
		return err
	}
	// A deleted event must not keep reminding people about itself. The worker
	// also re-checks the event on delivery, so this is belt and braces — but the
	// cheap half, and it stops the rows accumulating.
	if err := s.repo.DeletePendingReminders(ctx, event.ID); err != nil {
		return err
	}

	s.broadcast(ctx, a.guildID, &calendarv1.CalendarStreamEvent{
		Payload: &calendarv1.CalendarStreamEvent_CalendarEventDeleted{
			CalendarEventDeleted: &calendarv1.CalendarEventDeleted{
				EventId:   event.ID.String(),
				GuildId:   a.guildID.String(),
				DeletedBy: a.userID.String(),
			},
		},
	})

	return nil
}

// SetRSVP records the caller's answer to an event, or withdraws it when status is
// RSVPNone. Requires VIEW_EVENTS.
//
// Answering an invitation is not a privileged act — it is what the calendar is
// for — but you must be able to see an event to answer it, so the gate is the
// read permission rather than a bit of its own.
func (s *Service) SetRSVP(ctx context.Context, guildID, eventID string, status RSVPStatus) (*Event, error) {
	a, err := s.require(ctx, guildID, permissions.ViewEvents)
	if err != nil {
		return nil, err
	}
	eid, err := parseID(eventID, "event_id")
	if err != nil {
		return nil, err
	}

	event, err := s.repo.GetEvent(ctx, a.guildID, eid)
	if err != nil {
		return nil, err
	}

	switch {
	case status == RSVPNone:
		if err := s.repo.DeleteRSVP(ctx, event.ID, a.userID); err != nil {
			return nil, err
		}
	case status.Valid():
		if err := s.repo.SetRSVP(ctx, event.ID, a.userID, status); err != nil {
			return nil, err
		}
	default:
		return nil, errors.BadRequest("unsupported rsvp status")
	}

	if err := s.attachRSVPs(ctx, a.userID, []*Event{event}); err != nil {
		return nil, err
	}

	s.broadcast(ctx, a.guildID, &calendarv1.CalendarStreamEvent{
		Payload: &calendarv1.CalendarStreamEvent_CalendarEventRsvpUpdated{
			CalendarEventRsvpUpdated: &calendarv1.CalendarEventRsvpUpdated{
				EventId: event.ID.String(),
				GuildId: a.guildID.String(),
				UserId:  a.userID.String(),
				Status:  toProtoRSVPStatus(status),
				Counts:  toProtoRSVPCounts(event.RSVPCounts),
			},
		},
	})

	return event, nil
}

// ListRSVPs returns the answers to an event, optionally filtered to one status.
// Requires VIEW_EVENTS.
func (s *Service) ListRSVPs(ctx context.Context, guildID, eventID string, filter RSVPStatus) ([]RSVP, RSVPCounts, error) {
	a, err := s.require(ctx, guildID, permissions.ViewEvents)
	if err != nil {
		return nil, RSVPCounts{}, err
	}
	eid, err := parseID(eventID, "event_id")
	if err != nil {
		return nil, RSVPCounts{}, err
	}
	if _, err := s.repo.GetEvent(ctx, a.guildID, eid); err != nil {
		return nil, RSVPCounts{}, err
	}

	list, err := s.repo.ListRSVPs(ctx, eid, filter)
	if err != nil {
		return nil, RSVPCounts{}, err
	}
	counts, err := s.repo.CountRSVPs(ctx, []uuid.UUID{eid})
	if err != nil {
		return nil, RSVPCounts{}, err
	}
	return list, counts[eid], nil
}

// UpdateOccurrenceParams overrides one instance of a series. A nil field leaves
// the series' value in place for that occurrence.
type UpdateOccurrenceParams struct {
	StartsAt    *time.Time
	EndsAt      *time.Time
	Title       *string
	Description *string
	Location    *string
	ChannelID   *string
}

// UpdateOccurrence moves or re-labels a single occurrence without touching the
// rule. Requires MANAGE_EVENTS, or that the caller is the creator.
//
// occurrenceID is the recurrence-id in Unix milliseconds: where the RULE puts the
// occurrence, not where a previous override moved it to. That is what makes the
// operation idempotent — editing the same occurrence twice addresses the same
// row both times, instead of chasing its own last move.
//
// The occurrence is verified to exist in the series before an override is
// written, so a typo cannot leave an exception attached to a date the event never
// falls on. A move is bounded by MaxExceptionShift because expansion searches by
// rule time and pads by exactly that much; a larger move would create an
// occurrence that no window could find.
func (s *Service) UpdateOccurrence(
	ctx context.Context,
	guildID, eventID string,
	occurrenceID int64,
	p UpdateOccurrenceParams,
) (*Occurrence, error) {
	a, event, err := s.requireWritable(ctx, guildID, eventID)
	if err != nil {
		return nil, err
	}

	ruleStart, err := s.verifyOccurrence(event, occurrenceID)
	if err != nil {
		return nil, err
	}

	x := Exception{EventID: event.ID, OccurrenceStart: ruleStart}
	if p.StartsAt != nil {
		// Truncated to match the anchor's precision, so an override and a rule
		// time are always comparable at the same resolution.
		start := p.StartsAt.UTC().Truncate(time.Millisecond)
		if shift := start.Sub(ruleStart); shift > MaxExceptionShift || shift < -MaxExceptionShift {
			return nil, errors.BadRequest("an occurrence may not be moved more than 30 days from its scheduled time")
		}
		x.StartsAt = &start
	}
	if p.EndsAt != nil {
		end := p.EndsAt.UTC().Truncate(time.Millisecond)
		x.EndsAt = &end
	}
	if x.StartsAt != nil && x.EndsAt != nil && x.EndsAt.Before(*x.StartsAt) {
		return nil, errors.BadRequest("ends_at must not be before starts_at")
	}
	if p.Title != nil {
		if l := len([]rune(*p.Title)); l == 0 || l > maxTitleLen {
			return nil, errors.BadRequest("title must be between 1 and 200 characters")
		}
		x.Title = p.Title
	}
	if p.Description != nil {
		if len([]rune(*p.Description)) > maxDescriptionLen {
			return nil, errors.BadRequest("description must be at most 4000 characters")
		}
		x.Description = p.Description
	}
	if p.Location != nil {
		if len([]rune(*p.Location)) > maxLocationLen {
			return nil, errors.BadRequest("location must be at most 500 characters")
		}
		x.Location = p.Location
	}
	if p.ChannelID != nil && *p.ChannelID != "" {
		cid, err := parseID(*p.ChannelID, "channel_id")
		if err != nil {
			return nil, err
		}
		owner, err := s.repo.ChannelGuild(ctx, cid)
		if err != nil {
			return nil, err
		}
		if owner != event.GuildID {
			return nil, errors.BadRequest("channel_id must name a channel in this guild")
		}
		x.ChannelID = &cid
		x.Location = nil
	}

	if err := s.repo.UpsertException(ctx, &x); err != nil {
		return nil, err
	}
	// The occurrence's start may have moved, so any job already materialized for
	// it is scheduled off the wrong instant. Only pending jobs are dropped; one
	// that already fired stays on record.
	if p.StartsAt != nil {
		if err := s.repo.DeletePendingReminderOccurrence(ctx, event.ID, ruleStart); err != nil {
			return nil, err
		}
	}

	occ, err := s.materializeOne(ctx, event, ruleStart)
	if err != nil {
		return nil, err
	}

	s.broadcast(ctx, a.guildID, &calendarv1.CalendarStreamEvent{
		Payload: &calendarv1.CalendarStreamEvent_CalendarOccurrenceUpdated{
			CalendarOccurrenceUpdated: &calendarv1.CalendarOccurrenceUpdated{
				EventId:    event.ID.String(),
				GuildId:    a.guildID.String(),
				Occurrence: toProtoOccurrence(occ),
			},
		},
	})

	return occ, nil
}

// CancelOccurrence removes one instance from a series without ending it.
// Requires MANAGE_EVENTS, or that the caller is the creator.
func (s *Service) CancelOccurrence(ctx context.Context, guildID, eventID string, occurrenceID int64) error {
	a, event, err := s.requireWritable(ctx, guildID, eventID)
	if err != nil {
		return err
	}

	ruleStart, err := s.verifyOccurrence(event, occurrenceID)
	if err != nil {
		return err
	}

	if err := s.repo.UpsertException(ctx, &Exception{
		EventID:         event.ID,
		OccurrenceStart: ruleStart,
		Cancelled:       true,
	}); err != nil {
		return err
	}
	if err := s.repo.DeletePendingReminderOccurrence(ctx, event.ID, ruleStart); err != nil {
		return err
	}

	s.broadcast(ctx, a.guildID, &calendarv1.CalendarStreamEvent{
		Payload: &calendarv1.CalendarStreamEvent_CalendarOccurrenceUpdated{
			CalendarOccurrenceUpdated: &calendarv1.CalendarOccurrenceUpdated{
				EventId:   event.ID.String(),
				GuildId:   a.guildID.String(),
				Cancelled: true,
				Occurrence: &calendarv1.EventOccurrence{
					EventId:      event.ID.String(),
					OccurrenceId: occurrenceKey(ruleStart),
				},
			},
		},
	})

	return nil
}

// RestoreOccurrence deletes an occurrence's exception, undoing both a move and a
// cancellation. Requires MANAGE_EVENTS, or that the caller is the creator.
func (s *Service) RestoreOccurrence(ctx context.Context, guildID, eventID string, occurrenceID int64) error {
	a, event, err := s.requireWritable(ctx, guildID, eventID)
	if err != nil {
		return err
	}

	removed, err := s.repo.DeleteException(ctx, event.ID, occurrenceTime(occurrenceID))
	if err != nil {
		return err
	}
	if !removed {
		return errors.NotFound("this occurrence has not been changed")
	}

	occ, err := s.materializeOne(ctx, event, occurrenceTime(occurrenceID))
	if err != nil {
		return err
	}

	s.broadcast(ctx, a.guildID, &calendarv1.CalendarStreamEvent{
		Payload: &calendarv1.CalendarStreamEvent_CalendarOccurrenceUpdated{
			CalendarOccurrenceUpdated: &calendarv1.CalendarOccurrenceUpdated{
				EventId:    event.ID.String(),
				GuildId:    a.guildID.String(),
				Occurrence: toProtoOccurrence(occ),
			},
		},
	})

	return nil
}

// verifyOccurrence checks that occurrenceID names a real occurrence of the series
// and returns it as an instant.
//
// It confirms membership by expanding a one-instant-wide window around the
// candidate and looking for a rule-derived start that matches exactly. That is
// cheap thanks to the expander's skip-ahead, and it is the only honest way to
// answer the question: an id is a member of the series if and only if the rule
// produces it.
func (s *Service) verifyOccurrence(e *Event, occurrenceID int64) (time.Time, error) {
	target := occurrenceTime(occurrenceID)

	loc, err := e.zone()
	if err != nil {
		return time.Time{}, err
	}

	// Two candidates is enough: the expander starts at approxIndex-1, so the
	// occurrence at exactly target is either the first or the second it yields.
	starts, _ := expandRuleStarts(e, loc, target, target, 2)
	for _, candidate := range starts {
		if candidate.Equal(target) {
			return candidate, nil
		}
	}
	return time.Time{}, errors.NotFound("this event has no occurrence at that time")
}

// materializeOne re-reads an occurrence's exception and produces the effective
// occurrence, used to report the result of an override back to the caller.
//
// It re-reads rather than reusing the Exception the caller just wrote, so the
// response describes what is actually stored — including anything a concurrent
// edit changed between the write and the read.
func (s *Service) materializeOne(ctx context.Context, e *Event, ruleStart time.Time) (*Occurrence, error) {
	loc, err := e.zone()
	if err != nil {
		return nil, err
	}

	byID := map[int64]Exception{}
	stored, err := s.repo.ListExceptions(ctx, []uuid.UUID{e.ID})
	if err != nil {
		return nil, err
	}
	for _, x := range stored[e.ID] {
		byID[occurrenceKey(x.OccurrenceStart)] = x
	}

	occ, live := e.materialize(loc, ruleStart, byID)
	if !live {
		// A cancelled occurrence still has an identity, which is what a client
		// needs in order to restore it.
		return &Occurrence{
			EventID:         e.ID,
			GuildID:         e.GuildID,
			OccurrenceStart: ruleStart,
			Timezone:        e.Timezone,
		}, nil
	}
	return &occ, nil
}

// broadcast fans a calendar event out to every guild member who may see the
// calendar.
//
// The Hub has no guild topic, so this is a per-user delivery loop, mirroring
// guilds.Service.broadcastToGuild. Unlike that one it also filters on
// VIEW_EVENTS: a guild that has taken the calendar away from a role should not
// have event titles pushed to that role over the stream. The filter costs one
// checker call per member, which is Redis-cached and runs detached from the
// request.
//
// The fan-out is detached because it outlives the RPC; inheriting a context
// cancelled when the handler returns would drop most events. Failures never fail
// the caller's mutation, which has already committed.
func (s *Service) broadcast(ctx context.Context, guildID uuid.UUID, ev *calendarv1.CalendarStreamEvent) {
	if s.publisher == nil {
		return
	}

	detached := context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(detached, 10*time.Second)
		defer cancel()

		recipients, err := s.viewers(ctx, guildID)
		if err != nil || len(recipients) == 0 {
			return
		}
		s.publisher.PublishToUsers(ctx, recipients, ev)
	}()
}

// viewers returns the guild members currently holding VIEW_EVENTS.
func (s *Service) viewers(ctx context.Context, guildID uuid.UUID) ([]uuid.UUID, error) {
	members, err := s.repo.GuildMemberIDs(ctx, guildID)
	if err != nil {
		return nil, err
	}
	pc, err := s.checker()
	if err != nil {
		return nil, err
	}

	out := make([]uuid.UUID, 0, len(members))
	for _, id := range members {
		bits, err := pc.Guild(ctx, guildID, id)
		if err != nil {
			// A checker failure must not silently widen the audience.
			continue
		}
		if bits.Has(permissions.ViewEvents) {
			out = append(out, id)
		}
	}
	return out, nil
}
