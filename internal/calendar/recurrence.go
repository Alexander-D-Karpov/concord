package calendar

import (
	"time"

	"github.com/google/uuid"
)

// Frequency is the calendar unit a recurring event repeats in. The zero value,
// FreqNone, means the event does not recur — so a plain Event literal is a
// one-off, which is the safer default.
//
// The values are the strings stored in calendar_events.recurrence_freq and
// constrained by its CHECK, so they are schema, not just Go.
type Frequency string

// The supported frequencies. There is deliberately no hourly or minutely unit:
// both are expressible, neither is meaningful for a guild calendar, and both
// make the expansion ceilings much harder to reason about.
const (
	FreqNone    Frequency = ""
	FreqDaily   Frequency = "daily"
	FreqWeekly  Frequency = "weekly"
	FreqMonthly Frequency = "monthly"
)

// Valid reports whether f is a frequency this package can expand. FreqNone is
// valid: it is how a one-off event spells its rule.
func (f Frequency) Valid() bool {
	switch f {
	case FreqNone, FreqDaily, FreqWeekly, FreqMonthly:
		return true
	}
	return false
}

// RecurrenceRule is how an event repeats. It is stored and expanded, never
// materialized.
//
// Count and Until are mutually exclusive (enforced by both the service and a
// table CHECK). With neither set the series has no end, which is fine precisely
// because nothing ever enumerates it in full.
type RecurrenceRule struct {
	Frequency Frequency
	// Interval is how many Frequency units separate occurrences. A value below
	// 1 is read as 1 rather than rejected here, so the pure expansion code
	// cannot be handed a rule that produces an infinite loop; the service
	// validates the caller-supplied value separately.
	Interval int
	// Count is the total number of occurrences INCLUDING the anchor. Zero means
	// unset.
	Count int
	// Until is the inclusive last instant at which an occurrence may START. An
	// occurrence that starts at exactly Until is included; one that starts after
	// it is not, even if the series would otherwise continue.
	Until *time.Time
}

// Recurs reports whether the rule produces more than the anchor occurrence.
func (r RecurrenceRule) Recurs() bool { return r.Frequency != FreqNone }

// Equal compares two rules by value.
//
// It exists because RecurrenceRule holds a *time.Time, so Go's == would compare
// Until by pointer identity — two rules that both end on the same instant would
// read as different, and the caller that asks this question (UpdateEvent,
// deciding whether a schedule change invalidated the pending reminder jobs) would
// discard work on every edit.
func (r RecurrenceRule) Equal(other RecurrenceRule) bool {
	if r.Frequency != other.Frequency ||
		r.EffectiveInterval() != other.EffectiveInterval() ||
		r.Count != other.Count {
		return false
	}
	switch {
	case r.Until == nil && other.Until == nil:
		return true
	case r.Until == nil || other.Until == nil:
		return false
	default:
		return r.Until.Equal(*other.Until)
	}
}

// EffectiveInterval is Interval clamped to at least 1. Every expansion step goes
// through it, which is what makes a zero or negative interval impossible to turn
// into a non-terminating loop.
func (r RecurrenceRule) EffectiveInterval() int {
	if r.Interval < 1 {
		return 1
	}
	return r.Interval
}

// Expansion ceilings. They exist because a recurrence rule can describe an
// infinite series and a read has to terminate; see the package doc.
const (
	// MaxWindow is the widest span ListEvents will expand. A year is enough for
	// every calendar view a client renders and short enough that the worst-case
	// expansion (a daily event) stays in the hundreds.
	MaxWindow = 366 * 24 * time.Hour

	// DefaultWindow is the span used when the caller supplies no window end.
	DefaultWindow = 30 * 24 * time.Hour

	// MaxOccurrencesPerEvent caps what one series may contribute to a window, so
	// a single daily event cannot crowd out every other event in the response.
	MaxOccurrencesPerEvent = 500

	// MaxOccurrencesPerWindow caps the whole response. Reaching either cap sets
	// the truncated flag, so a client can tell "no more events" from "ask for a
	// narrower window".
	MaxOccurrencesPerWindow = 2000

	// MaxExceptionShift bounds how far an exception may move an occurrence from
	// its rule time.
	//
	// It is not an arbitrary politeness limit: expansion finds candidate
	// occurrences by their RULE time, so an occurrence moved outside the search
	// range would silently vanish from the window it was moved into. Padding the
	// search by this bound is what makes moved occurrences findable, and an
	// unbounded shift would mean an unbounded pad.
	MaxExceptionShift = 30 * 24 * time.Hour

	// maxExpansionSteps bounds the generator loop itself. With the skip-ahead
	// below, a legitimate expansion takes at most a handful of steps more than
	// the number of occurrences it returns; this exists purely so that a bug in
	// the arithmetic degrades into a short result rather than a hung request.
	maxExpansionSteps = 10000
)

