-- Self-serve account deletion with a reversible grace period.
--
-- users.deleted_at has existed since 001 and is filtered by every read path, but
-- nothing ever set it: the machinery was fully built and completely dead. This
-- migration adds the one column that turns it into a deletion flow.
--
-- deleted_at is stamped at REQUEST time, not at purge time. That is the whole
-- trick: the account disappears from all six read paths for free, with no second
-- filter added anywhere, the moment the user asks. purge_after is the separate,
-- later, irreversibility line -- deleted_at IS NOT NULL AND purge_after > NOW() is
-- "pending, still cancellable", and purge_after <= NOW() is "the purger owns this
-- row now, do not resurrect it".
--
-- Rejected: a deletion_requested_at column leaving deleted_at NULL during the
-- grace window. The account would stay fully visible and searchable for 14 days,
-- and every read path would need a second predicate to hide it.
ALTER TABLE users ADD COLUMN IF NOT EXISTS purge_after TIMESTAMPTZ;

-- Partial index: the purger's sweep is `WHERE purge_after IS NOT NULL AND
-- purge_after <= NOW()`, and the pending set is a rounding error next to the user
-- table, so indexing only the non-NULL rows keeps it tiny.
CREATE INDEX IF NOT EXISTS idx_users_purge_after
    ON users(purge_after) WHERE purge_after IS NOT NULL;
