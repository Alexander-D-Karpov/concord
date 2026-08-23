-- Member onboarding: welcome flows, auto-roles, member screening, reaction roles.
--
-- ===========================================================================
-- Why require_approval is dropped rather than implemented
-- ===========================================================================
--
-- guild_settings.require_approval has existed since the room era, has always
-- been documented as "advisory", and is read by exactly nothing: the join path
-- (guilds.Service.AddMember) checks bans and the member cap and nothing else.
-- A setting an operator can switch on that changes no behaviour is worse than a
-- missing feature -- it is a promise the server does not keep.
--
-- The two honest options were to enforce it or to remove it. Enforcing it means
-- a join-request queue: a pending_joins table, approve/deny RPCs, a moderation
-- inbox, and a change to every join path including invites. That is a second
-- answer to a question this migration already answers -- "let people in, but
-- keep them from participating until a human is satisfied" is exactly what
-- member screening below does, and screening composes with the permission
-- system instead of bolting a parallel gate beside it. Two mechanisms for one
-- intent give two answers to one question (see the note on
-- guilds.Service.UpdateGuildSettings, which drops who_can_invite for the same
-- reason), so the column goes.
--
-- The proto field number (guilds.v1.GuildSettings field 2) is reserved rather
-- than reused, so an old client sending it is ignored instead of silently
-- setting something else.
ALTER TABLE guild_settings DROP COLUMN IF EXISTS require_approval;

-- ===========================================================================
-- Onboarding configuration
-- ===========================================================================
--
-- One row per configured guild; a guild with no row uses the defaults in
-- guilds.defaultOnboarding(), so the common case costs no write.
--
-- configured_by is the load-bearing column. Auto-role and screening grants
-- happen with no authenticated caller -- a join is triggered by an invite, a
-- screening acceptance by the joiner themselves -- so the authority for the
-- grant has to come from somewhere, and the only defensible source is the
-- administrator who configured it. Every grant re-derives that administrator's
-- CURRENT permissions and rank before handing the role out (see
-- roles.Service.AuthorizeRoleGrant), which is why the column is ON DELETE SET
-- NULL rather than CASCADE: losing the configurer must disable the grant, not
-- silently delete the configuration and hide why it stopped working. A NULL
-- configured_by fails every grant closed.
CREATE TABLE IF NOT EXISTS guild_onboarding (
    guild_id           UUID PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,

    welcome_enabled    BOOLEAN NOT NULL DEFAULT false,
    -- SET NULL, not CASCADE: deleting the welcome channel must not delete the
    -- rest of the guild's onboarding configuration.
    welcome_channel_id UUID REFERENCES channels(id) ON DELETE SET NULL,
    welcome_message    TEXT NOT NULL DEFAULT '',

    screening_enabled  BOOLEAN NOT NULL DEFAULT false,
    screening_rules    TEXT NOT NULL DEFAULT '',
    -- The role a joiner receives when they accept the rules. Screening is a
    -- POSITIVE gate: the guild strips participation permissions from @everyone
    -- and puts them on this role, so "has not accepted" needs no new check
    -- anywhere -- the existing permission resolver already answers it.
    screened_role_id   UUID REFERENCES guild_roles(id) ON DELETE SET NULL,

    configured_by      UUID REFERENCES users(id) ON DELETE SET NULL,
    updated_at         TIMESTAMPTZ NOT NULL DEFAULT NOW()

    -- There is deliberately NO CHECK forcing screened_role_id to be present when
    -- screening_enabled is true, even though that combination is nonsense.
    -- screened_role_id is ON DELETE SET NULL, so such a CHECK would make DROPPING
    -- THE ROLE fail: the cascade's UPDATE would violate it, and an administrator
    -- deleting an ordinary role would get an opaque constraint error from a table
    -- they have never heard of. The service refuses to enable screening without a
    -- role, and AcceptScreening refuses to run when the role has since vanished,
    -- with a message that says what to do about it.
);

