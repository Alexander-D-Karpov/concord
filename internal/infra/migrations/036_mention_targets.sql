-- Give message_mentions a target TYPE so a message can mention a role, @everyone
-- or @here, not just a user.
--
-- The table is restructured in place rather than joined by a second
-- message_mention_targets table. A separate table would force every reader of the
-- mention set to UNION two relations, and the one hot reader
-- (messaging/message.Core.GetMentionsBatch, which is on the path of every
-- ListMessages) only ever wants the *user* rows -- so the second table would buy
-- nothing and cost a join.
--
-- Existing rows are all user mentions and satisfy the shape check under the
-- 'user' default, so no data is lost and no backfill is needed.
--
-- HAZARD -- read before deploying: user_id becomes nullable here. Any reader that
-- scans user_id into a non-pointer type will start erroring the instant a room
-- contains one broad mention. The one such reader is
-- internal/messaging/message/loaders.go (GetMentionsBatch); it must filter
-- `AND user_id IS NOT NULL`. See the note in internal/push/doc.go.

-- The old primary key (message_id, user_id) cannot survive a nullable user_id.
-- Nothing depends on it as a conflict target: internal/chat/repository.go inserts
-- with a bare ON CONFLICT DO NOTHING, which keeps working.
ALTER TABLE message_mentions DROP CONSTRAINT IF EXISTS message_mentions_pkey;
ALTER TABLE message_mentions ALTER COLUMN user_id DROP NOT NULL;

ALTER TABLE message_mentions ADD COLUMN IF NOT EXISTS mention_type TEXT NOT NULL DEFAULT 'user'
    CHECK (mention_type IN ('user', 'role', 'everyone', 'here'));

-- Real foreign key, unlike the earlier draft of this migration: guild_roles is
-- created by 027, which is already applied by the time this runs. ON DELETE
-- CASCADE means deleting a role removes its mention rows, so a stale role_id can
-- never resolve to the wrong recipients after a role is recreated with the same
-- name.
ALTER TABLE message_mentions ADD COLUMN IF NOT EXISTS role_id UUID
    REFERENCES guild_roles(id) ON DELETE CASCADE;

-- One shape per mention_type. Without this a row could claim to be an @everyone
-- while carrying a user_id, and the fan-out query would count it twice.
ALTER TABLE message_mentions DROP CONSTRAINT IF EXISTS message_mentions_shape;
ALTER TABLE message_mentions ADD CONSTRAINT message_mentions_shape CHECK (
    (mention_type = 'user' AND user_id IS NOT NULL AND role_id IS NULL) OR
    (mention_type = 'role' AND user_id IS NULL AND role_id IS NOT NULL) OR
    (mention_type IN ('everyone', 'here') AND user_id IS NULL AND role_id IS NULL)
);

-- Replaces the dropped primary key for both uniqueness and the message_id lookup
-- the fan-out query does. COALESCE to the nil UUID because NULLs are distinct in
-- a unique index, which would let the same @everyone be recorded twice.
CREATE UNIQUE INDEX IF NOT EXISTS idx_message_mentions_unique ON message_mentions (
    message_id,
    mention_type,
    COALESCE(user_id, '00000000-0000-0000-0000-000000000000'::uuid),
    COALESCE(role_id, '00000000-0000-0000-0000-000000000000'::uuid)
);

CREATE INDEX IF NOT EXISTS idx_message_mentions_role ON message_mentions(role_id)
    WHERE role_id IS NOT NULL;
