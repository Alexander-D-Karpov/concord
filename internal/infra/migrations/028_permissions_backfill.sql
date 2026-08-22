-- Convert the legacy_role enum into real roles, then drop the enum.
--
-- The bit numbers below are the allocations in internal/permissions. The @everyone
-- list is pinned by TestDefaultEveryoneMatchesMigration, so that one cannot drift.
-- The Moderator and Admin lists have no corresponding exported constant and are
-- therefore NOT asserted anywhere -- they are a one-time conversion of an enum that
-- no longer exists, so there is nothing for them to stay in sync with. They stay as
-- bit lists rather than precomputed integers so the intent is auditable in review.
--
-- pg_temp.b is safe here because applyMigration executes the whole file as one
-- string on one pooled connection inside one transaction, so the function is
-- visible to every later statement.
CREATE FUNCTION pg_temp.b(VARIADIC bits INT[]) RETURNS BIGINT AS
$$ SELECT COALESCE(SUM(1::BIGINT << x), 0) FROM unnest(bits) AS x $$
LANGUAGE sql IMMUTABLE;

-- 1. @everyone for every guild: DefaultEveryone, position 0, managed.
INSERT INTO guild_roles (guild_id, name, position, permissions, is_default, managed)
SELECT g.id, '@everyone', 0,
       pg_temp.b(0,1,2,10,11,12,13,14,16,19,22,23,24,30,31,40,41,46), true, true
FROM guilds g
WHERE NOT EXISTS (SELECT 1 FROM guild_roles r WHERE r.guild_id = g.id AND r.is_default);

-- 2. Moderator = DefaultEveryone plus the moderation bits. Deliberately NOT
--    BanMembers, ManageRoles, ManageGuild or ManageChannels: the old 'moderator'
--    enum value could not do those, and a migration must not widen authority.
INSERT INTO guild_roles (guild_id, name, position, permissions, color, hoist)
SELECT DISTINCT m.guild_id, 'Moderator', 1,
       pg_temp.b(0,1,2,10,11,12,13,14,16,19,22,23,24,30,31,40,41,46,
                 3,7,15,17,18,26,27,28,34,36,37,42,43,48), 3447003, true
FROM guild_members m
WHERE m.legacy_role = 'moderator'
  AND NOT EXISTS (SELECT 1 FROM guild_roles r WHERE r.guild_id = m.guild_id AND r.name = 'Moderator');

-- 3. Admin = ADMINISTRATOR only; the resolver expands that to every bit.
INSERT INTO guild_roles (guild_id, name, position, permissions, color, hoist)
SELECT DISTINCT m.guild_id, 'Admin', 2, pg_temp.b(9), 15158332, true
FROM guild_members m
WHERE m.legacy_role = 'admin'
  AND NOT EXISTS (SELECT 1 FROM guild_roles r WHERE r.guild_id = m.guild_id AND r.name = 'Admin');

-- 4. Assign. 'member' needs no row: guild membership implies @everyone.
INSERT INTO role_members (role_id, guild_id, user_id)
SELECT r.id, m.guild_id, m.user_id
FROM guild_members m
JOIN guild_roles r ON r.guild_id = m.guild_id
                  AND r.name = CASE m.legacy_role WHEN 'admin' THEN 'Admin' ELSE 'Moderator' END
WHERE m.legacy_role IN ('admin', 'moderator')
ON CONFLICT (role_id, user_id) DO NOTHING;

-- 5. Fold the guild-wide invite policy into @everyone. who_can_post was already
--    dropped when room_settings became guild_settings; who_can_invite is the last
--    policy string, and CreateInvite (bit 1) expresses it.
UPDATE guild_roles SET permissions = permissions & ~pg_temp.b(1)
WHERE is_default
  AND guild_id IN (SELECT guild_id FROM guild_settings WHERE who_can_invite = 'moderator');

ALTER TABLE guild_settings DROP COLUMN IF EXISTS who_can_invite;

-- 6. Rebuild channel_members without the role column.
--
-- The view selects guild_members.legacy_role, so Postgres refuses to drop that
-- column while the view exists. CREATE OR REPLACE VIEW cannot remove a column
-- either, so it has to be dropped and recreated.
--
-- The view deliberately still answers only "is this user in the guild that owns
-- this channel". It does NOT subtract VIEW_CHANNEL denials, even though that was
-- considered: expressing the resolution order (@everyone, then role overwrites,
-- then member overwrite) in SQL would be a second implementation of the rule that
-- internal/permissions already owns, and two implementations of one authorization
-- rule drift. Channel visibility is enforced in Go through the permission checker;
-- this view is a membership seam, not an access-control boundary.
DROP VIEW IF EXISTS channel_members;
CREATE VIEW channel_members AS
SELECT c.id AS room_id, c.guild_id, gm.user_id,
       gm.nickname, gm.avatar_url, gm.joined_at
FROM channels c
JOIN guild_members gm ON gm.guild_id = c.guild_id
WHERE c.deleted_at IS NULL;

-- 7. Drop the enum column and the type.
--
-- Keeping legacy_role as a denormalized cache was rejected: every role assignment,
-- permission edit and role deletion would have to recompute it, and any drift
-- becomes a silent authorization bug in whichever source a given call site reads.
DROP INDEX IF EXISTS idx_guild_members_role;
ALTER TABLE guild_members DROP COLUMN IF EXISTS legacy_role;
DROP TYPE IF EXISTS membership_role;

DROP FUNCTION pg_temp.b(VARIADIC INT[]);
