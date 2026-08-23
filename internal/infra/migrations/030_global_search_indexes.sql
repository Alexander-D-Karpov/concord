-- Indexes for cross-guild message search.
--
-- Runs inside a transaction, so CREATE INDEX CONCURRENTLY is unavailable: the
-- build below holds a SHARE lock on `messages` for its duration, blocking writes
-- to that table until it finishes. On a self-hosted instance that is acceptable.
--
-- Only one index is added. The other three access paths the search query needs
-- already exist and are deliberately not duplicated here:
--
--   * full text          -> idx_messages_fts_vector, GIN(search_vector)
--                           WHERE deleted_at IS NULL          (013:268)
--   * channel + keyset   -> idx_messages_room_id, (room_id, id DESC)  (001:79)
--   * has_attachment     -> idx_message_attachments_message,
--                           (message_id)                      (002:18)
--
-- The author filter had only idx_messages_author, a bare (author_id) btree from
-- 001:80. That answers "which messages did this user write" but cannot serve the
-- `ORDER BY id DESC` the keyset cursor requires, so an author-filtered search had
-- to sort its whole match set. Adding id DESC to the key makes the scan itself
-- ordered, and the partial predicate keeps soft-deleted messages out of the index
-- entirely rather than filtering them per row.
--
-- idx_messages_author is intentionally left in place: it is not a strict prefix of
-- this one (it is unpartitioned, so it still covers queries that want deleted rows)
-- and dropping an index another query may depend on does not belong in this change.
CREATE INDEX IF NOT EXISTS idx_messages_author_keyset
    ON messages(author_id, id DESC)
    WHERE deleted_at IS NULL;