-- Roles granted automatically to every new member. A set, not a list: order
-- carries no meaning and the primary key makes a duplicate configuration
-- impossible.
--
-- The composite FK to (id, guild_id) is the same trick role_members uses: it
-- makes the denormalized guild_id verified rather than trusted, so a role from
-- another guild cannot be configured as this guild's auto-role even by a direct
-- INSERT.
CREATE TABLE IF NOT EXISTS guild_auto_roles (
    guild_id      UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    role_id       UUID NOT NULL,
    configured_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    PRIMARY KEY (guild_id, role_id),
    CONSTRAINT guild_auto_roles_role_guild_fk
        FOREIGN KEY (role_id, guild_id) REFERENCES guild_roles(id, guild_id) ON DELETE CASCADE
);

-- Who has accepted a guild's rules. One row per member; re-accepting is an
-- upsert that refreshes accepted_at.
--
-- This table is a RECORD, not a gate. Nothing in the permission path reads it:
-- what actually gates participation is whether the member holds
-- guild_onboarding.screened_role_id. Keeping the two separate means a moderator
-- can revoke the role from someone who misbehaved without erasing the fact that
-- they did agree to the rules.
CREATE TABLE IF NOT EXISTS guild_screening_acceptances (
    guild_id    UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    user_id     UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    accepted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    PRIMARY KEY (guild_id, user_id)
);

-- ===========================================================================
-- Reaction roles
-- ===========================================================================
--
-- A binding says: reacting to THIS message with THIS emoji grants THIS role.
--
-- The identity is (message_id, emoji), which is deliberately the same shape as
-- the reaction identity itself -- message_reactions is UNIQUE(message_id,
-- user_id, emoji) -- so a dispatch is one primary-key lookup on the value chat
-- already has in hand, and one emoji on one message can never mean two roles.
--
-- emoji is stored in the canonical form messaging/emoji.Validate produces: a
-- literal unicode grapheme cluster, or "custom:<uuid>" for a custom emoji.
-- Canonicalizing at configuration time is what makes both kinds work with a
-- single equality comparison at dispatch time.
--
-- The FK to messages is ON DELETE CASCADE so deleting the message a binding is
-- pinned to takes the binding with it; a binding pointing at a message nobody
-- can react to is dead weight that would otherwise accumulate forever.
CREATE TABLE IF NOT EXISTS reaction_role_bindings (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    guild_id      UUID   NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    channel_id    UUID   NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
    message_id    BIGINT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    emoji         TEXT   NOT NULL,
    role_id       UUID   NOT NULL,

    -- toggle:   react to gain the role, un-react to lose it.
    -- verify:   react to gain the role; un-reacting does nothing. For rules
    --           acceptance, where letting someone un-verify by tidying up their
    --           reactions is a footgun.
    -- pick_one: like toggle, but gaining this role drops every sibling role in
    --           the same group_key.
    mode          TEXT   NOT NULL DEFAULT 'toggle'
                  CHECK (mode IN ('toggle', 'verify', 'pick_one')),

    -- The mutual-exclusion group, guild-scoped so a group can span several
    -- messages (colour roles on one, region roles on another). Empty for every
    -- mode but pick_one, which is checked here rather than only in Go so the
    -- table cannot hold a pick_one binding with nothing to be exclusive with.
    group_key     TEXT   NOT NULL DEFAULT '',
    CONSTRAINT reaction_role_group_only_for_pick_one
        CHECK ((mode = 'pick_one') = (group_key <> '')),

    -- See guild_onboarding.configured_by: this is the authority every grant is
    -- re-checked against, and NULL fails closed.
    configured_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT reaction_role_message_emoji_uniq UNIQUE (message_id, emoji),
    CONSTRAINT reaction_role_role_guild_fk
        FOREIGN KEY (role_id, guild_id) REFERENCES guild_roles(id, guild_id) ON DELETE CASCADE
);

-- Serves the pick_one sibling sweep: given the group a member just joined, find
-- the other bindings in it.
CREATE INDEX IF NOT EXISTS reaction_role_group
    ON reaction_role_bindings(guild_id, group_key) WHERE group_key <> '';

-- Serves the admin listing ("what reaction roles does this guild have").
CREATE INDEX IF NOT EXISTS reaction_role_guild
    ON reaction_role_bindings(guild_id);
