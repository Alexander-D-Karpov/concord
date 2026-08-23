-- Close the sticker loop: guild ownership, upload metadata, and a place to put a
-- sticker on a message.
--
-- Until now stickers were a read-only dead end. 013 created sticker_packs,
-- stickers and user_sticker_packs, but nothing could create a pack, upload a
-- sticker, or send one -- neither `messages` nor `dm_messages` had anywhere to
-- record which sticker a message carries. This migration supplies the missing
-- half.
--
-- Locking: applyMigration wraps this file in a single transaction, so
-- CREATE INDEX CONCURRENTLY is unavailable. Every index below takes a SHARE lock
-- on its table, and every ADD COLUMN a brief ACCESS EXCLUSIVE one, for the
-- duration of the migration. All the defaults are constant and non-volatile, so
-- no table is rewritten. On a self-hosted instance this is acceptable.
--
-- Existing rows: sticker_packs.guild_id defaults to NULL, which keeps every
-- pack created before this migration user-owned and keeps today's
-- user_sticker_packs semantics working unchanged.

-- ===================== PACK OWNERSHIP =====================

-- NULL guild_id means a user-owned pack (creator_id is the owner). A non-NULL
-- guild_id means the pack belongs to a guild and is managed under
-- MANAGE_EXPRESSIONS. The guilds table exists as of 024, so unlike the original
-- plan -- written before guilds landed -- this is a real foreign key from the
-- start rather than a bare UUID column to be constrained later.
ALTER TABLE sticker_packs ADD COLUMN IF NOT EXISTS guild_id UUID REFERENCES guilds(id) ON DELETE CASCADE;

-- Required, not optional. ON DELETE CASCADE seq-scans the referencing table on
-- every guild delete unless the referencing column is indexed.
CREATE INDEX IF NOT EXISTS idx_sticker_packs_guild ON sticker_packs(guild_id) WHERE guild_id IS NOT NULL;

-- One pack name per guild, case-insensitively. Partial so the unlimited
-- user-owned namespace (guild_id IS NULL) is untouched: two users may each own a
-- pack called "reactions".
CREATE UNIQUE INDEX IF NOT EXISTS idx_sticker_packs_guild_name
    ON sticker_packs(guild_id, lower(name)) WHERE guild_id IS NOT NULL;

ALTER TABLE sticker_packs ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

-- ===================== STICKER UPLOAD METADATA =====================

ALTER TABLE stickers ADD COLUMN IF NOT EXISTS content_type TEXT    NOT NULL DEFAULT 'image/png';
ALTER TABLE stickers ADD COLUMN IF NOT EXISTS available    BOOLEAN NOT NULL DEFAULT true;

-- The storage-relative path of the blob, so deleting a sticker can also delete
-- the file. file_url is a public URL and is not reversible into a path once
-- STORAGE_URL changes.
ALTER TABLE stickers ADD COLUMN IF NOT EXISTS file_path TEXT NOT NULL DEFAULT '';

-- format_type (013) predates content_type and is redundant with it, but it is on
-- the wire in commonv1.Sticker, so it stays. Redundant columns drift, so the two
-- are pinned to each other here rather than left to agree by convention.
--
-- The mapping is Concord's own, not Discord's: 1 = image/png, 2 = image/webp,
-- 3 = image/gif. It is mirrored by stickers.FormatForContentType in
-- internal/messaging/stickers; changing one without the other makes every upload
-- fail this constraint.
--
-- Postgres has no IF NOT EXISTS for CHECK constraints, so the ADDs are guarded
-- explicitly. NOT VALID skips the full-table scan and leaves any pre-existing
-- bad row in place; new and updated rows are checked from here on.
DO $$ BEGIN
    ALTER TABLE stickers ADD CONSTRAINT stickers_format_content_sync
        CHECK ((format_type = 1 AND content_type = 'image/png')
            OR (format_type = 2 AND content_type = 'image/webp')
            OR (format_type = 3 AND content_type = 'image/gif')) NOT VALID;
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

-- stickers.name is VARCHAR(64) (013), so {2,64} is exactly the column width. The
-- character class is the same one custom emoji names use, which is what lets a
-- client offer one autocomplete over both.
DO $$ BEGIN
    ALTER TABLE stickers ADD CONSTRAINT stickers_name_chk
        CHECK (name ~ '^[a-zA-Z0-9_]{2,64}$') NOT VALID;
EXCEPTION WHEN duplicate_object THEN NULL;
END $$;

-- Names are the addressing scheme inside a pack, so they must be unique there.
CREATE UNIQUE INDEX IF NOT EXISTS idx_stickers_pack_name ON stickers(pack_id, lower(name));

-- ===================== SENDING A STICKER =====================

-- One sticker per message. A message_stickers join table was rejected: a single
-- nullable FK avoids an extra batch load in every message read path, and no
-- product requirement asks for more than one.
ALTER TABLE messages    ADD COLUMN IF NOT EXISTS sticker_id UUID REFERENCES stickers(id) ON DELETE SET NULL;
ALTER TABLE dm_messages ADD COLUMN IF NOT EXISTS sticker_id UUID REFERENCES stickers(id) ON DELETE SET NULL;

-- Required, not optional, for the same reason as idx_sticker_packs_guild:
-- ON DELETE SET NULL seq-scans the referencing table on every sticker delete
-- unless the referencing column is indexed. `messages` is the largest table in
-- the schema.
CREATE INDEX IF NOT EXISTS idx_messages_sticker    ON messages(sticker_id)    WHERE sticker_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_dm_messages_sticker ON dm_messages(sticker_id) WHERE sticker_id IS NOT NULL;

COMMENT ON COLUMN sticker_packs.guild_id IS
    'Owning guild, or NULL for a user-owned pack. Guild packs are managed under MANAGE_EXPRESSIONS.';
COMMENT ON COLUMN stickers.format_type IS
    '1=image/png, 2=image/webp, 3=image/gif. Pinned to content_type by stickers_format_content_sync.';
