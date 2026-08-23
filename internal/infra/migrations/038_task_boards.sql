-- Kanban task boards, scoped to a guild.
--
-- A board owns ordered columns; a column owns ordered cards. The interesting
-- part of this schema is not the entities, it is how "ordered" is stored.
--
-- # Why ranks are lexicographic strings, not integers
--
-- The obvious model is an INTEGER position per card plus a renumber of the whole
-- column on every move. It is wrong here for two reasons. It writes O(n) rows for
-- a one-card drag, so a busy column thrashes; and, worse, two clients dragging at
-- the same time each renumber from the state they read, so the loser's renumber
-- silently overwrites the winner's placement and the board ends up in an order
-- neither user asked for.
--
-- Instead every card carries a `rank`: a base-62 string compared
-- lexicographically. A move writes exactly one row -- the moved card -- with a
-- rank generated strictly between its two new neighbours. Nothing else in the
-- column is touched, so concurrent drags of different cards cannot clobber each
-- other's writes at all. See internal/tasks/rank.go for the generator.
--
-- # COLLATE "C" is load-bearing, not decoration
--
-- The whole scheme rests on the database ordering ranks the same way the Go
-- generator does. Under a locale collation (en_US.UTF-8 and friends) TEXT
-- comparison is not codepoint order: case is folded into a secondary weight and
-- some characters are ignored at the primary level, so 'a' can sort before 'B'
-- and two distinct ranks can compare equal. Either would scramble a board in a
-- way that is invisible until it happens on someone else's server. COLLATE "C"
-- pins comparison to byte order, which is exactly what base-62 with the digit
-- order 0-9 A-Z a-z produces (ASCII 0x30 < 0x41 < 0x61).
--
-- # The rank CHECK
--
--   ^[0-9A-Za-z]{0,127}[1-9A-Za-z]$
--
-- means: 1 to 128 base-62 digits, and the last digit is never '0'. Banning a
-- trailing zero is not cosmetic. Lexicographically a string sorts before any
-- string it prefixes, so nothing at all can be generated between "A" and "A0" --
-- a rank ending in '0' creates a gap the midpoint generator cannot subdivide, and
-- the next drop into that gap would have nowhere to go. Forbidding it in the
-- schema means the generator's precondition can never be violated by data.
--
-- The 128-digit ceiling is a safety valve, not a limit users can reach by hand:
-- repeatedly dropping cards into the *same* gap costs roughly one digit per six
-- drops, so 128 digits is on the order of 700 consecutive same-slot inserts. The
-- service rebalances the column before it can be hit.
--
-- # Denormalized guild_id
--
-- task_cards and task_card_assignees both carry guild_id even though it is
-- reachable through the board. It is there to be constrained, not to save a join:
-- the composite foreign keys below make "an assignee is a member of the guild
-- that owns the card's board" a schema invariant rather than a rule the Go layer
-- has to remember, and a kick removes the assignment on the way out.

CREATE TABLE IF NOT EXISTS task_boards (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    guild_id    UUID NOT NULL REFERENCES guilds(id) ON DELETE CASCADE,
    name        TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    description TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 1000),
    created_by  UUID NOT NULL REFERENCES users(id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Referenced by task_cards(board_id, guild_id) so a card can never be filed
    -- under a board belonging to a different guild.
    CONSTRAINT task_boards_id_guild_uniq UNIQUE (id, guild_id)
);

CREATE INDEX IF NOT EXISTS idx_task_boards_guild ON task_boards(guild_id, created_at, id);

