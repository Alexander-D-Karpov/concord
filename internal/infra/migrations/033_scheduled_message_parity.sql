-- Give a scheduled message everything a live message can carry, so delivery can
-- go through the ordinary send path instead of around it.
--
-- scheduled_messages.attachments_json has existed since 013 and was never
-- written or read by any Go statement; a scheduled message could not carry an
-- attachment, a mention hint, or a sticker. Delivery therefore had nothing to
-- pass to a real send and inserted a bare row itself, skipping every check.
--
-- Locking: this file runs inside a single transaction. Every ADD COLUMN below
-- takes a brief ACCESS EXCLUSIVE lock but rewrites nothing (the defaults are
-- constant and non-volatile), and scheduled_messages is small by construction --
-- rows leave it as soon as they are delivered.

-- Mention hints supplied by the client at schedule time, mirroring
-- chat.SendMessageParams.MentionIDs. Mentions written in the content are parsed
-- at delivery time from the content itself; these are the additional explicit
-- targets a client may attach, and without somewhere to put them the scheduled
-- path could not reach parity with a live send.
ALTER TABLE scheduled_messages ADD COLUMN IF NOT EXISTS mention_user_ids UUID[] NOT NULL DEFAULT '{}';

-- Depends on 031, which creates stickers.sticker_id's target and the matching
-- columns on messages/dm_messages.
ALTER TABLE scheduled_messages ADD COLUMN IF NOT EXISTS sticker_id UUID REFERENCES stickers(id) ON DELETE SET NULL;
CREATE INDEX IF NOT EXISTS idx_scheduled_messages_sticker
    ON scheduled_messages(sticker_id) WHERE sticker_id IS NOT NULL;

-- Blobs are uploaded to storage at schedule time and only their metadata is
-- stored here. Keeping the raw bytes in the row would park a 50MB blob in
-- Postgres for every pending message.
COMMENT ON COLUMN scheduled_messages.attachments_json IS
    'JSON array of {url,filename,content_type,size,width,height}, written by ScheduleMessage at schedule time and replayed into the send at delivery time.';
COMMENT ON COLUMN scheduled_messages.mention_user_ids IS
    'Explicit mention targets supplied at schedule time; content mentions are parsed at delivery.';
