-- Introduce a real server container above channels.
--
-- Until now a `room` was simultaneously the community, the text channel, and the
-- voice channel, with no parent entity. This migration adds `guilds` and turns
-- `rooms` into `channels` beneath them.
--
-- The rename is deliberately in place rather than a copy into fresh rows. Row IDs
-- are load-bearing well beyond this schema: messages.room_id, room_read_status
-- (the pagination key), the voice JWT room_id claim, voiceassign's in-memory
-- roomPort/roomServer maps, the Redis key voice:crypto:<room>, and Hub
-- subscriptions are all keyed by that UUID. A rename is metadata-only and foreign
-- keys follow the table OID, so no child table is touched; copying rows would
-- rewrite ten tables and invalidate every issued token.
--
-- Child columns keep the name `room_id`. They cannot become `channel_id` because
-- seven tables already use `channel_id` to mean *DM* channel. Renaming both is a
-- large mechanical change the compiler cannot verify, and is deliberately not part
-- of this migration.
--
-- Categories are modelled as channels (type 4) rather than a separate table, so
-- permission overwrites in T2 have one target table and one inheritance path.

CREATE TABLE IF NOT EXISTS guilds (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name              TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    description       TEXT NOT NULL DEFAULT '',
    icon_url          TEXT,
    banner_url        TEXT,
    splash_url        TEXT,
    owner_id          UUID NOT NULL REFERENCES users(id),
    region            TEXT,
    is_public         BOOLEAN NOT NULL DEFAULT false,
    vanity_url        TEXT UNIQUE,
    discovery_summary TEXT NOT NULL DEFAULT '',
    discovery_tags    TEXT[] NOT NULL DEFAULT '{}',
    member_count      INTEGER NOT NULL DEFAULT 0,   -- denormalized, trigger-maintained
    system_channel_id UUID,
    rules_channel_id  UUID,
    afk_channel_id    UUID,
    afk_timeout_secs  INTEGER NOT NULL DEFAULT 300,
    legacy_channel_id UUID UNIQUE,                  -- provenance + backfill idempotency key
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at        TIMESTAMPTZ,
    -- 4-32 characters. Must not be looser than guild_invites.code's own CHECK: a
    -- vanity is mirrored into guild_invites as a row whose code IS the vanity
    -- string, so a shorter vanity would pass here and fail the mirror insert.
    CONSTRAINT guilds_vanity_fmt CHECK (vanity_url IS NULL OR vanity_url ~ '^[a-z0-9][a-z0-9-]{3,31}$')
);

CREATE INDEX IF NOT EXISTS idx_guilds_owner  ON guilds(owner_id);
CREATE INDEX IF NOT EXISTS idx_guilds_public ON guilds(member_count DESC) WHERE deleted_at IS NULL AND is_public;
CREATE INDEX IF NOT EXISTS idx_guilds_tags   ON guilds USING GIN(discovery_tags);

ALTER TABLE rooms RENAME TO channels;
ALTER INDEX IF EXISTS idx_rooms_created_by   RENAME TO idx_channels_created_by;
ALTER INDEX IF EXISTS idx_rooms_voice_server RENAME TO idx_channels_voice_server;
ALTER INDEX IF EXISTS idx_rooms_created_at   RENAME TO idx_channels_created_at;

ALTER TABLE channels DROP COLUMN IF EXISTS category_id;   -- orphaned by 013, never read
ALTER TABLE channels ADD COLUMN IF NOT EXISTS guild_id    UUID REFERENCES guilds(id) ON DELETE CASCADE;
ALTER TABLE channels ADD COLUMN IF NOT EXISTS type        SMALLINT NOT NULL DEFAULT 0;
ALTER TABLE channels ADD COLUMN IF NOT EXISTS topic       TEXT NOT NULL DEFAULT '';
ALTER TABLE channels ADD COLUMN IF NOT EXISTS nsfw        BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE channels ADD COLUMN IF NOT EXISTS user_limit  INTEGER NOT NULL DEFAULT 0;     -- voice only
ALTER TABLE channels ADD COLUMN IF NOT EXISTS bitrate     INTEGER NOT NULL DEFAULT 64000; -- voice only
ALTER TABLE channels ADD COLUMN IF NOT EXISTS parent_id   UUID;

-- parent_type is a plain column rather than GENERATED: Postgres rejects a foreign
-- key whose referencing column is generated when the action is ON DELETE SET NULL.
-- The CHECK pins it to the value a generated column would have.
--
-- IS NOT DISTINCT FROM is required. The naive form
--   (parent_id IS NULL AND parent_type IS NULL) OR (parent_id IS NOT NULL AND parent_type = 4)
-- evaluates to NULL, not false, for parent_id set with parent_type NULL, and a NULL
-- CHECK passes -- letting a row escape the foreign key entirely under MATCH SIMPLE.
ALTER TABLE channels ADD COLUMN IF NOT EXISTS parent_type SMALLINT;
ALTER TABLE channels ADD CONSTRAINT channels_parent_type_sync
    CHECK (parent_type IS NOT DISTINCT FROM (CASE WHEN parent_id IS NULL THEN NULL ELSE 4 END)::smallint);

