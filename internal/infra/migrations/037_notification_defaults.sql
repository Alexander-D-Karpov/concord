-- Storage for the notification-level precedence chain:
--   channel override -> guild override -> user default -> guild default.
--
-- Three of the four layers already have a home. notification_overrides (013)
-- holds a row per (user, scope); 024 added guild_id to it for the guild layer;
-- the row with every scope column NULL *is* the per-user default. Only the guild
-- default was missing, and the unique index that keys the table was never
-- extended to cover guild_id -- both are fixed here.

-- 1. The guild default.
--
-- This lives on guild_settings, not on channels: it is the "this server is busy,
-- default people to mentions-only" knob an owner sets once. 'nothing' is
-- deliberately not an allowed value -- a guild must not be able to silence its
-- members by default; that is a per-user decision.
--
-- No backfill: every existing guild keeps 'all', so behaviour is unchanged until
-- an operator opts in.
ALTER TABLE guild_settings ADD COLUMN IF NOT EXISTS default_notification_level TEXT
    NOT NULL DEFAULT 'all' CHECK (default_notification_level IN ('all', 'mentions'));

-- 2. Repair the notification_overrides unique key.
--
-- 013 created idx_notification_overrides_user_target over
--   (user_id, COALESCE(room_id, nil), COALESCE(channel_id, nil))
-- and 024 then added guild_id WITHOUT touching the index. That combination is a
-- live data-loss bug the moment guild-scoped overrides are written: a user's
-- override for guild A and their override for guild B both have room_id and
-- channel_id NULL, so they collide on the same index key and the second one
-- overwrites the first -- or, worse, silently overwrites the user's *global*
-- default, which has the identical key.
--
-- Adding guild_id to the key separates all three layers. The ON CONFLICT target
-- in internal/features/repository.go must list the same four expressions in the
-- same order, or the upsert stops matching this index and fails.
DROP INDEX IF EXISTS idx_notification_overrides_user_target;
CREATE UNIQUE INDEX IF NOT EXISTS idx_notification_overrides_user_target
    ON notification_overrides (
        user_id,
        COALESCE(guild_id, '00000000-0000-0000-0000-000000000000'::uuid),
        COALESCE(room_id, '00000000-0000-0000-0000-000000000000'::uuid),
        COALESCE(channel_id, '00000000-0000-0000-0000-000000000000'::uuid)
    );

-- 3. Backfill the two nullable columns the resolver reads.
--
-- override_level and suppress_everyone are nullable with defaults (013), so rows
-- written before those defaults applied can hold NULL. The Go resolver treats a
-- NULL level as "unset" and a NULL suppress as false, so this is belt-and-braces
-- rather than load-bearing -- but it lets the read path use plain scans for
-- suppress_everyone instead of a pointer.
UPDATE notification_overrides SET override_level = 'default' WHERE override_level IS NULL;
UPDATE notification_overrides SET suppress_everyone = false WHERE suppress_everyone IS NULL;
ALTER TABLE notification_overrides ALTER COLUMN suppress_everyone SET DEFAULT false;
ALTER TABLE notification_overrides ALTER COLUMN suppress_everyone SET NOT NULL;

-- NOTE: no CHECK constraining "at most one scope column set". Legacy rows may
-- have both room_id and channel_id populated (features.SetNotificationOverride
-- accepted both), and a NOT VALID check would still block the upsert path that
-- rewrites those rows. The resolver's joins pin the other scope columns to NULL,
-- so an ambiguous legacy row simply matches no layer and is ignored.
