package features

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository is the data-access layer for the features service (forwards,
// scheduled messages, bookmarks, drafts, notification overrides, media, stickers,
// and polls) over a single Postgres pool.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository builds a Repository over the given connection pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// ForwardSource is the subset of an original message needed to build a forwarded
// copy.
type ForwardSource struct {
	AuthorID  uuid.UUID
	Content   string
	CreatedAt time.Time
}

// GetRoomMessage loads the forward source for a room message, ignoring
// soft-deleted rows (returns an error, e.g. pgx.ErrNoRows, if not found).
func (r *Repository) GetRoomMessage(ctx context.Context, msgID int64, roomID uuid.UUID) (*ForwardSource, error) {
	var fs ForwardSource
	err := r.pool.QueryRow(ctx,
		`SELECT author_id, content, created_at FROM messages WHERE id = $1 AND room_id = $2 AND deleted_at IS NULL`,
		msgID, roomID).Scan(&fs.AuthorID, &fs.Content, &fs.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &fs, nil
}

// GetDMMessage loads the forward source for a DM message, ignoring soft-deleted
// rows.
func (r *Repository) GetDMMessage(ctx context.Context, msgID int64, channelID uuid.UUID) (*ForwardSource, error) {
	var fs ForwardSource
	err := r.pool.QueryRow(ctx,
		`SELECT author_id, content, created_at FROM dm_messages WHERE id = $1 AND channel_id = $2 AND deleted_at IS NULL`,
		msgID, channelID).Scan(&fs.AuthorID, &fs.Content, &fs.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &fs, nil
}

// GetUserDisplayName returns a user's display name, or "" if the user is missing
// or the query fails (the error is swallowed).
func (r *Repository) GetUserDisplayName(ctx context.Context, userID uuid.UUID) string {
	var name string
	_ = r.pool.QueryRow(ctx, `SELECT display_name FROM users WHERE id = $1`, userID).Scan(&name)
	return name
}

// InsertForwardedRoomMessage inserts a forwarded message into a room, preserving
// the original author/room/message/timestamp as forwarded_from_* attribution.
// The fwd* pointers may be nil when the caller drops author attribution.
func (r *Repository) InsertForwardedRoomMessage(ctx context.Context, id int64, roomID, authorID uuid.UUID, content string, createdAt time.Time, fwdUserID *uuid.UUID, fwdUserName *string, fwdRoomID *uuid.UUID, fwdMsgID int64, fwdTimestamp time.Time) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO messages (id, room_id, author_id, content, created_at,
		 forwarded_from_user_id, forwarded_from_user_name, forwarded_from_room_id,
		 forwarded_from_message_id, forwarded_original_timestamp)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		id, roomID, authorID, content, createdAt,
		fwdUserID, fwdUserName, fwdRoomID, fwdMsgID, fwdTimestamp)
	return err
}

// InsertForwardedDMMessage inserts a forwarded message into a DM channel with
// forwarded_from_* attribution, mirroring InsertForwardedRoomMessage.
func (r *Repository) InsertForwardedDMMessage(ctx context.Context, id int64, channelID, authorID uuid.UUID, content string, createdAt time.Time, fwdUserID *uuid.UUID, fwdUserName *string, fwdChannelID *uuid.UUID, fwdMsgID int64, fwdTimestamp time.Time) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO dm_messages (id, channel_id, author_id, content, created_at,
		 forwarded_from_user_id, forwarded_from_user_name, forwarded_from_channel_id,
		 forwarded_from_message_id, forwarded_original_timestamp)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`,
		id, channelID, authorID, content, createdAt,
		fwdUserID, fwdUserName, fwdChannelID, fwdMsgID, fwdTimestamp)
	return err
}

// ScheduledMessageRow is a row of the scheduled_messages table. Exactly one of
// RoomID or ChannelID identifies the destination; AttemptCount tracks delivery
// retries.
type ScheduledMessageRow struct {
	ID           int64
	RoomID       *uuid.UUID
	ChannelID    *uuid.UUID
	AuthorID     uuid.UUID
	Content      string
	ReplyToID    *int64
	ScheduledFor time.Time
	Status       string
	CreatedAt    time.Time
	AttemptCount int

	// The payload a live send would carry. Before migration 033 a scheduled
	// message could hold none of it, which is why delivery could not go through
	// the real send path.
	MentionUserIDs []uuid.UUID
	StickerID      *uuid.UUID
	Attachments    []SendAttachment
}

// SendAttachment is one already-uploaded file to replay into a delivery.
//
// The bytes are written to storage at schedule time and only this metadata is
// kept on the row: parking a 50MB blob in Postgres for every pending message was
// rejected. The JSON tags are the on-disk contract for
// scheduled_messages.attachments_json.
type SendAttachment struct {
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
}

// ScheduledMessageInput is everything ScheduleMessage persists.
//
// It is a struct rather than a positional argument list because the column set
// grew past the point where a caller could get the order right by reading the
// call site — the previous six-argument form already mixed two nullable UUID
// pointers with a nullable int64.
type ScheduledMessageInput struct {
	RoomID         *uuid.UUID
	ChannelID      *uuid.UUID
	AuthorID       uuid.UUID
	Content        string
	ReplyToID      *int64
	ScheduledFor   time.Time
	MentionUserIDs []uuid.UUID
	StickerID      *uuid.UUID
	Attachments    []SendAttachment
}

// InsertScheduledMessage creates a pending scheduled message and returns its
// generated id and created_at.
func (r *Repository) InsertScheduledMessage(ctx context.Context, in ScheduledMessageInput) (int64, time.Time, error) {
	attachments, err := marshalAttachments(in.Attachments)
	if err != nil {
		return 0, time.Time{}, err
	}
	mentions := in.MentionUserIDs
	if mentions == nil {
		// The column is NOT NULL DEFAULT '{}'; a nil slice would encode as SQL
		// NULL and violate it.
		mentions = []uuid.UUID{}
	}

	var id int64
	var createdAt time.Time
	err = r.pool.QueryRow(ctx,
		`INSERT INTO scheduled_messages
		     (room_id, channel_id, author_id, content, reply_to_id, scheduled_for,
		      mention_user_ids, sticker_id, attachments_json)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 RETURNING id, created_at`,
		in.RoomID, in.ChannelID, in.AuthorID, in.Content, in.ReplyToID, in.ScheduledFor,
		mentions, in.StickerID, attachments,
	).Scan(&id, &createdAt)
	return id, createdAt, err
}

// marshalAttachments encodes an attachment list for attachments_json, returning
// nil (SQL NULL) for an empty list so an untouched row stays untouched.
func marshalAttachments(atts []SendAttachment) ([]byte, error) {
	if len(atts) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(atts)
	if err != nil {
		return nil, fmt.Errorf("encode scheduled attachments: %w", err)
	}
	return b, nil
}

// unmarshalAttachments decodes attachments_json. A NULL or empty column yields
// no attachments, not an error.
func unmarshalAttachments(raw []byte) ([]SendAttachment, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []SendAttachment
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode scheduled attachments: %w", err)
	}
	return out, nil
}

// ListScheduledMessages returns the author's pending scheduled messages, optionally
// filtered to a room or channel (room takes precedence if both are set), ordered by
// scheduled_for ascending.
//
// A scan failure is returned, not skipped: silently dropping the row turns a
// schema mismatch into "you have no scheduled messages", which is the hardest
// possible way to notice one.
func (r *Repository) ListScheduledMessages(ctx context.Context, authorID uuid.UUID, roomID, channelID *uuid.UUID) ([]ScheduledMessageRow, error) {
	query := `SELECT id, room_id, channel_id, content, reply_to_id, scheduled_for, status, created_at,
	                 mention_user_ids, sticker_id, attachments_json
			  FROM scheduled_messages WHERE author_id = $1 AND status = 'pending'`
	args := []interface{}{authorID}

	if roomID != nil {
		query += " AND room_id = $2"
		args = append(args, *roomID)
	} else if channelID != nil {
		query += " AND channel_id = $2"
		args = append(args, *channelID)
	}

	query += " ORDER BY scheduled_for ASC"

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []ScheduledMessageRow
	for rows.Next() {
		var row ScheduledMessageRow
		var attachments []byte
		if err := rows.Scan(&row.ID, &row.RoomID, &row.ChannelID, &row.Content, &row.ReplyToID,
			&row.ScheduledFor, &row.Status, &row.CreatedAt,
			&row.MentionUserIDs, &row.StickerID, &attachments); err != nil {
			return nil, fmt.Errorf("scan scheduled message: %w", err)
		}
		if row.Attachments, err = unmarshalAttachments(attachments); err != nil {
			return nil, err
		}
		row.AuthorID = authorID
		result = append(result, row)
	}
	return result, rows.Err()
}

// UpdateScheduledMessage edits the content and scheduled time of a pending message
// owned by authorID; it affects no rows (and returns nil) if the message is not
// pending or not owned by the author.
func (r *Repository) UpdateScheduledMessage(ctx context.Context, id int64, authorID string, content string, scheduledFor time.Time) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE scheduled_messages SET content = $2, scheduled_for = $3, updated_at = NOW()
		 WHERE id = $1 AND author_id = $4 AND status = 'pending'`,
		id, content, scheduledFor, authorID)
	return err
}