// Occurrence is one dated instance of a series, produced by expansion. It is
// computed on every read and never stored — except for whatever an exception
// overrode, which is already folded in by the time a caller sees it.
type Occurrence struct {
	EventID uuid.UUID
	GuildID uuid.UUID

	// OccurrenceStart is the RECURRENCE-ID: the instant this occurrence would
	// start at from the rule ALONE. It is the occurrence's identity and does not
	// change when the occurrence is moved, which is what lets a move be
	// addressed, restored, and matched to its already-materialized reminder job.
	OccurrenceStart time.Time

	// StartsAt and EndsAt are the EFFECTIVE instants, after any override.
	StartsAt time.Time
	EndsAt   time.Time

	// LocalStartsAt is StartsAt rendered in the event's own zone (RFC 3339 with
	// offset). It is carried on the wire so the organizer's intended wall clock
	// survives to a client that has no tz database.
	LocalStartsAt string
	Timezone      string

	Title       string
	Description string
	Location    string
	ChannelID   *uuid.UUID

	// Overridden is true when an exception row applied to this occurrence.
	Overridden bool
}

// zone resolves an event's IANA timezone. A stored zone that this binary's tz
// database does not know is an error rather than a silent fallback to UTC:
// expanding a series in the wrong zone produces plausible-looking times that are
// off by an hour for half the year, which is far worse than a failed read.
func (e *Event) zone() (*time.Location, error) {
	return LoadZone(e.Timezone)
}

// LoadZone resolves an IANA zone name, rejecting the empty string. It is
// exported because the service validates a caller-supplied zone with it before
// the row is ever written — the whole model depends on this column being
// resolvable later.
func LoadZone(name string) (*time.Location, error) {
	if name == "" {
		return nil, errInvalidTimezone(name)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, errInvalidTimezone(name)
	}
	return loc, nil
}

// Duration is how long one occurrence lasts. It is absolute, not wall-clock: see
// the package doc for why an occurrence's end is derived by adding this rather
// than by re-resolving a local end time.
func (e *Event) Duration() time.Duration { return e.EndsAt.Sub(e.StartsAt) }

// occurrenceStart computes the rule-derived start of the n'th occurrence
// (0-based; n == 0 is the anchor).
//
// This is the single implementation of the timezone model. It takes the anchor's
// LOCAL wall clock, advances the local calendar by n rule steps while holding
// the clock fixed, and re-resolves the result to an instant in loc. The
// re-resolution is where a DST offset change enters, which is exactly what makes
// "09:00 every week" stay at 09:00.
//
// Monthly recurrence clamps the day to the target month's length rather than
// letting time.Date normalize it: Go would turn 31 February into 3 March, which
// would both skip February and shift every later occurrence's meaning. Clamping
// keeps a series anchored on the 31st on the 28th in February and back on the
// 31st in March, which is what every calendar application does.
func occurrenceStart(anchor time.Time, loc *time.Location, rule RecurrenceRule, n int) time.Time {
	local := anchor.In(loc)
	year, month, day := local.Date()
	hour, minute, sec := local.Clock()
	nsec := local.Nanosecond()

	step := rule.EffectiveInterval() * n

	switch rule.Frequency {
	case FreqDaily:
		// Out-of-range days are normalized by time.Date, which is correct here:
		// "the 40th of January" genuinely is the 9th of February.
		day += step
	case FreqWeekly:
		day += step * 7
	case FreqMonthly:
		y, m := addMonths(year, int(month), step)
		if dim := daysInMonth(y, m); day > dim {
			day = dim
		}
		year, month = y, time.Month(m)
	}

	return time.Date(year, month, day, hour, minute, sec, nsec, loc).UTC()
}

