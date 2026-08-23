package calendar

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// mustZone resolves an IANA zone or fails the test. A missing tz database would
// otherwise make every assertion below meaningless rather than failing loudly.
func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load zone %q: %v (is the tz database installed?)", name, err)
	}
	return loc
}

// weeklyEvent builds an in-memory weekly series anchored at the given local wall
// clock in zone, lasting one hour. No database is involved: expansion is pure.
func weeklyEvent(t *testing.T, zone string, year int, month time.Month, day, hour int) *Event {
	t.Helper()
	loc := mustZone(t, zone)
	start := time.Date(year, month, day, hour, 0, 0, 0, loc)
	return &Event{
		ID:         uuid.New(),
		GuildID:    uuid.New(),
		Title:      "standup",
		StartsAt:   start.UTC(),
		EndsAt:     start.Add(time.Hour).UTC(),
		Timezone:   zone,
		Recurrence: RecurrenceRule{Frequency: FreqWeekly, Interval: 1},
	}
}

// localClock renders an instant's wall clock in a zone as "15:04", which is the
// only thing these tests actually care about.
func localClock(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("15:04")
}

// TestWeeklyKeepsLocalTimeAcrossSpringForward is the assertion this whole package
// is shaped around: a 09:00 weekly meeting is still at 09:00 after the clocks go
// forward, which means its UTC instant MOVED by an hour.
//
// The naive implementation — anchor + 7*24h — would keep the instant fixed at
// 14:00 UTC and silently show the meeting at 10:00 local from March onwards. That
// is the bug this test exists to catch, so it asserts both the right answer and
// the absence of the wrong one.
//
// America/New_York, 2026: EST (UTC-5) until 02:00 on Sunday 8 March, EDT (UTC-4)
// afterwards. Monday 2 March is before the transition, Monday 9 March is after.
func TestWeeklyKeepsLocalTimeAcrossSpringForward(t *testing.T) {
	loc := mustZone(t, "America/New_York")
	event := weeklyEvent(t, "America/New_York", 2026, time.March, 2, 9)

	from := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.March, 20, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(occurrences) != 3 {
		t.Fatalf("got %d occurrences, want 3 (2, 9 and 16 March)", len(occurrences))
	}

	for i, occ := range occurrences {
		if got := localClock(occ.StartsAt, loc); got != "09:00" {
			t.Errorf("occurrence %d starts at %s local, want 09:00 (instant %s)",
				i, got, occ.StartsAt.Format(time.RFC3339))
		}
	}

	// Before the transition: 09:00 EST is 14:00 UTC.
	wantFirst := time.Date(2026, time.March, 2, 14, 0, 0, 0, time.UTC)
	if !occurrences[0].StartsAt.Equal(wantFirst) {
		t.Errorf("first occurrence = %s, want %s", occurrences[0].StartsAt, wantFirst)
	}

	// After it: 09:00 EDT is 13:00 UTC. This is the value a fixed 7*24h step
	// would get wrong.
	wantSecond := time.Date(2026, time.March, 9, 13, 0, 0, 0, time.UTC)
	if !occurrences[1].StartsAt.Equal(wantSecond) {
		t.Errorf("second occurrence = %s, want %s (the clocks went forward on 8 March; "+
			"14:00 UTC here would mean the series drifted to 10:00 local)",
			occurrences[1].StartsAt, wantSecond)
	}

	naive := occurrences[0].StartsAt.Add(7 * 24 * time.Hour)
	if occurrences[1].StartsAt.Equal(naive) {
		t.Errorf("second occurrence equals anchor+7*24h (%s): the expansion is doing instant "+
			"arithmetic instead of wall-clock arithmetic", naive)
	}

	// The occurrence's LENGTH is absolute and must not have moved with the offset.
	if d := occurrences[1].EndsAt.Sub(occurrences[1].StartsAt); d != time.Hour {
		t.Errorf("occurrence lasts %v, want 1h: an event's duration is absolute, not wall-clock", d)
	}
}