// CancelScheduledMessage marks a pending message owned by authorID as 'cancelled';
// a no-op if it is not pending or not owned by the author.
func (r *Repository) CancelScheduledMessage(ctx context.Context, id int64, authorID string) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE scheduled_messages SET status = 'cancelled', updated_at = NOW()
		 WHERE id = $1 AND author_id = $2 AND status = 'pending'`,
		id, authorID)
	return err
}

// ClaimNextScheduledMessage atomically claims the oldest due pending message for
// delivery: it selects with FOR UPDATE SKIP LOCKED (so concurrent workers never
// grab the same row), flips status to 'processing', stamps processing_started_at,
// and increments attempt_count. Returns (nil, nil) when nothing is due.
func (r *Repository) ClaimNextScheduledMessage(ctx context.Context) (*ScheduledMessageRow, error) {
	var row ScheduledMessageRow
	var attachments []byte
	err := r.pool.QueryRow(ctx, `
		WITH next_job AS (
			SELECT id
			FROM scheduled_messages
			WHERE status = 'pending' AND scheduled_for <= NOW()
			ORDER BY scheduled_for
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE scheduled_messages sm
		SET status = 'processing', processing_started_at = NOW(),
		    attempt_count = sm.attempt_count + 1, updated_at = NOW()
		FROM next_job
		WHERE sm.id = next_job.id
		RETURNING sm.id, sm.room_id, sm.channel_id, sm.author_id, sm.content, sm.reply_to_id,
		          sm.attempt_count, sm.mention_user_ids, sm.sticker_id, sm.attachments_json
	`).Scan(&row.ID, &row.RoomID, &row.ChannelID, &row.AuthorID, &row.Content, &row.ReplyToID,
		&row.AttemptCount, &row.MentionUserIDs, &row.StickerID, &attachments)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row.Attachments, err = unmarshalAttachments(attachments); err != nil {
		return nil, err
	}
	return &row, nil
}

// MarkScheduledSent marks a claimed message as 'sent' and clears
// processing_started_at, completing its lifecycle.
func (r *Repository) MarkScheduledSent(ctx context.Context, id int64) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE scheduled_messages SET status = 'sent', processing_started_at = NULL, updated_at = NOW() WHERE id = $1`, id)
	return err
}

