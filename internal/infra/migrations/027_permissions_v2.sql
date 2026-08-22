-- Replace the three-value role enum with a real permission system.
--
-- Authorization was previously a rank ladder over guild_members.legacy_role
-- ('member' < 'moderator' < 'admin'), which cannot express per-channel access,
-- custom roles, or anything between "can post" and "can do everything".
--
-- Permissions are a 63-bit field. Bit 63 (the sign bit) is permanently reserved:
-- Go int64 and Postgres BIGINT are both signed, so setting it makes the value
-- negative and breaks `permissions > 0` filters and ORDER BY.

CREATE TABLE IF NOT EXISTS guild_roles (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    guild_id    UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    name        VARCHAR(100) NOT NULL,
    color       INTEGER NOT NULL DEFAULT 0,     -- 0xRRGGBB, 0 = inherit
    position    INTEGER NOT NULL,               -- 0 = @everyone, higher = stronger
    permissions BIGINT  NOT NULL DEFAULT 0,
    hoist       BOOLEAN NOT NULL DEFAULT false,
    mentionable BOOLEAN NOT NULL DEFAULT false,
    managed     BOOLEAN NOT NULL DEFAULT false, -- system-owned, not user-editable
    is_default  BOOLEAN NOT NULL DEFAULT false, -- the @everyone role
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT guild_roles_position_nonneg CHECK (position >= 0),
    CONSTRAINT guild_roles_default_at_zero CHECK (NOT is_default OR position = 0),
    -- No position ties, so hierarchy comparisons are total and need no tiebreak.
    -- DEFERRABLE (which a UNIQUE *index* cannot be) so a reorder can rewrite the
    -- whole ordering in one transaction without a scratch offset.
    CONSTRAINT guild_roles_position_uniq UNIQUE (guild_id, position) DEFERRABLE INITIALLY IMMEDIATE,
    -- Lets role_members carry a guild_id that is verified rather than trusted.
    CONSTRAINT guild_roles_id_guild_uniq UNIQUE (id, guild_id)
);

-- Exactly one @everyone per guild. Partial, so this one must stay an index.
CREATE UNIQUE INDEX IF NOT EXISTS guild_roles_one_default ON guild_roles(guild_id) WHERE is_default;
CREATE INDEX IF NOT EXISTS guild_roles_guild ON guild_roles(guild_id, position DESC);

CREATE TABLE IF NOT EXISTS role_members (
    role_id  UUID NOT NULL,
    guild_id UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    user_id  UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    added_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    added_by UUID REFERENCES users(id),
    PRIMARY KEY (role_id, user_id),
    -- guild_id is denormalized so the hot lookup (guild_id, user_id) is one index
    -- probe with no join. The composite foreign key makes a mismatched guild_id a
    -- constraint violation rather than a silent grant in the wrong guild.
    CONSTRAINT role_members_role_guild_fk
        FOREIGN KEY (role_id, guild_id) REFERENCES guild_roles(id, guild_id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS role_members_lookup ON role_members(guild_id, user_id);

CREATE TABLE IF NOT EXISTS channel_overwrites (
    channel_id  UUID NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    target_id   UUID NOT NULL,                  -- guild_roles.id or users.id
    target_type TEXT NOT NULL CHECK (target_type IN ('role', 'member')),
    allow       BIGINT NOT NULL DEFAULT 0,
    deny        BIGINT NOT NULL DEFAULT 0,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (channel_id, target_id, target_type),
    -- Enforced in SQL so the resolver never has to define what an overlapping bit
    -- means. Allowing overlap with "deny wins" would be a silent contradiction the
    -- operator cannot see.
    CONSTRAINT channel_overwrites_disjoint CHECK (allow & deny = 0)
);
CREATE INDEX IF NOT EXISTS channel_overwrites_channel ON channel_overwrites(channel_id);

-- Superseded by channel_overwrites. Migration 024 renamed this from
-- room_permission_overwrites; it was created by 013 and never read by any Go code,
-- so dropping it loses nothing.
DROP TABLE IF EXISTS channel_permission_overwrites;
