-- AutoMod: per-guild content rules evaluated on every message send, plus the
-- anti-raid join detector and its lockdown.
--
-- # Why the rule is one row and not a rule tree
--
-- The obvious model for "blocked words, spam, links, mentions" is a polymorphic
-- condition tree. It is wrong for this workload. Every rule in a guild is loaded
-- and compiled together, as one snapshot, on a path that runs for every message;
-- a tree means a recursive read and a recursive compile, and it buys expressive
-- power nobody asked for. Instead a rule is exactly one trigger of one kind, and
-- composition happens by having several rules. `trigger_kind` picks which of the
-- payload columns are meaningful, and the CHECK constraints below make an
-- unmeaningful combination unrepresentable rather than merely discouraged.
--
-- # Why the payload columns are arrays, not child tables
--
-- terms/allow_terms/exempt_* are read only as complete sets, only by the loader,
-- and only to be compiled into a single matcher. A child table would turn a
-- one-query snapshot load into five, and would let a rule exist with half its
-- terms visible mid-transaction. The cardinality CHECKs give the same bound a
-- child table would need enforced in Go anyway. See internal/automod/compile.go
-- for the matching Go-side constants -- the two must agree, and the Go side
-- states the ceiling in its package doc.
--
-- # Why automod_config.version exists
--
-- Rule compilation is not free (regex construction dominates), so the evaluator
-- caches a compiled snapshot per guild in process. `version` is a monotonic
-- counter bumped by every write to this guild's config OR rules, which lets a
-- refresh be a single cheap read of one integer: unchanged version means the
-- cached compilation is still exactly right and nothing is rebuilt. Without it
-- the refresh would have to re-read and re-hash every rule to discover that
-- nothing changed. Every writer in internal/automod/repository.go bumps it in
-- the same transaction as its write.

CREATE TABLE IF NOT EXISTS automod_config (
    guild_id UUID PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,

    -- Master switch. Disabling stops evaluation without deleting the rules, so a
    -- guild debugging a false positive does not lose its configuration.
    enabled BOOLEAN NOT NULL DEFAULT TRUE,

    -- Anti-raid. Off by default: join-velocity thresholds that are wrong for a
    -- guild's size are worse than no detector, and only the operator knows the
    -- guild's normal join rate.
    raid_enabled BOOLEAN NOT NULL DEFAULT FALSE,

    -- "raid_join_threshold joins within raid_join_window_secs engages a
    -- lockdown." The window floor of 10s is not a UI nicety: a shorter window
    -- makes the fixed-window counter's edge effect (see internal/automod/
    -- counters.go) larger than the window itself.
    raid_join_window_secs INTEGER NOT NULL DEFAULT 60
        CHECK (raid_join_window_secs BETWEEN 10 AND 3600),
    raid_join_threshold INTEGER NOT NULL DEFAULT 10
        CHECK (raid_join_threshold BETWEEN 2 AND 100000),

    -- Accounts younger than this are the ones counted toward the threshold when
    -- it is non-zero; 0 counts every join regardless of age. Age is the single
    -- cheapest raid signal available at join time, and a real community's
    -- organic joins skew old.
    raid_min_account_age_hours INTEGER NOT NULL DEFAULT 0
        CHECK (raid_min_account_age_hours BETWEEN 0 AND 8760),

    -- How long an automatically engaged lockdown lasts. 0 means "until a
    -- moderator releases it"; see internal/automod/raid.go for why the default
    -- is a timed release rather than a manual one.
    raid_lockdown_secs INTEGER NOT NULL DEFAULT 600
        CHECK (raid_lockdown_secs BETWEEN 0 AND 86400),

    -- Whether joins during a lockdown are queued for review (the join still
    -- happens, flagged) or simply refused.
    raid_queue_joins BOOLEAN NOT NULL DEFAULT TRUE,

    -- Bumped by every config or rule write; see the header note.
    version BIGINT NOT NULL DEFAULT 1,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS automod_rules (
    id       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    guild_id UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    name     TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    enabled  BOOLEAN NOT NULL DEFAULT TRUE,

    -- Mirrors internal/automod.TriggerKind. Stored numerically, so the values
    -- may never be renumbered.
    --   1 KEYWORD  2 REGEX  3 LINK  4 MENTION_SPAM  5 SPAM_REPEAT  6 SPAM_RATE
    trigger_kind SMALLINT NOT NULL CHECK (trigger_kind BETWEEN 1 AND 6),

    -- Bitmask mirroring internal/automod.ActionSet: 1 LOG, 2 FLAG, 4 BLOCK,
    -- 8 TIMEOUT. Actions compose, so this is a mask and not an enum. A rule with
    -- no action is not a rule, hence > 0.
    actions INTEGER NOT NULL CHECK (actions > 0 AND actions < 16),

    -- KEYWORD/REGEX: the patterns. LINK: denied domains. Unused by the spam and
    -- mention triggers.
    terms TEXT[] NOT NULL DEFAULT '{}'
        CHECK (cardinality(terms) <= 200),

    -- KEYWORD: spans that suppress a hit inside them -- the Scunthorpe guard.
    -- LINK: when non-empty, switches the rule to allow-list mode.
    allow_terms TEXT[] NOT NULL DEFAULT '{}'
        CHECK (cardinality(allow_terms) <= 200),

    -- MENTION_SPAM: the number of distinct mentions that trips the rule.
    mention_limit INTEGER NOT NULL DEFAULT 0
        CHECK (mention_limit BETWEEN 0 AND 100),

    -- SPAM_REPEAT/SPAM_RATE: how many occurrences within window_secs trip it.
    threshold   INTEGER NOT NULL DEFAULT 0 CHECK (threshold BETWEEN 0 AND 1000),
    window_secs INTEGER NOT NULL DEFAULT 0 CHECK (window_secs BETWEEN 0 AND 3600),

    -- How long the TIMEOUT action silences the author. Meaningless, and forced
    -- to 0, unless the TIMEOUT bit is set.
    timeout_secs INTEGER NOT NULL DEFAULT 0
        CHECK (timeout_secs BETWEEN 0 AND 2419200),

    -- Exemptions. Holding any listed role, or posting in a listed channel,
    -- exempts a member from this rule. They are ids and not names because a
    -- rename must not silently drop an exemption.
    exempt_role_ids    UUID[] NOT NULL DEFAULT '{}'
        CHECK (cardinality(exempt_role_ids) <= 50),
    exempt_channel_ids UUID[] NOT NULL DEFAULT '{}'
        CHECK (cardinality(exempt_channel_ids) <= 200),

    created_by UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT automod_rules_name_uniq UNIQUE (guild_id, name),

    -- Each trigger kind must carry the payload it needs and nothing it does not.
    -- Written as one CHECK per kind so a violation names the kind it violated.
    CONSTRAINT automod_rules_payload_matches_kind CHECK (
        CASE trigger_kind
            WHEN 1 THEN cardinality(terms) > 0
            WHEN 2 THEN cardinality(terms) > 0 AND cardinality(allow_terms) = 0
            WHEN 3 THEN cardinality(terms) > 0 OR cardinality(allow_terms) > 0
            WHEN 4 THEN mention_limit > 0
            WHEN 5 THEN threshold > 1 AND window_secs > 0
            WHEN 6 THEN threshold > 1 AND window_secs > 0
            ELSE FALSE
        END
    ),

    -- A timeout duration on a rule that cannot time anybody out is a
    -- configuration mistake that would otherwise be silent.
    CONSTRAINT automod_rules_timeout_needs_action CHECK (
        (actions & 8) = 8 OR timeout_secs = 0
    )
);