// MarkScheduledFailed records a delivery failure. When retry is true the row goes
// back to 'pending' for another attempt unless attempt_count has reached
// maxAttempts, in which case it becomes 'failed'; when retry is false it is marked
// 'failed' outright. It always stores lastErr and clears processing_started_at.
func (r *Repository) MarkScheduledFailed(ctx context.Context, id int64, lastErr string, retry bool, maxAttempts int) error {
	if retry {
		_, err := r.pool.Exec(ctx, `
			UPDATE scheduled_messages
			SET status = CASE WHEN attempt_count >= $3 THEN 'failed' ELSE 'pending' END,
			    last_error = $2, processing_started_at = NULL, updated_at = NOW()
			WHERE id = $1`, id, lastErr, maxAttempts)
		return err
	}
	_, err := r.pool.Exec(ctx,
		`UPDATE scheduled_messages SET status = 'failed', last_error = $2, processing_started_at = NULL, updated_at = NOW() WHERE id = $1`,
		id, lastErr)
	return err
}

// RecoverStuckScheduledMessages resets messages that have been stuck in
// 'processing' longer than olderThan (e.g. a worker crashed mid-delivery) back to
// 'pending' so they get retried, and returns how many were recovered.
func (r *Repository) RecoverStuckScheduledMessages(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE scheduled_messages
		SET status = 'pending', processing_started_at = NULL, updated_at = NOW()
		WHERE status = 'processing' AND processing_started_at < NOW() - $1::interval`,
		olderThan)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// InsertRoomMessage inserts a delivered scheduled message into a room, using ON
// CONFLICT (id) DO NOTHING so a retry after a partial delivery is idempotent.
func (r *Repository) InsertRoomMessage(ctx context.Context, id int64, roomID, authorID uuid.UUID, content string, createdAt time.Time, replyToID *int64, stickerID *uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO messages (id, room_id, author_id, content, created_at, reply_to_id, sticker_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`,
		id, roomID, authorID, content, createdAt, replyToID, stickerID)
	return err
}

// InsertDMMessage inserts a delivered scheduled message into a DM channel,
// idempotent via ON CONFLICT (id) DO NOTHING.
func (r *Repository) InsertDMMessage(ctx context.Context, id int64, channelID, authorID uuid.UUID, content string, createdAt time.Time, replyToID *int64, stickerID *uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO dm_messages (id, channel_id, author_id, content, created_at, reply_to_id, sticker_id)
		 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT (id) DO NOTHING`,
		id, channelID, authorID, content, createdAt, replyToID, stickerID)
	return err
}

// InsertMessageAttachments writes the attachment rows for a delivered message.
//
// scope selects the table, mirroring the polymorphism the rest of the scheduled
// path already carries: "room" writes message_attachments, anything else writes
// dm_message_attachments. Re-delivery after a partial failure re-runs this, so it
// deletes first rather than accumulating duplicates — the attachment tables have
// no natural key to conflict on.
func (r *Repository) InsertMessageAttachments(ctx context.Context, messageID int64, scope string, atts []SendAttachment) error {
	table := "dm_message_attachments"
	if scope == "room" {
		table = "message_attachments"
	}
	if _, err := r.pool.Exec(ctx, `DELETE FROM `+table+` WHERE message_id = $1`, messageID); err != nil {
		return fmt.Errorf("clear attachments for message %d: %w", messageID, err)
	}
	if len(atts) == 0 {
		return nil
	}
	for _, a := range atts {
		_, err := r.pool.Exec(ctx,
			`INSERT INTO `+table+` (message_id, url, filename, content_type, size, width, height)
			 VALUES ($1,$2,$3,$4,$5,$6,$7)`,
			messageID, a.URL, a.Filename, a.ContentType, a.Size, nullableInt(a.Width), nullableInt(a.Height))
		if err != nil {
			return fmt.Errorf("insert attachment for message %d: %w", messageID, err)
		}
	}
	return nil
}

// nullableInt maps a zero dimension to SQL NULL, since 0 pixels means "unknown"
// rather than "zero-sized" in the attachment tables.
func nullableInt(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

// DMParticipants returns the user ids in a DM channel, which is who a delivered
// DM has to be announced to.
func (r *Repository) DMParticipants(ctx context.Context, channelID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `SELECT user_id FROM dm_participants WHERE channel_id = $1`, channelID)
	if err != nil {
		return nil, fmt.Errorf("list dm participants: %w", err)
	}
	defer rows.Close()

	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan dm participant: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// CanAuthorPostDM reports whether authorID may still post into a DM channel:
// they must be a participant and neither party may have blocked the other.
//
// This is the DM half of the authorization a scheduled delivery has to redo.
// Nothing about a DM is static — the recipient can block the sender in the
// window between scheduling and delivery — so the check has to happen at
// delivery time, not at schedule time.
func (r *Repository) CanAuthorPostDM(ctx context.Context, channelID, authorID uuid.UUID) (bool, error) {
	var ok bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM dm_participants p
			WHERE p.channel_id = $1 AND p.user_id = $2
		) AND NOT EXISTS(
			SELECT 1
			FROM dm_participants other
			JOIN blocked_users b
			  ON (b.blocker_id = other.user_id AND b.blocked_id = $2)
			  OR (b.blocker_id = $2 AND b.blocked_id = other.user_id)
			WHERE other.channel_id = $1 AND other.user_id <> $2
		)`, channelID, authorID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check dm post eligibility: %w", err)
	}
	return ok, nil
}