// TestWeeklyKeepsLocalTimeAcrossFallBack is the mirror image: when the clocks go
// back the same 09:00 becomes a LATER instant. A test on only the spring
// transition would pass for an implementation that hard-coded the wrong sign.
func TestWeeklyKeepsLocalTimeAcrossFallBack(t *testing.T) {
	loc := mustZone(t, "America/New_York")
	event := weeklyEvent(t, "America/New_York", 2026, time.October, 26, 9)

	from := time.Date(2026, time.October, 25, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.November, 10, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(occurrences) != 3 {
		t.Fatalf("got %d occurrences, want 3 (26 Oct, 2 and 9 Nov)", len(occurrences))
	}

	for i, occ := range occurrences {
		if got := localClock(occ.StartsAt, loc); got != "09:00" {
			t.Errorf("occurrence %d starts at %s local, want 09:00", i, got)
		}
	}

	// 09:00 EDT = 13:00 UTC, then 09:00 EST = 14:00 UTC after 1 November.
	if want := time.Date(2026, time.October, 26, 13, 0, 0, 0, time.UTC); !occurrences[0].StartsAt.Equal(want) {
		t.Errorf("first occurrence = %s, want %s", occurrences[0].StartsAt, want)
	}
	if want := time.Date(2026, time.November, 2, 14, 0, 0, 0, time.UTC); !occurrences[1].StartsAt.Equal(want) {
		t.Errorf("second occurrence = %s, want %s (the clocks went back on 1 November)",
			occurrences[1].StartsAt, want)
	}
}

// TestWeeklyAcrossEuropeanTransition covers a second real zone whose transition
// falls on a different date from the American one, so a test that happened to
// pass because of a hard-coded US rule fails here.
//
// Europe/Berlin, 2026: CET (UTC+1) until 02:00 on Sunday 29 March, CEST (UTC+2)
// afterwards.
func TestWeeklyAcrossEuropeanTransition(t *testing.T) {
	loc := mustZone(t, "Europe/Berlin")
	event := weeklyEvent(t, "Europe/Berlin", 2026, time.March, 23, 9)

	from := time.Date(2026, time.March, 22, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.April, 7, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(occurrences) < 2 {
		t.Fatalf("got %d occurrences, want at least 2", len(occurrences))
	}

	if want := time.Date(2026, time.March, 23, 8, 0, 0, 0, time.UTC); !occurrences[0].StartsAt.Equal(want) {
		t.Errorf("first occurrence = %s, want %s (09:00 CET)", occurrences[0].StartsAt, want)
	}
	if want := time.Date(2026, time.March, 30, 7, 0, 0, 0, time.UTC); !occurrences[1].StartsAt.Equal(want) {
		t.Errorf("second occurrence = %s, want %s (09:00 CEST)", occurrences[1].StartsAt, want)
	}
	for i, occ := range occurrences {
		if got := localClock(occ.StartsAt, loc); got != "09:00" {
			t.Errorf("occurrence %d starts at %s local, want 09:00", i, got)
		}
	}
}

// TestWeeklyInZoneWithoutDST is the control. Europe/Moscow has had a fixed UTC+3
// offset since 2014, so the same series must produce a constant UTC instant —
// proving the wall-clock arithmetic does not introduce a drift of its own where
// there is no transition to follow.
func TestWeeklyInZoneWithoutDST(t *testing.T) {
	event := weeklyEvent(t, "Europe/Moscow", 2026, time.March, 2, 9)

	from := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.April, 15, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(occurrences) != 7 {
		t.Fatalf("got %d occurrences, want 7", len(occurrences))
	}
	for i, occ := range occurrences {
		want := time.Date(2026, time.March, 2+7*i, 6, 0, 0, 0, time.UTC) // 09:00 MSK
		if !occ.StartsAt.Equal(want) {
			t.Errorf("occurrence %d = %s, want %s", i, occ.StartsAt, want)
		}
	}
}

// TestDailyAcrossSpringForward checks the daily step through a transition, so the
// day-arithmetic path is covered as well as the weekly one.
func TestDailyAcrossSpringForward(t *testing.T) {
	loc := mustZone(t, "America/New_York")
	start := time.Date(2026, time.March, 6, 9, 0, 0, 0, loc)
	event := &Event{
		ID:         uuid.New(),
		Title:      "daily",
		StartsAt:   start.UTC(),
		EndsAt:     start.Add(30 * time.Minute).UTC(),
		Timezone:   "America/New_York",
		Recurrence: RecurrenceRule{Frequency: FreqDaily, Interval: 1},
	}

	from := time.Date(2026, time.March, 5, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.March, 12, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	for i, occ := range occurrences {
		if got := localClock(occ.StartsAt, loc); got != "09:00" {
			t.Errorf("day %d starts at %s local, want 09:00", i, got)
		}
	}
}

// TestMonthlyClampsToEndOfMonth pins the one place this package deliberately
// refuses time.Date's normalization: a series anchored on the 31st must fall on
// the last day of a shorter month, not spill into the next one.
func TestMonthlyClampsToEndOfMonth(t *testing.T) {
	loc := mustZone(t, "Europe/Moscow")
	start := time.Date(2026, time.January, 31, 12, 0, 0, 0, loc)
	event := &Event{
		ID:         uuid.New(),
		Title:      "month end",
		StartsAt:   start.UTC(),
		EndsAt:     start.Add(time.Hour).UTC(),
		Timezone:   "Europe/Moscow",
		Recurrence: RecurrenceRule{Frequency: FreqMonthly, Interval: 1, Count: 4},
	}

	from := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(occurrences) != 4 {
		t.Fatalf("got %d occurrences, want 4 (Count)", len(occurrences))
	}

	wantDays := []struct {
		month time.Month
		day   int
	}{
		{time.January, 31},
		{time.February, 28}, // clamped, NOT 3 March
		{time.March, 31},    // and back to the 31st, not stuck on the 28th
		{time.April, 30},
	}
	for i, want := range wantDays {
		local := occurrences[i].StartsAt.In(loc)
		if local.Month() != want.month || local.Day() != want.day {
			t.Errorf("occurrence %d = %s, want %s %d",
				i, local.Format("2 Jan 2006"), want.month, want.day)
		}
	}
}

// TestExceptionDoesNotAffectTheRestOfTheSeries is the other half of the
// exceptions contract: moving one occurrence must change exactly that occurrence.
// A model that rewrote the anchor to apply a move would shift every later date.
func TestExceptionDoesNotAffectTheRestOfTheSeries(t *testing.T) {
	loc := mustZone(t, "Europe/Moscow")
	event := weeklyEvent(t, "Europe/Moscow", 2026, time.March, 2, 9)

	// Move the second occurrence (9 March) three hours later, and cancel the
	// third (16 March).
	second := time.Date(2026, time.March, 9, 6, 0, 0, 0, time.UTC)
	third := time.Date(2026, time.March, 16, 6, 0, 0, 0, time.UTC)
	moved := second.Add(3 * time.Hour)

	exceptions := []Exception{
		{EventID: event.ID, OccurrenceStart: second, StartsAt: &moved},
		{EventID: event.ID, OccurrenceStart: third, Cancelled: true},
	}

	from := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.March, 31, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, exceptions, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}

	// 2, 9 (moved), 23 and 30 March. 16 March is cancelled.
	if len(occurrences) != 4 {
		t.Fatalf("got %d occurrences, want 4 (one of five cancelled)", len(occurrences))
	}

	if !occurrences[1].StartsAt.Equal(moved) {
		t.Errorf("moved occurrence = %s, want %s", occurrences[1].StartsAt, moved)
	}
	if !occurrences[1].Overridden {
		t.Error("moved occurrence is not flagged as overridden")
	}
	// Its identity is unchanged: that is what makes the move addressable and
	// reversible.
	if !occurrences[1].OccurrenceStart.Equal(second) {
		t.Errorf("moved occurrence's recurrence-id = %s, want %s (a move must not change the id)",
			occurrences[1].OccurrenceStart, second)
	}

	for _, occ := range occurrences {
		if occ.OccurrenceStart.Equal(third) {
			t.Fatal("the cancelled occurrence is still in the series")
		}
	}

	// Every untouched occurrence still sits at 09:00 local on its own week.
	for i, occ := range occurrences {
		if i == 1 {
			continue
		}
		if got := localClock(occ.StartsAt, loc); got != "09:00" {
			t.Errorf("untouched occurrence %d moved to %s local; an exception must affect only its own instance", i, got)
		}
		if occ.Overridden {
			t.Errorf("untouched occurrence %d is flagged as overridden", i)
		}
	}
}

// TestMovedOccurrenceIsFoundFromOutsideTheWindow covers the reason expansion pads
// its search range: an occurrence moved into a window is only discoverable by
// looking where the RULE put it.
func TestMovedOccurrenceIsFoundFromOutsideTheWindow(t *testing.T) {
	event := weeklyEvent(t, "Europe/Moscow", 2026, time.March, 2, 9)

	// The 9 March occurrence is pushed forward five days, into 14 March.
	ruleStart := time.Date(2026, time.March, 9, 6, 0, 0, 0, time.UTC)
	moved := ruleStart.Add(5 * 24 * time.Hour)
	exceptions := []Exception{{EventID: event.ID, OccurrenceStart: ruleStart, StartsAt: &moved}}

	// A window that contains 14 March but NOT 9 March.
	from := time.Date(2026, time.March, 13, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.March, 15, 0, 0, 0, 0, time.UTC)

	occurrences, _, err := ExpandOccurrences(event, exceptions, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(occurrences) != 1 {
		t.Fatalf("got %d occurrences, want 1 (the moved one)", len(occurrences))
	}
	if !occurrences[0].StartsAt.Equal(moved) {
		t.Errorf("occurrence = %s, want %s", occurrences[0].StartsAt, moved)
	}
}

// TestExpansionSkipsAheadToTheWindow proves the skip-ahead: a daily series that
// began years before the window still yields exactly the window's occurrences,
// and the first of them is the right day rather than the anchor.
func TestExpansionSkipsAheadToTheWindow(t *testing.T) {
	loc := mustZone(t, "America/New_York")
	start := time.Date(2019, time.January, 1, 9, 0, 0, 0, loc)
	event := &Event{
		ID:         uuid.New(),
		Title:      "long-running daily",
		StartsAt:   start.UTC(),
		EndsAt:     start.Add(time.Hour).UTC(),
		Timezone:   "America/New_York",
		Recurrence: RecurrenceRule{Frequency: FreqDaily, Interval: 3},
	}

	from := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.July, 10, 0, 0, 0, 0, time.UTC)

	occurrences, truncated, err := ExpandOccurrences(event, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if truncated {
		t.Error("a nine-day window of a three-day series should not truncate")
	}
	if len(occurrences) < 2 || len(occurrences) > 4 {
		t.Fatalf("got %d occurrences in a 9-day window of an every-3-days series, want 3-ish", len(occurrences))
	}
	if occurrences[0].StartsAt.Before(from) {
		t.Errorf("first occurrence %s precedes the window start %s", occurrences[0].StartsAt, from)
	}
	for i, occ := range occurrences {
		if got := localClock(occ.StartsAt, loc); got != "09:00" {
			t.Errorf("occurrence %d starts at %s local, want 09:00 after seven years of stepping", i, got)
		}
	}
}

// TestRecurrenceBounds checks that Count and Until each stop a series, and that
// Until is inclusive of an occurrence landing exactly on it.
func TestRecurrenceBounds(t *testing.T) {
	from := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC)

	counted := weeklyEvent(t, "Europe/Moscow", 2026, time.March, 2, 9)
	counted.Recurrence.Count = 3
	got, _, err := ExpandOccurrences(counted, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("Count=3 produced %d occurrences", len(got))
	}

	bounded := weeklyEvent(t, "Europe/Moscow", 2026, time.March, 2, 9)
	until := time.Date(2026, time.March, 16, 6, 0, 0, 0, time.UTC) // exactly the third occurrence
	bounded.Recurrence.Until = &until
	got, _, err = ExpandOccurrences(bounded, nil, from, to, 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("Until on an occurrence boundary produced %d occurrences, want 3 (Until is inclusive)", len(got))
	}
}

// TestExpansionTruncatesAtTheLimit checks the ceiling reports itself rather than
// silently returning a short list, which is what a client needs in order to know
// to ask for a narrower window.
func TestExpansionTruncatesAtTheLimit(t *testing.T) {
	event := weeklyEvent(t, "Europe/Moscow", 2026, time.March, 2, 9)
	event.Recurrence.Frequency = FreqDaily

	from := time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC)
	to := from.Add(MaxWindow)

	occurrences, truncated, err := ExpandOccurrences(event, nil, from, to, 10)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(occurrences) != 10 {
		t.Fatalf("got %d occurrences, want the limit of 10", len(occurrences))
	}
	if !truncated {
		t.Error("truncated is false after hitting the limit")
	}
}

// TestOneOffEventHasExactlyOneOccurrence checks the degenerate case: a rule-less
// event is a series of one, and window filtering still applies to it.
func TestOneOffEventHasExactlyOneOccurrence(t *testing.T) {
	loc := mustZone(t, "Europe/Moscow")
	start := time.Date(2026, time.May, 4, 18, 30, 0, 0, loc)
	event := &Event{
		ID:       uuid.New(),
		Title:    "one-off",
		StartsAt: start.UTC(),
		EndsAt:   start.Add(2 * time.Hour).UTC(),
		Timezone: "Europe/Moscow",
	}

	in, _, err := ExpandOccurrences(event,
		nil,
		time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, time.May, 31, 0, 0, 0, 0, time.UTC), 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(in) != 1 {
		t.Fatalf("got %d occurrences for a one-off event, want 1", len(in))
	}

	out, _, err := ExpandOccurrences(event,
		nil,
		time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, time.June, 30, 0, 0, 0, 0, time.UTC), 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("got %d occurrences outside the event's window, want 0", len(out))
	}
}