-- position and archived already exist from 013 and become live here.
ALTER TABLE channels ADD CONSTRAINT channels_type_valid    CHECK (type IN (0,1,2,3,4,5));
ALTER TABLE channels ADD CONSTRAINT channels_no_nested_cat CHECK (type <> 4 OR parent_id IS NULL);
ALTER TABLE channels ADD CONSTRAINT channels_id_type_uniq  UNIQUE (id, type);
ALTER TABLE channels ADD CONSTRAINT channels_parent_is_category
    FOREIGN KEY (parent_id, parent_type) REFERENCES channels(id, type) ON DELETE SET NULL;

CREATE INDEX IF NOT EXISTS idx_channels_guild ON channels(guild_id, position, id) WHERE deleted_at IS NULL;

CREATE TABLE IF NOT EXISTS guild_members (
    guild_id      UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    user_id       UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    nickname      TEXT,
    avatar_url    TEXT,                                      -- per-guild avatar
    legacy_role   membership_role NOT NULL DEFAULT 'member', -- removed by T2; named to stay greppable
    joined_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    timeout_until TIMESTAMPTZ,                               -- replaces the dead memberships.banned_until
    PRIMARY KEY (guild_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_guild_members_user ON guild_members(user_id);
CREATE INDEX IF NOT EXISTS idx_guild_members_role ON guild_members(guild_id, legacy_role);

ALTER TABLE guilds ADD CONSTRAINT guilds_system_channel_fk
    FOREIGN KEY (system_channel_id) REFERENCES channels(id) ON DELETE SET NULL;
ALTER TABLE guilds ADD CONSTRAINT guilds_rules_channel_fk
    FOREIGN KEY (rules_channel_id) REFERENCES channels(id) ON DELETE SET NULL;
ALTER TABLE guilds ADD CONSTRAINT guilds_afk_channel_fk
    FOREIGN KEY (afk_channel_id) REFERENCES channels(id) ON DELETE SET NULL;

CREATE TABLE IF NOT EXISTS guild_bans (
    guild_id   UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users(id)  ON DELETE CASCADE,
    banned_by  UUID NOT NULL REFERENCES users(id)  ON DELETE CASCADE,
    reason     TEXT NOT NULL DEFAULT '',
    expires_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (guild_id, user_id)
);
CREATE INDEX IF NOT EXISTS idx_guild_bans_expires ON guild_bans(expires_at) WHERE expires_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS guild_voice_mutes (
    guild_id   UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    user_id    UUID NOT NULL REFERENCES users(id)  ON DELETE CASCADE,
    muted_by   UUID NOT NULL REFERENCES users(id)  ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (guild_id, user_id)
);

-- who_can_post is deliberately absent: T2 expresses it as a SEND_MESSAGES overwrite.
-- slow_mode_interval stays on channels, where it is a per-channel concern.
CREATE TABLE IF NOT EXISTS guild_settings (
    guild_id              UUID PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,
    who_can_invite        TEXT NOT NULL DEFAULT 'member',
    require_approval      BOOLEAN NOT NULL DEFAULT false,
    member_cap            INTEGER NOT NULL DEFAULT 0,
    retention_days        INTEGER NOT NULL DEFAULT 0,
    link_previews_enabled BOOLEAN NOT NULL DEFAULT true,
    gifs_enabled          BOOLEAN NOT NULL DEFAULT true,
    stickers_enabled      BOOLEAN NOT NULL DEFAULT true,
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS guild_word_filters (
    guild_id UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    word     TEXT NOT NULL,
    PRIMARY KEY (guild_id, word)
);

-- Orphaned by 013 and never read by Go; renamed now so T2 inherits the right shape.
ALTER TABLE room_permission_overwrites RENAME TO channel_permission_overwrites;
ALTER TABLE channel_permission_overwrites RENAME COLUMN room_id TO channel_id;

-- notification_overrides.room_id still means channel; guild_id is the new
-- server-wide scope.
ALTER TABLE notification_overrides ADD COLUMN IF NOT EXISTS guild_id UUID REFERENCES guilds(id) ON DELETE CASCADE;

-- member_count is referenced by idx_guilds_public. Without this trigger the column
-- silently rots and discovery ordering is wrong.
CREATE OR REPLACE FUNCTION guild_member_count_sync() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        UPDATE guilds SET member_count = member_count + 1 WHERE id = NEW.guild_id;
    ELSE
        UPDATE guilds SET member_count = GREATEST(member_count - 1, 0) WHERE id = OLD.guild_id;
    END IF;
    RETURN NULL;
END $$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guild_member_count ON guild_members;
CREATE TRIGGER trg_guild_member_count AFTER INSERT OR DELETE ON guild_members
    FOR EACH ROW EXECUTE FUNCTION guild_member_count_sync();

-- The read seam. `memberships` is dropped by 025, but rewriting its 22 query sites
-- twice -- once here, again when T2 introduces permissions -- is avoidable: every
-- membership read routes through this view instead. T2 rewrites the view body to
-- subtract VIEW_CHANNEL denials, and no call site changes again.
--
-- It is a join view and deliberately not auto-updatable, so a stray write fails
-- loudly rather than silently missing guild_members.
CREATE OR REPLACE VIEW channel_members AS
SELECT c.id AS room_id, c.guild_id, gm.user_id, gm.legacy_role AS role,
       gm.nickname, gm.avatar_url, gm.joined_at
FROM channels c
JOIN guild_members gm ON gm.guild_id = c.guild_id
WHERE c.deleted_at IS NULL;