// GetOrSetScheduledMessageID assigns newMsgID as the scheduled row's
// sent_message_id only if none is set yet (COALESCE), and returns the effective id.
// This makes delivery idempotent: a retry reuses the id chosen on the first
// attempt instead of allocating a duplicate message.
func (r *Repository) GetOrSetScheduledMessageID(ctx context.Context, scheduledID, newMsgID int64) (int64, error) {
	var id int64
	err := r.pool.QueryRow(ctx, `
		UPDATE scheduled_messages
		SET sent_message_id = COALESCE(sent_message_id, $2)
		WHERE id = $1
		RETURNING sent_message_id`, scheduledID, newMsgID).Scan(&id)
	return id, err
}

// BookmarkRow is a saved-message bookmark; RoomID/ChannelID record where the
// bookmarked message lives.
type BookmarkRow struct {
	ID        uuid.UUID
	MessageID int64
	RoomID    *uuid.UUID
	ChannelID *uuid.UUID
	Note      string
	Tags      []string
	CreatedAt time.Time

	SnapshotContent   string
	SnapshotAuthorID  *uuid.UUID
	SnapshotCreatedAt *time.Time
	SourceDeleted     bool
}

// BookmarkSnapshot is the server-resolved location and content of a message the
// caller is allowed to bookmark. It is produced by LoadMessageForBookmark, never
// taken from the request.
type BookmarkSnapshot struct {
	RoomID    *uuid.UUID
	ChannelID *uuid.UUID
	Content   string
	AuthorID  uuid.UUID
	CreatedAt time.Time
}

// LoadMessageForBookmark resolves a message the caller can actually see and
// returns the snapshot to store. It looks in room messages (gated on membership)
// and then DM messages (gated on participation), returning pgx.ErrNoRows when
// neither matches.
//
// This is the authorization boundary for bookmarking: the request's message id is
// attacker-controlled, so the room/channel it belongs to must be derived here
// rather than believed. Without it, storing a content snapshot would turn
// SaveBookmark into a read primitive for arbitrary message ids.
func (r *Repository) LoadMessageForBookmark(ctx context.Context, userID uuid.UUID, messageID int64) (BookmarkSnapshot, error) {
	var snap BookmarkSnapshot

	err := r.pool.QueryRow(ctx,
		`SELECT m.room_id, m.content, m.author_id, m.created_at
		   FROM messages m
		   JOIN channel_members mem ON mem.room_id = m.room_id AND mem.user_id = $1
		  WHERE m.id = $2 AND m.deleted_at IS NULL`,
		userID, messageID,
	).Scan(&snap.RoomID, &snap.Content, &snap.AuthorID, &snap.CreatedAt)
	if err == nil {
		return snap, nil
	}
	if err != pgx.ErrNoRows {
		return snap, err
	}

	err = r.pool.QueryRow(ctx,
		`SELECT m.channel_id, m.content, m.author_id, m.created_at
		   FROM dm_messages m
		   JOIN dm_participants p ON p.channel_id = m.channel_id AND p.user_id = $1
		  WHERE m.id = $2 AND m.deleted_at IS NULL`,
		userID, messageID,
	).Scan(&snap.ChannelID, &snap.Content, &snap.AuthorID, &snap.CreatedAt)
	if err != nil {
		return snap, err
	}
	return snap, nil
}

// UpsertBookmark creates or updates the user's bookmark for a message (unique per
// user+message): on conflict it overwrites note, tags, and the stored snapshot, so
// re-saving refreshes the copy. Returns the bookmark id and created_at.
func (r *Repository) UpsertBookmark(ctx context.Context, userID uuid.UUID, messageID int64, snap BookmarkSnapshot, note string, tags []string) (uuid.UUID, time.Time, error) {
	var id uuid.UUID
	var createdAt time.Time
	err := r.pool.QueryRow(ctx,
		`INSERT INTO bookmarks (user_id, message_id, room_id, channel_id, note, tags,
		                        snapshot_content, snapshot_author_id, snapshot_created_at)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		 ON CONFLICT (user_id, message_id) DO UPDATE SET
		     note = $5, tags = $6,
		     snapshot_content = $7, snapshot_author_id = $8, snapshot_created_at = $9
		 RETURNING id, created_at`,
		userID, messageID, snap.RoomID, snap.ChannelID, note, tags,
		snap.Content, snap.AuthorID, snap.CreatedAt,
	).Scan(&id, &createdAt)
	return id, createdAt, err
}