// TestOccurrenceInProgressIsIncluded checks the overlap rule: an event that
// started before the window but has not finished is part of it, which is what a
// client rendering "today" needs for a meeting that began yesterday evening.
func TestOccurrenceInProgressIsIncluded(t *testing.T) {
	start := time.Date(2026, time.May, 4, 22, 0, 0, 0, time.UTC)
	event := &Event{
		ID:       uuid.New(),
		Title:    "long meeting",
		StartsAt: start,
		EndsAt:   start.Add(4 * time.Hour),
		Timezone: "UTC",
	}

	got, _, err := ExpandOccurrences(event,
		nil,
		time.Date(2026, time.May, 5, 0, 0, 0, 0, time.UTC),
		time.Date(2026, time.May, 6, 0, 0, 0, 0, time.UTC), 0)
	if err != nil {
		t.Fatalf("ExpandOccurrences: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d occurrences, want 1 (the event is still running at the window start)", len(got))
	}
}

// TestUnknownTimezoneIsRejected checks that a zone this binary cannot resolve
// fails loudly instead of silently falling back to UTC, which would shift every
// occurrence of the series by the missing offset.
func TestUnknownTimezoneIsRejected(t *testing.T) {
	event := weeklyEvent(t, "Europe/Moscow", 2026, time.March, 2, 9)
	event.Timezone = "Mars/Olympus_Mons"

	if _, _, err := ExpandOccurrences(event, nil,
		time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC), 0); err == nil {
		t.Fatal("expanding an event with an unknown timezone succeeded")
	}
}

// TestDaysFromCivilRoundTrips checks the calendar-day helper against Go's own
// calendar over a long span including leap years, since every skip-ahead decision
// rests on it.
func TestDaysFromCivilRoundTrips(t *testing.T) {
	day := time.Date(1995, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2035, time.January, 1, 0, 0, 0, 0, time.UTC)
	for ; day.Before(end); day = day.AddDate(0, 0, 1) {
		want := day.Unix() / 86400
		if got := civilDay(day); got != want {
			t.Fatalf("civilDay(%s) = %d, want %d", day.Format("2006-01-02"), got, want)
		}
	}
}
