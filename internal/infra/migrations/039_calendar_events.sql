-- Guild calendar: scheduled events, recurrence, RSVPs and crash-safe reminders.
--
-- ===========================================================================
-- The timezone model, which is the load-bearing decision in this schema
-- ===========================================================================
--
-- Every instant column here is TIMESTAMPTZ and therefore stores a true point in
-- time with no zone attached. That is necessary and NOT sufficient.
--
-- calendar_events.timezone holds the organizer's IANA zone name in addition to
-- the instant, because a recurrence rule is expressed in WALL CLOCK terms and a
-- wall clock is not a fixed offset from UTC. "Every Monday at 09:00 Europe/
-- Moscow" and "every Monday at 09:00 America/New_York" both mean 09:00 local
-- forever, but only the second one changes its UTC instant twice a year — and
-- if the series were expanded by adding 7*24h to the anchor instant, the New
-- York series would silently drift to 08:00 or 10:00 local after each DST
-- transition. Storing the instant alone makes that bug unfixable after the
-- fact, because the organizer's intent has already been thrown away.
--
-- So: starts_at/ends_at pin the FIRST occurrence as an instant, and timezone
-- records the frame the rule is interpreted in. Occurrence N is derived by
-- taking the anchor's local wall-clock fields in `timezone`, advancing the local
-- CALENDAR by N rule steps, and re-resolving that local date-time back to an
-- instant in that zone. See internal/calendar/recurrence.go, which is the only
-- place that arithmetic exists.
--
-- ends_at is stored as an instant rather than a local time for the same reason
-- inverted: an event's LENGTH is absolute. A 60-minute meeting that straddles a
-- spring-forward is still 60 minutes; it is the start that is pinned to the wall
-- clock, not the end. Every expanded occurrence therefore ends at
-- occurrence_start + (ends_at - starts_at).
--
-- ===========================================================================
-- Recurrence: rules, not rows
-- ===========================================================================
--
-- A recurring event is ONE row. Nothing here materializes occurrences; they are
-- expanded over a bounded read window (see internal/calendar's expansion
-- ceiling). The only per-occurrence rows that exist are exceptions — a single
-- instance moved or cancelled — and reminder delivery jobs, which are
-- materialized only just before they must fire and are garbage-collected after.

-- ---------------------------------------------------------------------------
-- calendar_events: the series definition
-- ---------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS calendar_events (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    guild_id     UUID NOT NULL REFERENCES guilds(id)   ON DELETE CASCADE,
    creator_id   UUID NOT NULL REFERENCES users(id),
    title        TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 200),
    description  TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 4000),

    -- The anchor occurrence, as instants.
    starts_at    TIMESTAMPTZ NOT NULL,
    ends_at      TIMESTAMPTZ NOT NULL,

    -- The organizer's IANA zone. Validated in Go with time.LoadLocation before
    -- the insert; Postgres cannot check it without the optional tz catalog being
    -- guaranteed present, and a CHECK that silently passes on some builds is
    -- worse than none.
    timezone     TEXT NOT NULL CHECK (length(timezone) BETWEEN 1 AND 64),

    -- Where it happens: free text OR a channel, never both. Two answers to one
    -- question is how a client ends up rendering a room name next to a street
    -- address. ON DELETE SET NULL rather than CASCADE: deleting a voice channel
    -- must not silently delete the meeting that was going to happen in it.
    location     TEXT NOT NULL DEFAULT '' CHECK (length(location) <= 500),
    channel_id   UUID REFERENCES channels(id) ON DELETE SET NULL,

    -- Recurrence rule. freq NULL means the event does not recur.
    recurrence_freq     TEXT CHECK (recurrence_freq IN ('daily','weekly','monthly')),
    recurrence_interval INT NOT NULL DEFAULT 1 CHECK (recurrence_interval BETWEEN 1 AND 1000),
    recurrence_count    INT CHECK (recurrence_count > 0),
    recurrence_until    TIMESTAMPTZ,

    -- Reminder lead times in minutes before an occurrence starts. Kept as an
    -- array on the row rather than a child table: it is a short, unordered,
    -- always-replaced-wholesale list that is never queried by value, and a child
    -- table would buy nothing but a join. The delivery JOBS are a separate table
    -- (calendar_reminder_deliveries) because those genuinely need per-row state.
    reminder_minutes_before INT[] NOT NULL DEFAULT '{}',

    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at   TIMESTAMPTZ,

    CONSTRAINT calendar_events_ends_after_start CHECK (ends_at >= starts_at),
    CONSTRAINT calendar_events_place_exclusive  CHECK (channel_id IS NULL OR location = ''),
    -- RFC 5545 forbids COUNT and UNTIL together, and so do we: two independent
    -- statements of when a series ends can disagree, and there is no principled
    -- tie-break.
    CONSTRAINT calendar_events_count_xor_until  CHECK (recurrence_count IS NULL OR recurrence_until IS NULL),
    -- A recurrence bound without a frequency is a rule fragment that expands to
    -- nothing; reject it at the boundary instead of ignoring it.
    CONSTRAINT calendar_events_bounds_need_freq CHECK (
        recurrence_freq IS NOT NULL
        OR (recurrence_count IS NULL AND recurrence_until IS NULL)
    )
);