// DeleteBookmark removes the user's bookmark for a message; a no-op if none exists.
func (r *Repository) DeleteBookmark(ctx context.Context, userID uuid.UUID, messageID int64) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM bookmarks WHERE user_id = $1 AND message_id = $2`, userID, messageID)
	return err
}

// BookmarkFilter narrows and pages a bookmark listing. Tags matches any overlap,
// Query is full-text over the snapshot and the note, and CursorTS/CursorID are the
// keyset position from the previous page.
type BookmarkFilter struct {
	Tags     []string
	Query    string
	CursorTS *time.Time
	CursorID *uuid.UUID
	Limit    int
}

// ListBookmarks returns the user's bookmarks newest-first. SourceDeleted is
// computed per row by probing for the still-live source message, so a bookmark
// whose message was deleted still renders from its snapshot.
//
// Paging is keyset on (created_at, id) rather than LIMIT/OFFSET: bookmarks.id is a
// random UUID and therefore not orderable by itself, and offsets skip or repeat
// rows when a concurrent insert shifts the window.
func (r *Repository) ListBookmarks(ctx context.Context, userID uuid.UUID, f BookmarkFilter) ([]BookmarkRow, error) {
	query := `SELECT b.id, b.message_id, b.room_id, b.channel_id, b.note, b.tags, b.created_at,
	                 b.snapshot_content, b.snapshot_author_id, b.snapshot_created_at,
	                 NOT (
	                     EXISTS (SELECT 1 FROM messages m
	                              WHERE m.id = b.message_id AND m.deleted_at IS NULL)
	                  OR EXISTS (SELECT 1 FROM dm_messages d
	                              WHERE d.id = b.message_id AND d.deleted_at IS NULL)
	                 ) AS source_deleted
	            FROM bookmarks b WHERE b.user_id = $1`
	args := []interface{}{userID}
	argIdx := 2

	if len(f.Tags) > 0 {
		query += fmt.Sprintf(" AND b.tags && $%d", argIdx)
		args = append(args, f.Tags)
		argIdx++
	}

	if f.Query != "" {
		query += fmt.Sprintf(" AND b.search_vector @@ plainto_tsquery('simple', $%d)", argIdx)
		args = append(args, f.Query)
		argIdx++
	}

	if f.CursorTS != nil && f.CursorID != nil {
		query += fmt.Sprintf(" AND (b.created_at, b.id) < ($%d, $%d)", argIdx, argIdx+1)
		args = append(args, *f.CursorTS, *f.CursorID)
		argIdx += 2
	}

	query += fmt.Sprintf(" ORDER BY b.created_at DESC, b.id DESC LIMIT $%d", argIdx)
	args = append(args, f.Limit)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []BookmarkRow
	for rows.Next() {
		var row BookmarkRow
		if err := rows.Scan(&row.ID, &row.MessageID, &row.RoomID, &row.ChannelID, &row.Note,
			&row.Tags, &row.CreatedAt, &row.SnapshotContent, &row.SnapshotAuthorID,
			&row.SnapshotCreatedAt, &row.SourceDeleted); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// EditHistoryRow is one prior version of an edited message; Version is the
// monotonically increasing revision number.
type EditHistoryRow struct {
	ID              uuid.UUID
	PreviousContent string
	EditedAt        time.Time
	Version         int
}

// InsertEditHistory appends a message's previous content as the next version
// (max(version)+1, starting at 1) so edits form an ordered history.
func (r *Repository) InsertEditHistory(ctx context.Context, messageID int64, content string) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO message_edits (message_id, previous_content, version)
		 VALUES ($1, $2, COALESCE((SELECT MAX(version) FROM message_edits WHERE message_id = $1), 0) + 1)`,
		messageID, content)
	return err
}

// IncrementEditCount bumps the message's edit_count (treating NULL as 0).
func (r *Repository) IncrementEditCount(ctx context.Context, messageID int64) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE messages SET edit_count = COALESCE(edit_count, 0) + 1 WHERE id = $1`, messageID)
	return err
}

// ListEditHistory returns a message's edit history newest-version-first. Rows that
// fail to scan are skipped.
func (r *Repository) ListEditHistory(ctx context.Context, messageID int64) ([]EditHistoryRow, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT id, previous_content, edited_at, version FROM message_edits
		 WHERE message_id = $1 ORDER BY version DESC`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []EditHistoryRow
	for rows.Next() {
		var row EditHistoryRow
		if err := rows.Scan(&row.ID, &row.PreviousContent, &row.EditedAt, &row.Version); err != nil {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

// PollRow is a poll's stored state. CorrectOption/Explanation are set only for
// quiz-type polls; CloseDate is nil for polls with no auto-close.
type PollRow struct {
	ID             uuid.UUID
	MessageID      int64
	RoomID         *uuid.UUID
	ChannelID      *uuid.UUID
	CreatorID      uuid.UUID
	Question       string
	PollType       int
	IsAnonymous    bool
	AllowsMultiple bool
	CorrectOption  *int
	Explanation    *string
	CloseDate      *time.Time
	IsClosed       bool
	TotalVoters    int
}

// PollOptionRow is one poll option with its cached vote tally.
type PollOptionRow struct {
	OptionID  int
	Text      string
	VoteCount int
}

// InsertPollTx inserts the poll header within tx (options are inserted separately
// via InsertPollOptionTx). closeDate may be nil for a poll that never auto-closes.
func (r *Repository) InsertPollTx(ctx context.Context, tx pgx.Tx, pollID uuid.UUID, msgID int64, roomID, channelID *uuid.UUID, creatorID uuid.UUID, question string, pollType int, isAnonymous, allowsMultiple bool, correctOption int, explanation string, closeDate *time.Time) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO polls (id, message_id, room_id, channel_id, creator_id, question, poll_type,
		 is_anonymous, allows_multiple, correct_option, explanation, close_date)
		 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		pollID, msgID, roomID, channelID, creatorID, question, pollType,
		isAnonymous, allowsMultiple, correctOption, explanation, closeDate)
	return err
}

// InsertPollOptionTx inserts one poll option (identified by optionID) within tx.
func (r *Repository) InsertPollOptionTx(ctx context.Context, tx pgx.Tx, pollID uuid.UUID, optionID int, text string) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO poll_options (poll_id, option_id, text) VALUES ($1,$2,$3)`,
		pollID, optionID, text)
	return err
}

// InsertRoomMessageTx inserts a room message within tx, used to create the
// carrier message for a poll atomically with the poll rows.
func (r *Repository) InsertRoomMessageTx(ctx context.Context, tx pgx.Tx, id int64, roomID, authorID uuid.UUID, content string, createdAt time.Time) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO messages (id, room_id, author_id, content, created_at) VALUES ($1,$2,$3,$4,$5)`,
		id, roomID, authorID, content, createdAt)
	return err
}

