-- Guild-scoped custom emoji, plus the registry that makes a reaction string
-- mean something.
--
-- Before this migration message_reactions.emoji (002) and
-- dm_message_reactions.emoji (008) were bare TEXT columns written straight from
-- the request with no validation of any kind, and no emoji table existed
-- anywhere. A "reaction" could be an essay.
--
-- Locking: this file runs inside a single transaction. Both tables are new and
-- empty, so every lock taken here is on an object no other session can see yet.
--
-- Existing data: rows already in message_reactions / dm_message_reactions may
-- hold arbitrary text. They are deliberately NOT deleted -- that is destructive
-- and it is user data. Validation (internal/messaging/emoji.Validate) applies to
-- new reactions only.

CREATE TABLE IF NOT EXISTS custom_emojis (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),

    -- Owning guild, or NULL for an instance-wide emoji creatable only by an
    -- instance admin. The guilds table exists as of 024, so this is a real
    -- foreign key rather than the bare UUID the pre-guild plan called for.
    guild_id     UUID REFERENCES guilds(id) ON DELETE CASCADE,

    -- The name as it appears between colons in message content. The character
    -- class deliberately excludes ':' and '@': ':' would make the delimiter
    -- ambiguous, and '@' would let an emoji name forge a mention when the
    -- resolved <:name:uuid> form is re-scanned by the mention parser.
    name         VARCHAR(32) NOT NULL CHECK (name ~ '^[a-zA-Z0-9_]{2,32}$'),

    file_url     TEXT NOT NULL,
    -- Storage-relative path, so deleting the row can also delete the blob.
    file_path    TEXT NOT NULL DEFAULT '',
    content_type TEXT NOT NULL,
    animated     BOOLEAN NOT NULL DEFAULT false,
    creator_id   UUID NOT NULL REFERENCES users(id),
    available    BOOLEAN NOT NULL DEFAULT true,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- One name per guild, case-insensitively, with instance-wide emoji sharing a
-- single namespace. COALESCE to the nil UUID rather than a partial index,
-- because NULLs are distinct in a unique index and two instance-wide emoji
-- called "tada" would both be accepted.
CREATE UNIQUE INDEX IF NOT EXISTS idx_custom_emojis_guild_name
    ON custom_emojis(COALESCE(guild_id, '00000000-0000-0000-0000-000000000000'::uuid), lower(name));

-- Listing a guild's palette is the hot read; it also serves the ON DELETE
-- CASCADE from guilds.
CREATE INDEX IF NOT EXISTS idx_custom_emojis_guild ON custom_emojis(guild_id, name);

-- Which emoji a message uses. Written at send time, when :name: is resolved to
-- <:name:uuid>, so a later rename or delete cannot silently change what a
-- historical message referred to.
--
-- message_id is polymorphic (messages.id or dm_messages.id) and therefore has no
-- foreign key; scope disambiguates, exactly as message_link_previews.scope does.
CREATE TABLE IF NOT EXISTS message_custom_emojis (
    message_id BIGINT NOT NULL,
    scope      TEXT   NOT NULL CHECK (scope IN ('room','dm')),
    emoji_id   UUID   NOT NULL REFERENCES custom_emojis(id) ON DELETE CASCADE,
    PRIMARY KEY (message_id, scope, emoji_id)
);

-- emoji_id is not the primary key's leading column, so the CASCADE above would
-- seq-scan this table on every emoji delete without its own index.
CREATE INDEX IF NOT EXISTS idx_message_custom_emojis_emoji ON message_custom_emojis(emoji_id);

COMMENT ON TABLE custom_emojis IS
    'Guild-scoped (or instance-wide, guild_id NULL) custom emoji. Managed under MANAGE_EXPRESSIONS; used cross-guild under USE_EXTERNAL_EMOJI.';
COMMENT ON COLUMN custom_emojis.name IS
    'Bare name, no colons. Referenced in content as :name: and stored resolved as <:name:uuid>.';