CREATE TABLE IF NOT EXISTS task_columns (
    id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    board_id   UUID NOT NULL REFERENCES task_boards(id) ON DELETE CASCADE,
    name       TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    rank       TEXT COLLATE "C" NOT NULL CHECK (rank ~ '^[0-9A-Za-z]{0,127}[1-9A-Za-z]$'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Referenced by task_cards(column_id, board_id): a card's column must belong
    -- to the card's own board.
    CONSTRAINT task_columns_id_board_uniq UNIQUE (id, board_id),

    -- Doubles as the ORDER BY index and as the guarantee that two columns of one
    -- board can never share a rank. A duplicate rank would make the board's
    -- order depend on the plan chosen for that query, which is the one failure
    -- mode the rank scheme exists to rule out.
    --
    -- DEFERRABLE, and it has to be a constraint rather than a plain unique index
    -- to be deferrable at all. A rebalance rewrites every rank in the container
    -- in one statement, and Postgres checks a unique index row by row, so the
    -- half-rewritten intermediate state trips it even though the final state is
    -- perfectly unique. INITIALLY IMMEDIATE keeps every ordinary write failing at
    -- the statement that caused it; only the rebalance opts into deferral.
    CONSTRAINT task_columns_rank_uniq UNIQUE (board_id, rank) DEFERRABLE INITIALLY IMMEDIATE
);

CREATE TABLE IF NOT EXISTS task_cards (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    board_id    UUID NOT NULL,
    guild_id    UUID NOT NULL,
    column_id   UUID NOT NULL,
    rank        TEXT COLLATE "C" NOT NULL CHECK (rank ~ '^[0-9A-Za-z]{0,127}[1-9A-Za-z]$'),
    title       TEXT NOT NULL CHECK (length(title) BETWEEN 1 AND 200),
    description TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 8000),
    -- 0 none, 1 low, 2 medium, 3 high, 4 urgent. Mirrors
    -- concord.tasks.v1.TaskPriority; the two must stay in step.
    priority    SMALLINT NOT NULL DEFAULT 0 CHECK (priority BETWEEN 0 AND 4),
    due_at      TIMESTAMPTZ,
    -- Free-text tags. A table would buy per-label metadata (colour, description)
    -- that nothing needs yet, at the cost of a join on every board read; an array
    -- with a GIN index answers "cards tagged X" just as well.
    --
    -- The bound here is coarse -- count, no NULLs, no empty strings, and a total
    -- payload of 20*32 characters -- because a CHECK may not contain a subquery
    -- or a set-returning function, so "every element is at most 32 characters"
    -- is not expressible. The per-label bound is enforced in internal/tasks;
    -- this constraint exists to stop a pathological array reaching the table at
    -- all, not to replace that validation.
    labels      TEXT[] NOT NULL DEFAULT '{}'
                CHECK (cardinality(labels) <= 20
                       AND array_position(labels, NULL) IS NULL
                       AND NOT ('' = ANY (labels))
                       AND length(array_to_string(labels, '')) <= 640),
    created_by  UUID NOT NULL REFERENCES users(id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),

    CONSTRAINT task_cards_board_fk
        FOREIGN KEY (board_id, guild_id) REFERENCES task_boards(id, guild_id) ON DELETE CASCADE,

    -- ON DELETE NO ACTION is the answer to "what happens to the cards when a
    -- column is deleted": nothing silently happens to them. A column with cards
    -- in it cannot be dropped, so the service has to be told explicitly where the
    -- cards go (see internal/tasks Service.DeleteColumn, which moves them into a
    -- caller-named column first). Cascading here would delete a team's work
    -- because somebody tidied their board layout; SET NULL would orphan it.
    --
    -- NO ACTION DEFERRABLE INITIALLY DEFERRED rather than RESTRICT, and the
    -- difference matters. RESTRICT is checked the instant the referenced row
    -- goes, which makes deleting a *board* fail: that delete cascades into both
    -- task_columns and task_cards, and if the column cascade happens to run
    -- first the still-live cards trip the restriction. Deferring the check to
    -- COMMIT lets both cascades finish before anyone looks, while a bare
    -- "delete this column" with cards still in it fails exactly as intended.
    CONSTRAINT task_cards_column_fk
        FOREIGN KEY (column_id, board_id) REFERENCES task_columns(id, board_id)
        ON DELETE NO ACTION DEFERRABLE INITIALLY DEFERRED,

    -- Referenced by task_card_assignees(card_id, guild_id).
    CONSTRAINT task_cards_id_guild_uniq UNIQUE (id, guild_id),

    -- The board read (every card of a column, in order) and the guarantee that
    -- two cards of one column cannot share a rank. Deferrable for the same
    -- reason as task_columns_rank_uniq: a rebalance rewrites the whole column in
    -- one statement.
    CONSTRAINT task_cards_rank_uniq UNIQUE (column_id, rank) DEFERRABLE INITIALLY IMMEDIATE
);

CREATE INDEX IF NOT EXISTS idx_task_cards_board  ON task_cards(board_id);
CREATE INDEX IF NOT EXISTS idx_task_cards_due    ON task_cards(guild_id, due_at) WHERE due_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_task_cards_labels ON task_cards USING GIN(labels);

CREATE TABLE IF NOT EXISTS task_card_assignees (
    card_id     UUID NOT NULL,
    guild_id    UUID NOT NULL,
    user_id     UUID NOT NULL,
    assigned_by UUID NOT NULL REFERENCES users(id),
    assigned_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (card_id, user_id),

    CONSTRAINT task_card_assignees_card_fk
        FOREIGN KEY (card_id, guild_id) REFERENCES task_cards(id, guild_id) ON DELETE CASCADE,

    -- The assignee must be a member of the card's guild, and stops being an
    -- assignee the moment they stop being a member. Pointing this at
    -- guild_members rather than users is what makes "assignees are members" an
    -- invariant instead of a validation the service could forget on some future
    -- code path -- and it means a kick or a leave cleans up after itself.
    CONSTRAINT task_card_assignees_member_fk
        FOREIGN KEY (guild_id, user_id) REFERENCES guild_members(guild_id, user_id) ON DELETE CASCADE
);

-- "What is assigned to me in this guild", and the lookup the member-removal
-- cascade above needs.
CREATE INDEX IF NOT EXISTS idx_task_card_assignees_member ON task_card_assignees(guild_id, user_id);