// InsertDMMessageTx inserts a DM message within tx, the DM counterpart of
// InsertRoomMessageTx.
func (r *Repository) InsertDMMessageTx(ctx context.Context, tx pgx.Tx, id int64, channelID, authorID uuid.UUID, content string, createdAt time.Time) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO dm_messages (id, channel_id, author_id, content, created_at) VALUES ($1,$2,$3,$4,$5)`,
		id, channelID, authorID, content, createdAt)
	return err
}

// GetPollFlags reads just the is_closed and allows_multiple flags of a poll, used
// to validate a vote before opening a transaction.
func (r *Repository) GetPollFlags(ctx context.Context, pollID uuid.UUID) (isClosed, allowsMultiple bool, err error) {
	err = r.pool.QueryRow(ctx,
		`SELECT is_closed, allows_multiple FROM polls WHERE id = $1`, pollID).Scan(&isClosed, &allowsMultiple)
	return
}

// DeleteUserPollVotes removes a user's existing votes on a poll within tx, used to
// replace prior votes on single-choice polls before recording the new one.
func (r *Repository) DeleteUserPollVotes(ctx context.Context, tx pgx.Tx, pollID, userID uuid.UUID) error {
	_, err := tx.Exec(ctx, `DELETE FROM poll_votes WHERE poll_id = $1 AND user_id = $2`, pollID, userID)
	return err
}

// InsertPollVoteTx records a single vote within tx, using ON CONFLICT DO NOTHING so
// re-voting the same option is idempotent.
func (r *Repository) InsertPollVoteTx(ctx context.Context, tx pgx.Tx, pollID, userID uuid.UUID, optionID int32) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO poll_votes (poll_id, user_id, option_id) VALUES ($1,$2,$3)
		 ON CONFLICT DO NOTHING`, pollID, userID, optionID)
	return err
}

// RecalcPollCountsTx recomputes, within tx, each option's vote_count and the poll's
// total_voters (distinct voters) from the poll_votes table, keeping the cached
// tallies consistent after votes change.
func (r *Repository) RecalcPollCountsTx(ctx context.Context, tx pgx.Tx, pollID uuid.UUID) error {
	_, err := tx.Exec(ctx,
		`UPDATE poll_options SET vote_count = (SELECT COUNT(*) FROM poll_votes WHERE poll_id = poll_options.poll_id AND option_id = poll_options.option_id) WHERE poll_id = $1`, pollID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx,
		`UPDATE polls SET total_voters = (SELECT COUNT(DISTINCT user_id) FROM poll_votes WHERE poll_id = $1) WHERE id = $1`, pollID)
	return err
}

// LoadPoll returns a poll's header, its options ordered by option_id, and the
// option IDs the given user voted for (empty if none). The header query error is
// returned; option/vote scan failures are skipped rather than fatal.
func (r *Repository) LoadPoll(ctx context.Context, pollID, userID uuid.UUID) (*PollRow, []PollOptionRow, []int, error) {
	var poll PollRow
	err := r.pool.QueryRow(ctx,
		`SELECT question, poll_type, is_anonymous, allows_multiple, correct_option,
		 explanation, close_date, is_closed, total_voters
		 FROM polls WHERE id = $1`, pollID,
	).Scan(&poll.Question, &poll.PollType, &poll.IsAnonymous, &poll.AllowsMultiple,
		&poll.CorrectOption, &poll.Explanation, &poll.CloseDate, &poll.IsClosed, &poll.TotalVoters)
	if err != nil {
		return nil, nil, nil, err
	}
	poll.ID = pollID

	optRows, err := r.pool.Query(ctx,
		`SELECT option_id, text, vote_count FROM poll_options WHERE poll_id = $1 ORDER BY option_id`, pollID)
	if err != nil {
		return nil, nil, nil, err
	}
	defer optRows.Close()

	var options []PollOptionRow
	for optRows.Next() {
		var o PollOptionRow
		if err := optRows.Scan(&o.OptionID, &o.Text, &o.VoteCount); err != nil {
			continue
		}
		options = append(options, o)
	}

	var myVotes []int
	voteRows, _ := r.pool.Query(ctx,
		`SELECT option_id FROM poll_votes WHERE poll_id = $1 AND user_id = $2`, pollID, userID)
	if voteRows != nil {
		for voteRows.Next() {
			var optID int
			if voteRows.Scan(&optID) == nil {
				myVotes = append(myVotes, optID)
			}
		}
		voteRows.Close()
	}

	return &poll, options, myVotes, nil
}

// ClosePoll marks a poll closed, but only if creatorID owns it; a no-op otherwise
// (so non-creators cannot close a poll).
func (r *Repository) ClosePoll(ctx context.Context, pollID uuid.UUID, creatorID string) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE polls SET is_closed = true WHERE id = $1 AND creator_id = $2`, pollID, creatorID)
	return err
}

// CloseExpiredPolls closes every open poll whose close_date has passed; called
// periodically by the scheduler loop.
func (r *Repository) CloseExpiredPolls(ctx context.Context) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE polls SET is_closed = true WHERE is_closed = false AND close_date IS NOT NULL AND close_date <= NOW()`)
	return err
}

// DraftRow is a saved message draft scoped to a room or DM channel.
type DraftRow struct {
	RoomID    *uuid.UUID
	ChannelID *uuid.UUID
	Content   string
	ReplyToID *int64
	UpdatedAt time.Time
}

