-- Make the link-preview tables from 013 actually usable.
--
-- 013 created link_preview_cache and message_link_previews and nothing ever wrote
-- to them: the only statement in the codebase that touched either was
-- `UPDATE message_link_previews SET suppressed = true`, which could never match a
-- row. This migration adds the three columns the writer needs, so previews can be
-- fetched asynchronously after a send and re-used across messages.
--
-- Runs inside a transaction (applyMigration wraps every file in one), so
-- CREATE INDEX CONCURRENTLY is unavailable. The single index build below takes a
-- SHARE lock on link_preview_cache for its duration, and the ADD COLUMNs take a
-- brief ACCESS EXCLUSIVE lock. All defaults are constant and non-volatile except
-- expires_at, so only that one rewrites the table -- and both tables are
-- guaranteed empty on every existing instance, because nothing has ever inserted
-- into them.

-- status/error give the fetcher a negative cache. Without them a URL that 404s or
-- times out is refetched by every message that mentions it, which is exactly the
-- amplification an unfurler must not have.
ALTER TABLE link_preview_cache ADD COLUMN IF NOT EXISTS status TEXT NOT NULL DEFAULT 'ok'
    CHECK (status IN ('ok', 'failed'));
ALTER TABLE link_preview_cache ADD COLUMN IF NOT EXISTS error TEXT NOT NULL DEFAULT '';

-- Rows are refreshed rather than deleted, so this is a freshness stamp, not a TTL
-- that something has to sweep. The index supports an eventual reaper without
-- forcing one to exist now.
ALTER TABLE link_preview_cache ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ NOT NULL
    DEFAULT NOW() + INTERVAL '24 hours';
CREATE INDEX IF NOT EXISTS idx_link_preview_cache_expires ON link_preview_cache(expires_at);

-- message_id is polymorphic: it is either messages.id or dm_messages.id, which is
-- why the table has no foreign key on it. scope disambiguates, so a room message
-- and a DM message that happen to share a snowflake cannot collide.
--
-- 'room' is the default because it is the only scope written today; the DM sender
-- adopts this table separately.
ALTER TABLE message_link_previews ADD COLUMN IF NOT EXISTS scope TEXT NOT NULL DEFAULT 'room'
    CHECK (scope IN ('room', 'dm'));

-- No index is added on message_link_previews(message_id): the primary key is
-- already (message_id, url_hash), and the read path's `message_id = ANY($1)`
-- is a prefix scan of that btree.