-- The loader reads exactly this: every enabled rule of one guild. The partial
-- index keeps a guild that has disabled most of its rules from paying for them.
CREATE INDEX IF NOT EXISTS idx_automod_rules_guild_enabled
    ON automod_rules(guild_id) WHERE enabled;

-- Flags: the review queue produced by the FLAG action.
--
-- rule_name is denormalized on purpose. rule_id goes NULL when the rule is
-- deleted (that is the point of ON DELETE SET NULL -- a flag must outlive the
-- rule that raised it, exactly like an audit entry), and a flag that cannot say
-- which rule raised it is not reviewable.
--
-- message_id is NULL when the rule also blocked: a blocked message is never
-- persisted, so there is nothing to point at. content_excerpt is therefore the
-- only surviving evidence in that case, which is why it is stored rather than
-- resolved by lookup.
CREATE TABLE IF NOT EXISTS automod_flags (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    guild_id   UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    channel_id UUID NOT NULL,
    rule_id    UUID REFERENCES automod_rules(id) ON DELETE SET NULL,
    rule_name  TEXT NOT NULL,
    author_id  UUID NOT NULL,
    message_id BIGINT,
    content_excerpt TEXT NOT NULL DEFAULT '' CHECK (length(content_excerpt) <= 2000),
    matched    TEXT NOT NULL DEFAULT '' CHECK (length(matched) <= 200),
    actions    INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    resolved_at TIMESTAMPTZ,
    resolved_by UUID
);

-- Reviewers page the unresolved flags newest-first; resolved ones are history.
CREATE INDEX IF NOT EXISTS idx_automod_flags_open
    ON automod_flags(guild_id, created_at DESC, id DESC) WHERE resolved_at IS NULL;

-- Lockdown state. One row per guild means "engaged"; releasing DELETEs the row.
--
-- A released_at column with a partial index was rejected: the live question asked
-- on every join is "is this guild locked down right now", and a primary-key hit
-- on a table containing only currently-locked guilds answers it with no
-- predicate at all. History is not lost -- both engagement and release write an
-- audit_log entry, which is where moderation history belongs.
CREATE TABLE IF NOT EXISTS automod_lockdowns (
    guild_id   UUID PRIMARY KEY REFERENCES guilds(id) ON DELETE CASCADE,
    engaged_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- NULL means the lockdown holds until a moderator releases it.
    expires_at TIMESTAMPTZ,
    -- NULL means the raid detector engaged it; otherwise the moderator who did.
    engaged_by UUID,
    reason     TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 500),
    -- The join count that tripped the detector, kept for the review UI.
    join_count INTEGER NOT NULL DEFAULT 0
);

-- Joiners held for review, produced while a lockdown is engaged.
--
-- The membership write itself is NOT gated by this table: refusing the join
-- outright loses the user (they see a generic failure and leave), while joining
-- them into a flagged, reviewable state keeps them addressable. See
-- internal/automod/raid.go.
CREATE TABLE IF NOT EXISTS automod_join_queue (
    guild_id  UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    user_id   UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    queued_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Snapshotted rather than joined back to users.created_at, so the queue entry
    -- records what the detector actually saw.
    account_age_secs BIGINT NOT NULL DEFAULT 0,
    reason      TEXT NOT NULL DEFAULT '' CHECK (length(reason) <= 500),
    resolved_at TIMESTAMPTZ,
    resolved_by UUID,
    approved    BOOLEAN,
    PRIMARY KEY (guild_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_automod_join_queue_open
    ON automod_join_queue(guild_id, queued_at DESC) WHERE resolved_at IS NULL;
