-- Temporary guild voice mutes.
--
-- guild_bans already carries expires_at (024_guilds_and_channels.sql:115) so a ban
-- can be "for a day". guild_voice_mutes did not, so every mute was permanent and had
-- to be lifted by hand -- the strictly harsher of the two moderation actions was the
-- only one that could not be time-boxed. This closes that asymmetry.
--
-- Nullable, so every existing row keeps today's semantics (permanent until lifted).
-- Expired rows are left in place and filtered on read, matching how guild_bans
-- treats a lapsed ban: the history stays visible to moderators, it just stops
-- having an effect.
--
-- reason mirrors guild_bans.reason, but nullable rather than NOT NULL DEFAULT '':
-- an unexplained mute should read as "no reason recorded", not as an empty one.
ALTER TABLE guild_voice_mutes ADD COLUMN IF NOT EXISTS expires_at TIMESTAMPTZ;
ALTER TABLE guild_voice_mutes ADD COLUMN IF NOT EXISTS reason TEXT;

CREATE INDEX IF NOT EXISTS idx_guild_voice_mutes_expires
    ON guild_voice_mutes(expires_at) WHERE expires_at IS NOT NULL;
