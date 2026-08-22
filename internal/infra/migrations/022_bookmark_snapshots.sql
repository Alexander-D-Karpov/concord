-- Make bookmarks self-contained, searchable, and keyset-pageable.
--
-- Bookmark.message_snapshot was declared in the proto but never populated, and
-- GetBookmarksRequest.search_query/cursor were accepted and ignored.
--
-- The snapshot is a denormalized copy taken at save time rather than a read-time
-- join. Three reasons: the source message can be hard-deleted and a bookmark that
-- renders empty defeats the feature; a bookmark is "what I saved", so a later edit
-- should not rewrite it; and a read-time join would need a messages/dm_messages
-- union keyed off a polymorphic message_id. The cost is accepted duplication and
-- staleness by design -- source_deleted is computed at read time so the UI can say so.
--
-- Runs in a transaction. The STORED generated column rewrites `bookmarks` under
-- ACCESS EXCLUSIVE; the index builds hold SHARE for their duration.

ALTER TABLE bookmarks ADD COLUMN IF NOT EXISTS snapshot_content    TEXT NOT NULL DEFAULT '';
ALTER TABLE bookmarks ADD COLUMN IF NOT EXISTS snapshot_author_id  UUID;
ALTER TABLE bookmarks ADD COLUMN IF NOT EXISTS snapshot_created_at TIMESTAMPTZ;

ALTER TABLE bookmarks ADD COLUMN IF NOT EXISTS search_vector tsvector
    GENERATED ALWAYS AS (
        to_tsvector('simple', COALESCE(snapshot_content, '') || ' ' || COALESCE(note, ''))
    ) STORED;

CREATE INDEX IF NOT EXISTS idx_bookmarks_search ON bookmarks USING GIN(search_vector);

-- bookmarks.id is gen_random_uuid() (013), so it is not orderable on its own.
-- The keyset is (created_at, id); this index serves both the ordering and the
-- cursor predicate.
CREATE INDEX IF NOT EXISTS idx_bookmarks_user_keyset
    ON bookmarks(user_id, created_at DESC, id DESC);

-- Superseded by the keyset index above, of which it is now a strict prefix.
DROP INDEX IF EXISTS idx_bookmarks_user;
