-- Replace user-addressed room invites with code-first guild invites.
--
-- The old room_invites model had no codes, no expiry, and no use limits: an invite
-- was a row naming a specific user. One table serves both flows here, with a
-- nullable target_user_id, so the existing invite inbox survives while open link
-- invites become possible.
--
-- Two tables were rejected: AcceptInvite would need two lookups and two separate
-- race analyses. With one table, claiming is a single conditional UPDATE.

CREATE TABLE IF NOT EXISTS guild_invites (
    code           TEXT PRIMARY KEY CHECK (code ~ '^[A-Za-z0-9_-]{4,32}$'),
    guild_id       UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    channel_id     UUID REFERENCES channels(id) ON DELETE SET NULL,  -- landing channel
    inviter_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    target_user_id UUID REFERENCES users(id) ON DELETE CASCADE,      -- NULL = open link invite
    max_uses       INTEGER NOT NULL DEFAULT 0 CHECK (max_uses >= 0), -- 0 = unlimited
    uses           INTEGER NOT NULL DEFAULT 0 CHECK (uses >= 0),
    expires_at     TIMESTAMPTZ,                                      -- NULL = never
    is_vanity      BOOLEAN NOT NULL DEFAULT false,
    revoked_at     TIMESTAMPTZ,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_guild_invites_guild  ON guild_invites(guild_id) WHERE revoked_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_guild_invites_expiry ON guild_invites(expires_at) WHERE expires_at IS NOT NULL;

-- A guild has at most one vanity invite, and at most one live invite addressed to
-- any given user.
CREATE UNIQUE INDEX IF NOT EXISTS idx_guild_invites_vanity ON guild_invites(guild_id) WHERE is_vanity;
CREATE UNIQUE INDEX IF NOT EXISTS idx_guild_invites_target ON guild_invites(guild_id, target_user_id)
    WHERE target_user_id IS NOT NULL AND revoked_at IS NULL;

-- Carry over the existing invite inbox. Terminal states collapse into uses and
-- revoked_at; the audit log is the surviving history of who invited whom when.
DO $$ BEGIN
    IF to_regclass('room_invites') IS NOT NULL THEN
        INSERT INTO guild_invites (code, guild_id, inviter_id, target_user_id, max_uses, uses, revoked_at, created_at)
        SELECT translate(encode(gen_random_bytes(6), 'base64'), '+/=', '-_x'),
               c.guild_id, ri.invited_by, ri.invited_user_id, 1,
               CASE WHEN ri.status = 'accepted' THEN 1 ELSE 0 END,
               CASE WHEN ri.status = 'rejected' THEN ri.updated_at END,
               ri.created_at
        FROM room_invites ri JOIN channels c ON c.id = ri.room_id
        WHERE NOT EXISTS (
            SELECT 1 FROM guild_invites gi
            WHERE gi.guild_id = c.guild_id AND gi.target_user_id = ri.invited_user_id
        );
    END IF;
END $$;

DROP TABLE IF EXISTS room_invites;