-- The list query is always "this guild, occurrences overlapping a window". A
-- recurring event's row start can be far in the past, so the index cannot be a
-- range scan on starts_at alone; it exists to make the per-guild scan cheap and
-- to let the planner order by starts_at for the non-recurring majority.
CREATE INDEX IF NOT EXISTS idx_calendar_events_guild
    ON calendar_events (guild_id, starts_at)
    WHERE deleted_at IS NULL;

-- Recurring events must be visited by ListEvents for ANY window, however far in
-- the future, so they are indexed separately and read in full per guild.
CREATE INDEX IF NOT EXISTS idx_calendar_events_recurring
    ON calendar_events (guild_id)
    WHERE deleted_at IS NULL AND recurrence_freq IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_calendar_events_channel
    ON calendar_events (channel_id)
    WHERE channel_id IS NOT NULL AND deleted_at IS NULL;

-- The reminder materializer's driving query: every live event that wants any
-- reminder at all.
CREATE INDEX IF NOT EXISTS idx_calendar_events_with_reminders
    ON calendar_events (id)
    WHERE deleted_at IS NULL AND reminder_minutes_before <> '{}';

-- ---------------------------------------------------------------------------
-- calendar_event_exceptions: one instance moved or cancelled
-- ---------------------------------------------------------------------------
--
-- occurrence_start is the RECURRENCE-ID: the instant this occurrence WOULD start
-- at according to the rule alone, before any override. It is the identity of the
-- occurrence, so it never changes when the occurrence is moved — starts_at holds
-- the new time instead.
--
-- That identity is derived from the series' anchor and timezone, so changing
-- either re-bases every id. The service deletes this table's rows for the event
-- in the same transaction as such an edit rather than leaving rows that name
-- occurrences which no longer exist.
CREATE TABLE IF NOT EXISTS calendar_event_exceptions (
    event_id         UUID NOT NULL REFERENCES calendar_events(id) ON DELETE CASCADE,
    occurrence_start TIMESTAMPTZ NOT NULL,

    cancelled        BOOLEAN NOT NULL DEFAULT false,

    -- NULL means "inherit from the series" for every override column, which is
    -- why they are nullable even though the series' equivalents are NOT NULL.
    starts_at        TIMESTAMPTZ,
    ends_at          TIMESTAMPTZ,
    title            TEXT CHECK (title IS NULL OR length(title) BETWEEN 1 AND 200),
    description      TEXT CHECK (description IS NULL OR length(description) <= 4000),
    location         TEXT CHECK (location IS NULL OR length(location) <= 500),
    channel_id       UUID REFERENCES channels(id) ON DELETE SET NULL,

    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    PRIMARY KEY (event_id, occurrence_start),
    CONSTRAINT calendar_exceptions_ends_after_start CHECK (
        starts_at IS NULL OR ends_at IS NULL OR ends_at >= starts_at
    ),
    -- A cancelled occurrence has no content to override. Allowing both would
    -- leave the expansion code deciding which of two contradictory instructions
    -- wins.
    CONSTRAINT calendar_exceptions_cancel_is_bare CHECK (
        NOT cancelled
        OR (starts_at IS NULL AND ends_at IS NULL AND title IS NULL
            AND description IS NULL AND location IS NULL AND channel_id IS NULL)
    )
);

-- Expansion loads every exception for the events in the window at once.
CREATE INDEX IF NOT EXISTS idx_calendar_exceptions_event
    ON calendar_event_exceptions (event_id, occurrence_start);