// UpsertDraft saves or replaces the user's draft for a room/channel. Because
// room_id/channel_id may be NULL, the conflict target COALESCEs them to a sentinel
// zero UUID so "no room" and "no channel" still form a unique key per user.
func (r *Repository) UpsertDraft(ctx context.Context, userID uuid.UUID, roomID, channelID *uuid.UUID, content string, replyToID *int64) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO drafts (user_id, room_id, channel_id, content, reply_to_message_id, updated_at)
		 VALUES ($1,$2,$3,$4,$5,NOW())
		 ON CONFLICT (user_id, COALESCE(room_id, '00000000-0000-0000-0000-000000000000'::uuid), COALESCE(channel_id, '00000000-0000-0000-0000-000000000000'::uuid))
		 DO UPDATE SET content = $4, reply_to_message_id = $5, updated_at = NOW()`,
		userID, roomID, channelID, content, replyToID)
	return err
}

// ListDrafts returns the user's non-empty drafts, newest-updated first (empty
// drafts are filtered out). Rows that fail to scan are skipped.
func (r *Repository) ListDrafts(ctx context.Context, userID uuid.UUID) ([]DraftRow, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT room_id, channel_id, content, reply_to_message_id, updated_at
		 FROM drafts WHERE user_id = $1 AND content != '' ORDER BY updated_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []DraftRow
	for rows.Next() {
		var row DraftRow
		if err := rows.Scan(&row.RoomID, &row.ChannelID, &row.Content, &row.ReplyToID, &row.UpdatedAt); err != nil {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

// DeleteDraft removes the user's draft for a room/channel, matching NULL scopes via
// the same COALESCE-to-sentinel scheme as UpsertDraft.
func (r *Repository) DeleteDraft(ctx context.Context, userID uuid.UUID, roomID, channelID *uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM drafts WHERE user_id = $1
		 AND COALESCE(room_id, '00000000-0000-0000-0000-000000000000'::uuid) = COALESCE($2, '00000000-0000-0000-0000-000000000000'::uuid)
		 AND COALESCE(channel_id, '00000000-0000-0000-0000-000000000000'::uuid) = COALESCE($3, '00000000-0000-0000-0000-000000000000'::uuid)`,
		userID, roomID, channelID)
	return err
}

// NotifOverrideRow is a per-user notification override at one scope.
//
// Exactly one of GuildID / RoomID / ChannelID identifies the scope, and all
// three nil is the user's global default -- the weakest layer of the precedence
// chain resolved by internal/push/notify. RoomID names a *guild channel*
// (migration 024 kept the column name); ChannelID names a DM channel.
//
// MuteUntil is nil when not muted; SuppressEveryone drops @everyone/@here pings
// without silencing the scope outright.
type NotifOverrideRow struct {
	GuildID          *uuid.UUID
	RoomID           *uuid.UUID
	ChannelID        *uuid.UUID
	OverrideLevel    string
	MuteUntil        *time.Time
	SuppressEveryone bool
}

// UpsertNotificationOverride saves or replaces the user's override for a guild
// channel or DM channel.
//
// It is the guild_id-unaware form kept for existing callers; it writes a NULL
// guild_id, which under the repaired unique key means "channel scope" (or, with
// both ids nil, the user's global default). Use UpsertNotificationOverrideScoped
// to write a guild-wide override.
func (r *Repository) UpsertNotificationOverride(ctx context.Context, userID uuid.UUID, roomID, channelID *uuid.UUID, level string, muteUntil *time.Time, suppress bool) error {
	return r.UpsertNotificationOverrideScoped(ctx, userID, nil, roomID, channelID, level, muteUntil, suppress)
}

// UpsertNotificationOverrideScoped saves or replaces the user's override at an
// explicit scope.
//
// The ON CONFLICT target must list the same four expressions, in the same order,
// as idx_notification_overrides_user_target (migration 037). guild_id is part of
// that key: without it, a user's override for guild A, their override for guild
// B and their global default all collapse onto one row and silently overwrite
// each other, because all three have room_id and channel_id NULL.
func (r *Repository) UpsertNotificationOverrideScoped(
	ctx context.Context,
	userID uuid.UUID,
	guildID, roomID, channelID *uuid.UUID,
	level string,
	muteUntil *time.Time,
	suppress bool,
) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO notification_overrides (user_id, guild_id, room_id, channel_id, override_level, mute_until, suppress_everyone)
		 VALUES ($1,$2,$3,$4,$5,$6,$7)
		 ON CONFLICT (user_id,
		              COALESCE(guild_id, '00000000-0000-0000-0000-000000000000'::uuid),
		              COALESCE(room_id, '00000000-0000-0000-0000-000000000000'::uuid),
		              COALESCE(channel_id, '00000000-0000-0000-0000-000000000000'::uuid))
		 DO UPDATE SET override_level = $5, mute_until = $6, suppress_everyone = $7`,
		userID, guildID, roomID, channelID, level, muteUntil, suppress)
	return err
}

// ListNotificationOverrides returns all of the user's notification overrides
// across every scope.
//
// override_level is nullable, so it is read through COALESCE rather than scanned
// into a string: a NULL would fail the scan and, because the old loop skipped
// unscannable rows, silently drop an override the user had actually set.
func (r *Repository) ListNotificationOverrides(ctx context.Context, userID uuid.UUID) ([]NotifOverrideRow, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT guild_id, room_id, channel_id,
		        COALESCE(override_level, 'default'), mute_until,
		        COALESCE(suppress_everyone, false)
		 FROM notification_overrides WHERE user_id = $1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []NotifOverrideRow
	for rows.Next() {
		var row NotifOverrideRow
		if err := rows.Scan(&row.GuildID, &row.RoomID, &row.ChannelID,
			&row.OverrideLevel, &row.MuteUntil, &row.SuppressEveryone); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

// GuildDefaultNotificationLevel returns a guild's default_notification_level,
// falling back to "all" for a guild with no settings row. It is the weakest
// layer of the precedence chain and the only one an operator, rather than the
// recipient, controls.
func (r *Repository) GuildDefaultNotificationLevel(ctx context.Context, guildID uuid.UUID) (string, error) {
	var level string
	err := r.pool.QueryRow(ctx,
		`SELECT COALESCE(default_notification_level, 'all') FROM guild_settings WHERE guild_id = $1`,
		guildID).Scan(&level)
	if err != nil {
		return "all", nil //nolint:nilerr // absent settings row means the default
	}
	return level, nil
}

// SetGuildDefaultNotificationLevel sets a guild's default notification level.
// Only 'all' and 'mentions' are accepted by the column's CHECK -- a guild may
// not default its members to silence.
func (r *Repository) SetGuildDefaultNotificationLevel(ctx context.Context, guildID uuid.UUID, level string) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO guild_settings (guild_id, default_notification_level) VALUES ($1, $2)
		 ON CONFLICT (guild_id) DO UPDATE SET default_notification_level = $2, updated_at = NOW()`,
		guildID, level)
	return err
}

