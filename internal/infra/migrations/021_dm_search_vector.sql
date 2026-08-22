-- Bring DM search to parity with room search.
--
-- dm_messages had no usable full-text path: MessageRepository.Search used
-- `content ILIKE '%...%'`, a sequential scan. The GIN index added by 012
-- (idx_dm_messages_fts) is an *expression* index on to_tsvector('simple', content),
-- so only a query repeating that exact expression could use it -- the ILIKE query
-- could not. It is superseded here.
--
-- A GENERATED ... STORED column backfills itself during the ALTER, so no separate
-- UPDATE is needed. This is not free: the ALTER rewrites dm_messages under ACCESS
-- EXCLUSIVE, the same cost a backfill would pay, just as a single statement. The
-- two-argument to_tsvector(regconfig, text) is IMMUTABLE, which is what makes it
-- legal in a generation expression; the one-argument form is not.
--
-- Note the deliberate asymmetry with `messages`, which keeps the trigger-maintained
-- search_vector from 013. Converting it would need DROP COLUMN + ADD COLUMN -- a full
-- rewrite of the largest table -- for no functional gain.
--
-- Text config stays 'simple' to match `messages` and to avoid mangling non-English
-- content with English stemming.

DROP INDEX IF EXISTS idx_dm_messages_fts;
DROP INDEX IF EXISTS idx_dm_messages_content_search;

ALTER TABLE dm_messages ADD COLUMN IF NOT EXISTS search_vector tsvector
    GENERATED ALWAYS AS (to_tsvector('simple', COALESCE(content, ''))) STORED;

CREATE INDEX IF NOT EXISTS idx_dm_messages_search_vector
    ON dm_messages USING GIN(search_vector) WHERE deleted_at IS NULL;
