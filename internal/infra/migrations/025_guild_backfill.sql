-- Backfill the guild layer from the pre-existing flat rooms, then drop what it replaced.
--
-- Split from 024 so the backfill gets its own transaction boundary: each migration
-- file runs in one transaction and is recorded atomically, so a failure here rolls
-- back the data move without undoing the schema.
--
-- Every insert is guarded by ON CONFLICT DO NOTHING, WHERE ... IS NULL, or NOT
-- EXISTS. Steps 3 and 4 read tables that step 5 drops, so they are wrapped in
-- to_regclass guards to stay replayable by hand.

-- 1. One guild per existing channel, soft-deleted ones included, since guild_id
--    becomes NOT NULL. Note the polarity flip: is_public is NOT is_private.
INSERT INTO guilds (name, description, owner_id, region, is_public, created_at, deleted_at, legacy_channel_id)
SELECT c.name, COALESCE(c.description, ''), c.created_by, c.region,
       NOT COALESCE(c.is_private, false), COALESCE(c.created_at, NOW()), c.deleted_at, c.id
FROM channels c
WHERE c.guild_id IS NULL
ON CONFLICT (legacy_channel_id) DO NOTHING;

UPDATE channels c SET guild_id = g.id
FROM guilds g
WHERE g.legacy_channel_id = c.id AND c.guild_id IS NULL;

-- 2. The preserved row becomes the guild's text channel; voice moves to a new row,
--    because a channel is now one thing or the other. This is why active voice
--    calls drop at deploy: the voice channel id is new, so issued voice JWTs no
--    longer match. Voice sessions are in-memory and die with the restart anyway.
INSERT INTO channels (id, guild_id, name, type, created_by, voice_server_id, region, position, created_at)
SELECT gen_random_uuid(), g.id, 'General Voice', 1, g.owner_id, c.voice_server_id, c.region, 1, NOW()
FROM guilds g
JOIN channels c ON c.id = g.legacy_channel_id
WHERE NOT EXISTS (SELECT 1 FROM channels v WHERE v.guild_id = g.id AND v.type = 1);

UPDATE channels SET type = 0, voice_server_id = NULL, position = 0
WHERE id IN (SELECT legacy_channel_id FROM guilds WHERE legacy_channel_id IS NOT NULL);

UPDATE guilds g SET system_channel_id = g.legacy_channel_id WHERE g.system_channel_id IS NULL;

-- 3. memberships -> guild_members. One guild per old room today, so this is 1:1.
DO $$ BEGIN
    IF to_regclass('memberships') IS NOT NULL THEN
        INSERT INTO guild_members (guild_id, user_id, nickname, legacy_role, joined_at)
        SELECT c.guild_id, m.user_id, m.nickname, m.role, COALESCE(m.joined_at, NOW())
        FROM memberships m JOIN channels c ON c.id = m.room_id
        ON CONFLICT (guild_id, user_id) DO NOTHING;
    END IF;
END $$;

-- The owner is always an admin member, even if no membership row existed.
INSERT INTO guild_members (guild_id, user_id, legacy_role)
SELECT g.id, g.owner_id, 'admin'::membership_role FROM guilds g
ON CONFLICT (guild_id, user_id) DO UPDATE SET legacy_role = 'admin'::membership_role;

-- 4. Re-parent moderation and settings onto the guild.
--    room_bans.expires_at/created_at are naive TIMESTAMP; the implicit cast to
--    TIMESTAMPTZ reads them in the server TimeZone, which is what the Go code
--    already assumed, so no value shifts.
DO $$ BEGIN
    IF to_regclass('room_bans') IS NOT NULL THEN
        INSERT INTO guild_bans (guild_id, user_id, banned_by, expires_at, created_at)
        SELECT c.guild_id, b.user_id, b.banned_by, b.expires_at, b.created_at
        FROM room_bans b JOIN channels c ON c.id = b.room_id
        ON CONFLICT (guild_id, user_id) DO NOTHING;
    END IF;

    IF to_regclass('room_mutes') IS NOT NULL THEN
        INSERT INTO guild_voice_mutes (guild_id, user_id, muted_by, created_at)
        SELECT c.guild_id, m.user_id, m.muted_by, m.created_at
        FROM room_mutes m JOIN channels c ON c.id = m.room_id
        ON CONFLICT (guild_id, user_id) DO NOTHING;
    END IF;

    IF to_regclass('room_word_filters') IS NOT NULL THEN
        INSERT INTO guild_word_filters (guild_id, word)
        SELECT c.guild_id, f.word
        FROM room_word_filters f JOIN channels c ON c.id = f.room_id
        ON CONFLICT (guild_id, word) DO NOTHING;
    END IF;

    -- room_settings is NOT the same shape: who_can_post is deliberately dropped,
    -- so the column list must be explicit or the settings would be lost silently.
    IF to_regclass('room_settings') IS NOT NULL THEN
        INSERT INTO guild_settings (guild_id, who_can_invite, require_approval, member_cap,
                                    retention_days, link_previews_enabled, gifs_enabled,
                                    stickers_enabled, updated_at)
        SELECT c.guild_id, s.who_can_invite, s.require_approval, s.member_cap, s.retention_days,
               s.link_previews_enabled, s.gifs_enabled, s.stickers_enabled, s.updated_at
        FROM room_settings s JOIN channels c ON c.id = s.room_id
        ON CONFLICT (guild_id) DO NOTHING;
    END IF;
END $$;

-- Recompute rather than trust the 024 trigger: inserts above may bypass it on a
-- hand-replayed run, and a wrong member_count silently misorders discovery.
UPDATE guilds g SET member_count = (SELECT count(*) FROM guild_members m WHERE m.guild_id = g.id);

-- 5. Seal. Every channel now belongs to a guild.
ALTER TABLE channels ALTER COLUMN guild_id SET NOT NULL;

DROP TABLE IF EXISTS memberships, room_bans, room_mutes, room_settings, room_word_filters;

-- Created by 013 and provably never read or written by any Go code.
DROP TABLE IF EXISTS user_roles, roles, room_categories;