// MediaAttachmentRow is one message attachment; Width/Height are nil for
// non-dimensioned files.
type MediaAttachmentRow struct {
	ID          uuid.UUID
	MessageID   int64
	URL         string
	Filename    string
	ContentType string
	Size        int64
	Width       *int
	Height      *int
	CreatedAt   time.Time
}

// ListChannelMedia returns attachments for a room or channel (exactly one of
// roomID/channelID must be non-nil, else an error), newest-first up to limit.
// mediaType>0 filters by kind: 1=image, 2=video, 3=other (by content_type).
func (r *Repository) ListChannelMedia(ctx context.Context, roomID, channelID *uuid.UUID, mediaType int, limit int) ([]MediaAttachmentRow, error) {
	var query string
	var args []interface{}

	if roomID != nil {
		query = `SELECT ma.id, ma.message_id, ma.url, ma.filename, ma.content_type, ma.size, ma.width, ma.height, ma.created_at
				 FROM message_attachments ma
				 JOIN messages m ON ma.message_id = m.id
				 WHERE m.room_id = $1 AND m.deleted_at IS NULL`
		args = []interface{}{*roomID}
	} else if channelID != nil {
		query = `SELECT dma.id, dma.message_id, dma.url, dma.filename, dma.content_type, dma.size, dma.width, dma.height, dma.created_at
				 FROM dm_message_attachments dma
				 JOIN dm_messages dm ON dma.message_id = dm.id
				 WHERE dm.channel_id = $1 AND dm.deleted_at IS NULL`
		args = []interface{}{*channelID}
	} else {
		return nil, fmt.Errorf("room_id or channel_id required")
	}

	if mediaType > 0 {
		switch mediaType {
		case 1:
			query += " AND content_type LIKE 'image/%'"
		case 2:
			query += " AND content_type LIKE 'video/%'"
		case 3:
			query += " AND content_type NOT LIKE 'image/%' AND content_type NOT LIKE 'video/%'"
		}
	}

	query += " ORDER BY created_at DESC LIMIT $2"
	args = append(args, limit)

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []MediaAttachmentRow
	for rows.Next() {
		var row MediaAttachmentRow
		if err := rows.Scan(&row.ID, &row.MessageID, &row.URL, &row.Filename, &row.ContentType, &row.Size, &row.Width, &row.Height, &row.CreatedAt); err != nil {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

// SetSlowMode sets a room's slow-mode interval (seconds); 0 disables slow mode.
func (r *Repository) SetSlowMode(ctx context.Context, roomID uuid.UUID, interval int32) error {
	_, err := r.pool.Exec(ctx, `UPDATE channels SET slow_mode_interval = $2 WHERE id = $1`, roomID, interval)
	return err
}

// SuppressLinkPreview flags a single link preview (identified by message + url_hash)
// as suppressed so it is no longer rendered.
func (r *Repository) SuppressLinkPreview(ctx context.Context, messageID int64, urlHash string) error {
	_, err := r.pool.Exec(ctx,
		`UPDATE message_link_previews SET suppressed = true WHERE message_id = $1 AND url_hash = $2`,
		messageID, urlHash)
	return err
}

// StickerPackRow is a sticker pack's metadata (its stickers are loaded separately).
type StickerPackRow struct {
	ID          uuid.UUID
	Name        string
	Description string
	CreatorID   uuid.UUID
}

// StickerRow is one sticker within a pack; FormatType encodes the asset format.
type StickerRow struct {
	ID         uuid.UUID
	PackID     uuid.UUID
	Name       string
	Tags       string
	FormatType int
	FileURL    string
	Width      int
	Height     int
}

// ListUserStickerPacks returns the sticker packs the user has added (joined via
// user_sticker_packs). Rows that fail to scan are skipped.
func (r *Repository) ListUserStickerPacks(ctx context.Context, userID uuid.UUID) ([]StickerPackRow, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT sp.id, sp.name, sp.description, sp.creator_id
		 FROM sticker_packs sp
		 JOIN user_sticker_packs usp ON sp.id = usp.pack_id
		 WHERE usp.user_id = $1`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []StickerPackRow
	for rows.Next() {
		var row StickerPackRow
		if err := rows.Scan(&row.ID, &row.Name, &row.Description, &row.CreatorID); err != nil {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

// ListStickersForPack returns all stickers in a pack; PackID is filled from the
// argument. Rows that fail to scan are skipped.
func (r *Repository) ListStickersForPack(ctx context.Context, packID uuid.UUID) ([]StickerRow, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT id, name, tags, format_type, file_url, width, height FROM stickers WHERE pack_id = $1`, packID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []StickerRow
	for rows.Next() {
		var row StickerRow
		row.PackID = packID
		if err := rows.Scan(&row.ID, &row.Name, &row.Tags, &row.FormatType, &row.FileURL, &row.Width, &row.Height); err != nil {
			continue
		}
		result = append(result, row)
	}
	return result, nil
}

// BeginTx starts a database transaction the caller must commit or roll back.
func (r *Repository) BeginTx(ctx context.Context) (pgx.Tx, error) {
	return r.pool.Begin(ctx)
}

// GetRoomSlowMode returns a room's slow-mode interval in seconds, treating a NULL
// column as 0 (disabled).
func (r *Repository) GetRoomSlowMode(ctx context.Context, roomID uuid.UUID) (int, error) {
	var interval int
	err := r.pool.QueryRow(ctx,
		`SELECT COALESCE(slow_mode_interval, 0) FROM channels WHERE id = $1`, roomID).Scan(&interval)
	return interval, err
}
