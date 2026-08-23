-- User profile surface: banner, pronouns, birthday, custom status, connected
-- accounts, and a real "invisible" status preference.
--
-- ===========================================================================
-- Birthday: three columns, not a DATE
-- ===========================================================================
--
-- A birthday is NOT a date. A date always carries a year, and a year is an age,
-- and an age is the single most sensitive thing on a social profile (it drives
-- minor-safety policy, targeted advertising, and identity-theft answers). Users
-- routinely want to say "my birthday is 4 March" and nothing more.
--
-- Storing that in a DATE column forces a sentinel year (0001, 1900, 1904...),
-- and every sentinel eventually leaks: it shows up in an export, a client
-- renders "1900" literally, or somebody computes an age from it and gets 126.
-- Worse, the sentinel is indistinguishable from a real value at the type level,
-- so no query can tell "year withheld" from "born in 1900". Once the sentinel is
-- in the data the distinction is unrecoverable.
--
-- Hence month/day as one unit and year as a genuinely separate, genuinely
-- nullable column. NULL year means "not shared", which is what NULL is for.
-- birthday_parts_ck enforces the only two legal shapes: nothing set at all, or
-- month+day set with the year optional. A year without a month/day is
-- meaningless and is rejected.
--
-- February 29 is allowed. Leap-day birthdays exist and clamping them to the 28th
-- is a bug users notice once a year.
--
-- birthday_visibility defaults to 'private': a profile field that silently
-- becomes public the moment it is filled in is a privacy bug, not a feature. The
-- user opts in.

ALTER TABLE users
    ADD COLUMN IF NOT EXISTS banner_url               TEXT        NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS pronouns                 TEXT        NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS birthday_month           SMALLINT,
    ADD COLUMN IF NOT EXISTS birthday_day             SMALLINT,
    ADD COLUMN IF NOT EXISTS birthday_year            SMALLINT,
    ADD COLUMN IF NOT EXISTS birthday_visibility      TEXT        NOT NULL DEFAULT 'private',
    ADD COLUMN IF NOT EXISTS custom_status_text       TEXT        NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS custom_status_emoji      TEXT        NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS custom_status_expires_at TIMESTAMP WITH TIME ZONE;

ALTER TABLE users DROP CONSTRAINT IF EXISTS users_birthday_parts_ck;
ALTER TABLE users ADD CONSTRAINT users_birthday_parts_ck CHECK (
    -- month and day are set together or not at all
    (birthday_month IS NULL) = (birthday_day IS NULL)
    -- a year alone says nothing and is rejected
    AND (birthday_year IS NULL OR birthday_month IS NOT NULL)
    AND (birthday_month IS NULL OR birthday_month BETWEEN 1 AND 12)
    AND (birthday_year IS NULL OR birthday_year BETWEEN 1900 AND 2200)
    -- day must exist in the month; 29 February is deliberately legal
    AND (birthday_day IS NULL OR birthday_day BETWEEN 1 AND CASE birthday_month
            WHEN 2 THEN 29
            WHEN 4 THEN 30
            WHEN 6 THEN 30
            WHEN 9 THEN 30
            WHEN 11 THEN 30
            ELSE 31
        END)
);

ALTER TABLE users DROP CONSTRAINT IF EXISTS users_birthday_visibility_ck;
ALTER TABLE users ADD CONSTRAINT users_birthday_visibility_ck
    CHECK (birthday_visibility IN ('private', 'friends', 'public'));

-- ===========================================================================
-- Custom status expiry
-- ===========================================================================
--
-- custom_status_expires_at is advisory: nothing sweeps expired rows. Expiry is
-- applied on read (see internal/users.User.ActiveCustomStatus), because an
-- expired custom status is unobservable until somebody reads the profile, and a
-- background ticker would exist solely to make a row that nobody is looking at
-- match a rule that nobody can perceive. A leftover row is inert data, not stale
-- state. The partial index below keeps an eventual manual cleanup cheap without
-- costing anything on the (overwhelmingly common) no-expiry write path.

CREATE INDEX IF NOT EXISTS idx_users_custom_status_expiry
    ON users (custom_status_expires_at)
    WHERE custom_status_expires_at IS NOT NULL;