// addMonths advances a (year, 1-based month) pair by delta months. delta is
// never negative in this package, but the arithmetic is written to floor rather
// than truncate so that a future caller passing a negative value gets the
// calendar-correct answer instead of a silently wrong one.
func addMonths(year, month, delta int) (int, int) {
	total := year*12 + (month - 1) + delta
	y := total / 12
	m := total % 12
	if m < 0 {
		m += 12
		y--
	}
	return y, m + 1
}

// daysInMonth returns the number of days in a (year, 1-based month). Day 0 of
// the following month is the last day of this one, which is the shortest correct
// way to say it and handles leap years without a table.
func daysInMonth(year, month int) int {
	return time.Date(year, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// approxIndex estimates the occurrence index that lands on or just before target,
// so expansion can start near the read window instead of walking from the anchor.
//
// It is deliberately an estimate that never OVER-shoots: the caller steps back
// one more index and then advances until it passes the window start, so being a
// step early costs one wasted iteration while being a step late would silently
// drop an occurrence. Both arguments must already be in the event's zone —
// comparing calendar dates across zones is how off-by-one-day bugs get in.
func approxIndex(anchorLocal, targetLocal time.Time, rule RecurrenceRule) int {
	interval := int64(rule.EffectiveInterval())

	switch rule.Frequency {
	case FreqDaily:
		return int((civilDay(targetLocal) - civilDay(anchorLocal)) / interval)
	case FreqWeekly:
		return int((civilDay(targetLocal) - civilDay(anchorLocal)) / (7 * interval))
	case FreqMonthly:
		ay, am, _ := anchorLocal.Date()
		ty, tm, _ := targetLocal.Date()
		return int((int64(ty-ay)*12 + int64(tm-am)) / interval)
	}
	return 0
}

// civilDay returns t's calendar date as a day number, counting only Y/M/D and
// ignoring the clock and the offset entirely.
//
// Days are counted this way rather than by subtracting two local midnights
// because two midnights either side of a DST transition are 23 or 25 hours
// apart, so dividing their difference by 24 is off by a day near every
// transition — precisely the region this package must get right.
func civilDay(t time.Time) int64 {
	y, m, d := t.Date()
	return daysFromCivil(int64(y), int64(m), int64(d))
}

// daysFromCivil converts a proleptic Gregorian date to days since 1970-01-01.
// It is Howard Hinnant's branch-free civil_from_days inverse, used unchanged
// because it is exact for every year and needs no lookup tables.
func daysFromCivil(y, m, d int64) int64 {
	if m <= 2 {
		y--
	}
	era := y / 400
	if y < 0 {
		era = (y - 399) / 400
	}
	yoe := y - era*400 // [0, 399]
	mp := m + 9
	if m > 2 {
		mp = m - 3
	}
	doy := (153*mp+2)/5 + d - 1            // [0, 365]
	doe := yoe*365 + yoe/4 - yoe/100 + doy // [0, 146096]
	return era*146097 + doe - 719468
}

// expandRuleStarts returns the rule-derived starts of e that fall in [from, to],
// in chronological order, plus whether the limit cut the list short.
//
// It never walks the series from its anchor: approxIndex jumps to the window and
// the loop advances from there, so the cost is proportional to what is returned
// rather than to how old the series is.
func expandRuleStarts(e *Event, loc *time.Location, from, to time.Time, limit int) ([]time.Time, bool) {
	rule := e.Recurrence

	if !rule.Recurs() {
		if e.StartsAt.Before(from) || e.StartsAt.After(to) {
			return nil, false
		}
		return []time.Time{e.StartsAt}, false
	}

	n := approxIndex(e.StartsAt.In(loc), from.In(loc), rule) - 1
	if n < 0 {
		n = 0
	}

	out := make([]time.Time, 0, 16)
	for steps := 0; steps < maxExpansionSteps; steps++ {
		if rule.Count > 0 && n >= rule.Count {
			break
		}

		start := occurrenceStart(e.StartsAt, loc, rule, n)
		if rule.Until != nil && start.After(*rule.Until) {
			break
		}
		if start.After(to) {
			break
		}
		if !start.Before(from) {
			if len(out) >= limit {
				return out, true
			}
			out = append(out, start)
		}
		n++
	}

	return out, false
}

// ExpandOccurrences expands e over the window [from, to] and folds in its
// exceptions, returning the occurrences that OVERLAP the window (an event
// already in progress at from is included) and whether the limit truncated them.
//
// The search range is padded on both sides: by the event's duration, so an
// occurrence that started before the window but is still running is found; and,
// only when the event actually has exceptions, by MaxExceptionShift, so an
// occurrence moved INTO the window from outside it is found too. Candidates are
// generated by rule time, so an occurrence that was moved can only be discovered
// by looking where the rule put it.
//
// A limit of zero or less is read as MaxOccurrencesPerEvent.
func ExpandOccurrences(e *Event, exceptions []Exception, from, to time.Time, limit int) ([]Occurrence, bool, error) {
	loc, err := e.zone()
	if err != nil {
		return nil, false, err
	}
	if limit <= 0 {
		limit = MaxOccurrencesPerEvent
	}

	byID := make(map[int64]Exception, len(exceptions))
	for _, x := range exceptions {
		byID[occurrenceKey(x.OccurrenceStart)] = x
	}

	pad := time.Duration(0)
	if len(exceptions) > 0 {
		pad = MaxExceptionShift
	}
	searchFrom := from.Add(-e.Duration() - pad)
	searchTo := to.Add(pad)

	starts, truncated := expandRuleStarts(e, loc, searchFrom, searchTo, limit)

	out := make([]Occurrence, 0, len(starts))
	for _, start := range starts {
		occ, live := e.materialize(loc, start, byID)
		if !live {
			continue
		}
		// Overlap, not containment: an occurrence counts if any part of it falls
		// inside the window.
		if !occ.EndsAt.After(from) || occ.StartsAt.After(to) {
			continue
		}
		out = append(out, occ)
	}

	return out, truncated, nil
}

// materialize turns one rule-derived start into an Occurrence, applying an
// exception if one is keyed to it. It reports live=false when the occurrence has
// been cancelled, which is how a cancellation removes an instance from a series
// without touching the rule.
//
// An override of StartsAt alone moves the whole occurrence and keeps its length;
// an explicit EndsAt override then replaces that length. Doing it in this order
// means "shift the meeting an hour later" needs one field, not two.
func (e *Event) materialize(loc *time.Location, ruleStart time.Time, byID map[int64]Exception) (Occurrence, bool) {
	occ := Occurrence{
		EventID:         e.ID,
		GuildID:         e.GuildID,
		OccurrenceStart: ruleStart,
		StartsAt:        ruleStart,
		EndsAt:          ruleStart.Add(e.Duration()),
		Timezone:        e.Timezone,
		Title:           e.Title,
		Description:     e.Description,
		Location:        e.Location,
		ChannelID:       e.ChannelID,
	}

	if x, ok := byID[occurrenceKey(ruleStart)]; ok {
		if x.Cancelled {
			return Occurrence{}, false
		}
		occ.Overridden = true
		if x.StartsAt != nil {
			occ.StartsAt = x.StartsAt.UTC()
			occ.EndsAt = occ.StartsAt.Add(e.Duration())
		}
		if x.EndsAt != nil {
			occ.EndsAt = x.EndsAt.UTC()
		}
		if x.Title != nil {
			occ.Title = *x.Title
		}
		if x.Description != nil {
			occ.Description = *x.Description
		}
		if x.Location != nil {
			occ.Location = *x.Location
			occ.ChannelID = nil
		}
		if x.ChannelID != nil {
			occ.ChannelID = x.ChannelID
			occ.Location = ""
		}
	}

	occ.LocalStartsAt = occ.StartsAt.In(loc).Format(time.RFC3339)
	return occ, true
}

// occurrenceKey renders a recurrence-id as Unix milliseconds in UTC. It is the
// wire form, the map key used while folding in exceptions, and the URL path
// segment that addresses a single occurrence — all three are the same value on
// purpose, so an id cannot mean one thing in a request and another in storage.
//
// Milliseconds rather than RFC 3339: a timestamp with colons in it is a poor
// path segment, and grpc-gateway's route patterns reserve ':'.
func occurrenceKey(t time.Time) int64 { return t.UTC().UnixMilli() }

// occurrenceTime is the inverse of occurrenceKey.
func occurrenceTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