-- ---------------------------------------------------------------------------
-- calendar_event_rsvps: going / maybe / not going
-- ---------------------------------------------------------------------------
--
-- The RSVP is per SERIES, not per occurrence. "I attend the Tuesday standup" is
-- the answer people actually give, and a per-occurrence model would need an RSVP
-- row materialized for every future instance of an infinite series — exactly the
-- thing the rest of this schema refuses to do. A member who cannot make one
-- instance is served by the organizer's exception, or by simply not showing up.
CREATE TABLE IF NOT EXISTS calendar_event_rsvps (
    event_id   UUID NOT NULL REFERENCES calendar_events(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    status     TEXT NOT NULL CHECK (status IN ('going','maybe','not_going')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (event_id, user_id)
);

-- "Who is coming to this event" and, for the reminder worker, "who should be
-- told about it".
CREATE INDEX IF NOT EXISTS idx_calendar_rsvps_event_status
    ON calendar_event_rsvps (event_id, status);

CREATE INDEX IF NOT EXISTS idx_calendar_rsvps_user
    ON calendar_event_rsvps (user_id);

-- ---------------------------------------------------------------------------
-- calendar_reminder_deliveries: the crash-safe reminder claim table
-- ---------------------------------------------------------------------------
--
-- This is the same shape as scheduled_messages (migration 015): a claimable job
-- row with status / processing_started_at / attempt_count, taken by
-- FOR UPDATE SKIP LOCKED so concurrent API replicas never grab the same row, and
-- swept back to 'pending' when a worker dies holding one.
--
-- What it adds on top of that pattern is the identity of the job. The primary
-- key (event_id, occurrence_start, minutes_before) IS the de-duplication
-- guarantee, and it is independent of the claim: the materializer inserts with
-- ON CONFLICT DO NOTHING, so it can run on every replica, on every tick, and
-- overlapping with itself, and still produce exactly one row per reminder per
-- occurrence. Without that key, a crash between "expand the window" and "record
-- what we sent" would re-send; with it, a re-run is a no-op.
--
-- occurrence_start is the RECURRENCE-ID, matching calendar_event_exceptions —
-- so a job survives its occurrence being MOVED (fire_at is recomputed), and is
-- deleted outright when the occurrence is cancelled.
CREATE TABLE IF NOT EXISTS calendar_reminder_deliveries (
    event_id         UUID NOT NULL REFERENCES calendar_events(id) ON DELETE CASCADE,
    occurrence_start TIMESTAMPTZ NOT NULL,
    minutes_before   INT NOT NULL CHECK (minutes_before BETWEEN 0 AND 40320), -- <= 28 days

    -- fire_at is the instant the reminder is due: the occurrence's EFFECTIVE
    -- start (after any exception move) minus minutes_before.
    fire_at          TIMESTAMPTZ NOT NULL,

    -- 'expired' is not a failure: it marks a job the worker deliberately dropped
    -- because it came due while the process was down and is now too stale to be
    -- useful. Firing a week of backlogged reminders at once after an outage is a
    -- worse outcome than firing none.
    status           TEXT NOT NULL DEFAULT 'pending'
                     CHECK (status IN ('pending','processing','sent','failed','expired')),
    attempt_count    INT NOT NULL DEFAULT 0,
    processing_started_at TIMESTAMPTZ,
    last_error       TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    PRIMARY KEY (event_id, occurrence_start, minutes_before)
);

-- The claim query: oldest due pending job first.
CREATE INDEX IF NOT EXISTS idx_calendar_reminders_due
    ON calendar_reminder_deliveries (fire_at)
    WHERE status = 'pending';

-- The recovery sweep: jobs abandoned mid-flight by a dead worker.
CREATE INDEX IF NOT EXISTS idx_calendar_reminders_processing
    ON calendar_reminder_deliveries (processing_started_at)
    WHERE status = 'processing';

COMMENT ON TABLE calendar_events IS
    'Guild calendar series. starts_at/ends_at are the first occurrence as instants; timezone is the IANA frame the recurrence rule is interpreted in, and both are required to expand a series correctly across a DST transition.';
COMMENT ON COLUMN calendar_events.timezone IS
    'Organizer IANA zone (e.g. Europe/Moscow). Not a display hint: occurrence N is derived from the anchor''s LOCAL wall clock in this zone, so 09:00 stays 09:00 and the UTC instant moves.';
COMMENT ON COLUMN calendar_event_exceptions.occurrence_start IS
    'RECURRENCE-ID: the instant the occurrence would start at from the rule alone. Stable identity; a moved occurrence keeps it and sets starts_at.';
COMMENT ON TABLE calendar_reminder_deliveries IS
    'Reminder jobs, materialized only within the worker''s lookahead horizon. The primary key is the de-duplication guarantee; the status/attempt_count columns are the crash-safe claim (FOR UPDATE SKIP LOCKED).';