-- ===========================================================================
-- Invisible: a separate boolean, NOT a fourth value in users.status
-- ===========================================================================
--
-- Invisible is now a real state (previously the service collapsed it to
-- 'offline' on write, so it did not exist). An invisible user is connected and
-- receives everything while being rendered offline to everyone else -- which is
-- a genuinely different thing from being offline, and the two cannot be merged.
--
-- The obvious encoding, users.status = 'invisible', is the wrong one HERE, and
-- the reason is specific to this codebase rather than aesthetic. users.status is
-- read raw -- without going through internal/users.EffectiveStatus -- by at
-- least four other packages that hand-rolled their own `JOIN users` instead of
-- routing through the users service: guild member listing
-- (internal/guilds/repository.go memberColumns, which also feeds the guild-wide
-- MemberJoined stream event), internal/roles' duplicate of that query,
-- internal/channels' channel-member columns, and internal/push's online test.
-- Adding a fourth string value to that column would ship the literal token
-- "invisible" to every member of every guild the user belongs to. That is the
-- exact failure invisible exists to prevent, and it would be delivered by code
-- this migration cannot see.
--
-- So the encoding is chosen to be safe when read by someone who does not know
-- about it: going invisible sets status = 'offline' AND invisible = TRUE. Every
-- naive raw reader sees 'offline', which is precisely what it should show. The
-- distinct state lives in the boolean, which only internal/users selects, and no
-- information is lost -- "invisible" is fully recovered as (status='offline' AND
-- invisible), and that is what GetStatusPreference reconstructs for the owner's
-- own client.
--
-- Defence in depth, not an excuse: EffectiveStatus also maps a literal
-- 'invisible' preference to 'offline', so even if the token does reach the
-- column it cannot escape through a decorated path.
--
-- There is no CHECK constraint listing the legal status values because the
-- service normalises unknown values to 'online' on both write and read; a
-- constraint would turn a client typo into a 500 rather than a default.

ALTER TABLE users
    ADD COLUMN IF NOT EXISTS invisible BOOLEAN NOT NULL DEFAULT FALSE;

-- ===========================================================================
-- Connected accounts
-- ===========================================================================
--
-- Distinct from users.oauth_provider/oauth_subject, which is the LOGIN identity:
-- exactly one per account, used to authenticate, and never optional to display
-- because it is not displayed at all. A connection is the opposite on every
-- axis -- many per account, purely decorative, and individually hideable.
-- Overloading the login columns to carry a Steam profile would mean a user could
-- lock themselves out by hiding their "connection".
--
-- (provider, external_id) is unique per user so re-linking the same account is
-- idempotent, but it is deliberately NOT globally unique. Connections here are
-- self-asserted (verified defaults FALSE; nothing in this migration performs an
-- OAuth handshake), and a global uniqueness constraint on unverified data lets
-- the first person to claim "github:torvalds" permanently deny it to everyone
-- else. Squatting on a row in your own profile is harmless; squatting on a
-- global namespace is not. If a verified linking flow is added later, it should
-- enforce uniqueness over the rows it verifies (a partial unique index WHERE
-- verified), not over all of them.
--
-- visible is per-connection rather than a single profile-wide toggle because
-- that is how the feature is actually used: show the GitHub, hide the Spotify.

CREATE TABLE IF NOT EXISTS user_connections (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      UUID NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    provider     TEXT NOT NULL,
    external_id  TEXT NOT NULL,
    display_name TEXT NOT NULL DEFAULT '',
    profile_url  TEXT NOT NULL DEFAULT '',
    verified     BOOLEAN NOT NULL DEFAULT FALSE,
    visible      BOOLEAN NOT NULL DEFAULT TRUE,
    created_at   TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    CONSTRAINT user_connections_provider_uniq UNIQUE (user_id, provider, external_id),
    CONSTRAINT user_connections_provider_ck   CHECK (provider <> ''),
    CONSTRAINT user_connections_external_ck   CHECK (external_id <> '')
);

CREATE INDEX IF NOT EXISTS idx_user_connections_user ON user_connections (user_id);
