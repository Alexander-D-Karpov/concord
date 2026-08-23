package chat

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/messaging"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/editing"
	unfurl "github.com/Alexander-D-Karpov/concord/internal/messaging/linkpreview"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/media"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/message"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Message is a room (channel) message in this package's domain shape. ID is an
// int64 Snowflake whose embedded timestamp also drives CreatedAt. EditedAt and
// DeletedAt are nil until the message is edited or soft-deleted; the Forward*
// and Reply* fields carry optional forward/reply metadata. It converts to and
// from the shared messaging.Message via toCore/fromCore.
type Message struct {
	ID          int64
	RoomID      uuid.UUID
	AuthorID    uuid.UUID
	Content     string
	CreatedAt   time.Time
	EditedAt    *time.Time
	DeletedAt   *time.Time
	ReplyToID   *int64
	ReplyCount  int32
	Pinned      bool
	Reactions   []Reaction
	Attachments []Attachment
	Mentions    []uuid.UUID

	// LinkPreviews is populated by the service's read paths, not by the
	// repository: previews live in their own tables owned by the unfurl package,
	// and threading them through message.Core would put another package's schema
	// into this one's select list.
	LinkPreviews []unfurl.CacheRow

	ForwardFromUserID   *uuid.UUID
	ForwardFromUserName *string
	ForwardFromRoomID   *uuid.UUID
	ForwardFromMsgID    *int64
	ForwardOriginalTS   *time.Time
	MediaGroupID        *string
	ReplyQuotedContent  *string
	ReplyMentionAuthor  bool
	EditCount           int32
}

// Reaction is a single emoji reaction by one user on a message. The
// (MessageID, UserID, Emoji) triple is unique, so a user can react with a given
// emoji at most once.
type Reaction struct {
	ID        uuid.UUID
	MessageID int64
	UserID    uuid.UUID
	Emoji     string
	CreatedAt time.Time
}

// Attachment is a stored file (image, etc.) linked to a message. Width and
// Height are zero for non-image content.
type Attachment struct {
	ID          uuid.UUID
	MessageID   int64
	URL         string
	Filename    string
	ContentType string
	Size        int64
	Width       int
	Height      int
	CreatedAt   time.Time
}

// Repository is the persistence layer for room messages. Most operations are
// delegated to a shared message.Core configured for the room surface; this type
// adds room-specific concerns (Snowflake IDs, mention rows, slow-mode lookups).
type Repository struct {
	pool      *pgxpool.Pool
	snowflake *infra.SnowflakeGenerator
	core      *message.Core
}

// NewRepository builds a room-message Repository, wiring a message.Core with the
// room table layout (messages/attachments/reactions/mentions/pins) and the media
// indexer and edit recorder used inside the core's write transactions.
func NewRepository(pool *pgxpool.Pool, snowflake *infra.SnowflakeGenerator) *Repository {
	idx := media.NewIndexer()
	rec := editing.NewRecorder()
	spec := message.TableSpec{
		Surface:            messaging.SurfaceRoom,
		Messages:           "messages",
		Attachments:        "message_attachments",
		Reactions:          "message_reactions",
		Mentions:           "message_mentions",
		Pinned:             "pinned_messages",
		PinnedFK:           "room_id",
		ScopeColumn:        "room_id",
		ForwardScopeColumn: "forwarded_from_room_id",
		MaxAttachments:     MaxAttachmentsPerMessage,
		MediaInsert:        idx.InsertRoomTx,
		RecordEdit:         rec.RecordRoom,
	}
	return &Repository{pool: pool, snowflake: snowflake, core: message.NewCore(pool, spec)}
}

// toCore projects a package Message onto the shared messaging.Message the
// message.Core operates on, tagging it with the room surface and moving RoomID
// into the surface-generic scope pointer.
func toCore(m *Message) *messaging.Message {
	rid := m.RoomID
	core := &messaging.Message{
		ID:                  m.ID,
		Surface:             messaging.SurfaceRoom,
		RoomID:              &rid,
		AuthorID:            m.AuthorID,
		Content:             m.Content,
		CreatedAt:           m.CreatedAt,
		EditedAt:            m.EditedAt,
		DeletedAt:           m.DeletedAt,
		ReplyToID:           m.ReplyToID,
		ReplyCount:          m.ReplyCount,
		ReplyQuotedContent:  m.ReplyQuotedContent,
		ReplyMentionAuthor:  m.ReplyMentionAuthor,
		Pinned:              m.Pinned,
		EditCount:           m.EditCount,
		ForwardFromUserID:   m.ForwardFromUserID,
		ForwardFromUserName: m.ForwardFromUserName,
		ForwardFromRoomID:   m.ForwardFromRoomID,
		ForwardFromMsgID:    m.ForwardFromMsgID,
		ForwardOriginalTS:   m.ForwardOriginalTS,
		MediaGroupID:        m.MediaGroupID,
		Mentions:            m.Mentions,
	}
	for _, a := range m.Attachments {
		core.Attachments = append(core.Attachments, messaging.Attachment(a))
	}
	for _, r := range m.Reactions {
		core.Reactions = append(core.Reactions, messaging.Reaction(r))
	}
	return core
}

// fromCore is the inverse of toCore, rebuilding a package Message from a core
// result and flattening the scope pointer back into RoomID (nil scope yields the
// zero UUID).
func fromCore(c *messaging.Message) *Message {
	m := &Message{
		ID:                  c.ID,
		AuthorID:            c.AuthorID,
		Content:             c.Content,
		CreatedAt:           c.CreatedAt,
		EditedAt:            c.EditedAt,
		DeletedAt:           c.DeletedAt,
		ReplyToID:           c.ReplyToID,
		ReplyCount:          c.ReplyCount,
		Pinned:              c.Pinned,
		Mentions:            c.Mentions,
		ForwardFromUserID:   c.ForwardFromUserID,
		ForwardFromUserName: c.ForwardFromUserName,
		ForwardFromRoomID:   c.ForwardFromRoomID,
		ForwardFromMsgID:    c.ForwardFromMsgID,
		ForwardOriginalTS:   c.ForwardOriginalTS,
		MediaGroupID:        c.MediaGroupID,
		ReplyQuotedContent:  c.ReplyQuotedContent,
		ReplyMentionAuthor:  c.ReplyMentionAuthor,
		EditCount:           c.EditCount,
	}
	if c.RoomID != nil {
		m.RoomID = *c.RoomID
	}
	for _, a := range c.Attachments {
		m.Attachments = append(m.Attachments, Attachment(a))
	}
	for _, r := range c.Reactions {
		m.Reactions = append(m.Reactions, Reaction(r))
	}
	return m
}

// Create inserts a message and its attachments in one core transaction.
// It generates a Snowflake ID when none is set and derives CreatedAt from that
// ID's embedded timestamp (not the DB clock), then copies the core-assigned
// attachment IDs/timestamps back onto msg.
func (r *Repository) Create(ctx context.Context, msg *Message) error {
	if msg.ID == 0 {
		msg.ID = r.snowflake.Generate()
	}
	msg.CreatedAt = r.snowflake.ExtractTimestamp(msg.ID)

	core := toCore(msg)
	if err := r.core.Create(ctx, core); err != nil {
		return err
	}
	for i := range core.Attachments {
		msg.Attachments[i].ID = core.Attachments[i].ID
		msg.Attachments[i].MessageID = core.Attachments[i].MessageID
		msg.Attachments[i].CreatedAt = core.Attachments[i].CreatedAt
	}
	return nil
}

// GetByID loads a single message with its attachments, reactions, and mentions.
// It does not filter by room; callers that need room scoping compare RoomID
// themselves.
func (r *Repository) GetByID(ctx context.Context, id int64) (*Message, error) {
	c, err := r.core.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return fromCore(c), nil
}

// ListByRoom returns a page of a room's messages, using beforeID/afterID as
// exclusive Snowflake cursors for backward/forward paging. limit is clamped to
// (0,100] and defaults to 50; results come back in ascending ID order.
func (r *Repository) ListByRoom(ctx context.Context, roomID uuid.UUID, beforeID, afterID *int64, limit int) ([]*Message, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	cs, err := r.core.List(ctx, roomID, beforeID, afterID, limit, true)
	if err != nil {
		return nil, err
	}
	out := make([]*Message, len(cs))
	for i, c := range cs {
		out[i] = fromCore(c)
	}
	return out, nil
}

// Update applies an edit to a message and refreshes msg.EditedAt/EditCount from
// the result. The *editing.Recorder argument is intentionally ignored: the
// previous-content snapshot is recorded inside the core's edit transaction (via
// the RecordEdit hook configured in NewRepository), so passing a recorder here
// would double-record.
func (r *Repository) Update(ctx context.Context, msg *Message, _ *editing.Recorder) error {
	core := toCore(msg)
	if err := r.core.Edit(ctx, core); err != nil {
		return err
	}
	msg.EditedAt = core.EditedAt
	msg.EditCount = core.EditCount
	return nil
}

// SoftDelete marks a message deleted (sets deleted_at) without removing the row,
// so history and reply chains stay intact.
func (r *Repository) SoftDelete(ctx context.Context, id int64) error {
	return r.core.SoftDelete(ctx, id)
}

// AddReaction records one user's emoji reaction and returns it. The underlying
// insert is idempotent on (message, user, emoji); the concrete duplicate/error
// semantics are defined by message.Core.
func (r *Repository) AddReaction(ctx context.Context, messageID int64, userID uuid.UUID, emoji string) (*Reaction, error) {
	cr, err := r.core.AddReaction(ctx, messageID, userID, emoji)
	if err != nil {
		return nil, err
	}
	out := Reaction(*cr)
	return &out, nil
}

// RemoveReaction deletes a user's emoji reaction and returns the removed
// reaction's ID so callers can broadcast the removal.
func (r *Repository) RemoveReaction(ctx context.Context, messageID int64, userID uuid.UUID, emoji string) (uuid.UUID, error) {
	return r.core.RemoveReaction(ctx, messageID, userID, emoji)
}

// PinMessage pins a message in a room, recording who pinned it. The pin lives in
// a separate pinned-messages table keyed by room, not on the message row.
func (r *Repository) PinMessage(ctx context.Context, roomID uuid.UUID, messageID int64, pinnedBy uuid.UUID) error {
	return r.core.Pin(ctx, roomID, messageID, pinnedBy)
}

// UnpinMessage removes a room's pin for the given message.
func (r *Repository) UnpinMessage(ctx context.Context, roomID uuid.UUID, messageID int64) error {
	return r.core.Unpin(ctx, roomID, messageID)
}

// ListPinnedMessages returns a room's pinned messages, newest pin first.
func (r *Repository) ListPinnedMessages(ctx context.Context, roomID uuid.UUID) ([]*Message, error) {
	cs, err := r.core.ListPinned(ctx, roomID, false)
	if err != nil {
		return nil, err
	}
	out := make([]*Message, len(cs))
	for i, c := range cs {
		out[i] = fromCore(c)
	}
	return out, nil
}

// GetThreadReplies returns the replies to parentID (messages whose reply_to is
// parentID), paginated by limit/offset in ascending ID order.
func (r *Repository) GetThreadReplies(ctx context.Context, parentID int64, limit, offset int) ([]*Message, error) {
	cs, err := r.core.Thread(ctx, parentID, limit, offset, false)
	if err != nil {
		return nil, err
	}
	out := make([]*Message, len(cs))
	for i, c := range cs {
		out[i] = fromCore(c)
	}
	return out, nil
}

// ListCandidateChannels returns the message-bearing channels of every guild the
// caller belongs to (or owns), newest guild-then-channel order, capped at limit.
//
// It is the cheap half of scope resolution: one query, one row per channel, and
// the has_overwrites flag that lets the service answer most channels from a
// single cached guild-level permission lookup instead of one lookup each. It
// deliberately answers "which channels could this user possibly see", not "which
// can they see" -- the second question belongs to internal/perms.
//
// Voice, stage and category channels are excluded because messages cannot exist
// in them, so including them would inflate the candidate set (and the permission
// work) with rows that can never match.
func (r *Repository) ListCandidateChannels(ctx context.Context, userID uuid.UUID, limit int) ([]CandidateChannel, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT c.id,
		       c.guild_id,
		       EXISTS (SELECT 1 FROM channel_overwrites o WHERE o.channel_id = c.id)
		FROM channels c
		JOIN guilds g ON g.id = c.guild_id AND g.deleted_at IS NULL
		WHERE c.deleted_at IS NULL
		  AND c.type IN (0, 2, 5)
		  AND (g.owner_id = $1
		       OR EXISTS (SELECT 1 FROM guild_members gm
		                  WHERE gm.guild_id = c.guild_id AND gm.user_id = $1))
		ORDER BY c.guild_id, c.id
		LIMIT $2
	`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []CandidateChannel
	for rows.Next() {
		var c CandidateChannel
		if err := rows.Scan(&c.ID, &c.GuildID, &c.HasOverwrites); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SearchFilter narrows a search beyond its full-text query. Every field is
// optional; a zero SearchFilter means "no extra narrowing".
type SearchFilter struct {
	// AuthorID restricts results to one author. It takes precedence over a
	// "from:<handle>" token in the query text.
	AuthorID *uuid.UUID
	// HasAttachment restricts results to messages carrying at least one file.
	HasAttachment bool
	// SentAfter is an inclusive lower bound on created_at.
	SentAfter *time.Time
	// SentBefore is an exclusive upper bound on created_at.
	SentBefore *time.Time
	// BeforeID is the keyset cursor: only messages with a strictly smaller
	// snowflake are returned.
	BeforeID *int64
}

// SearchGlobal runs a full-text search across an explicit set of channels.
//
// channelIDs is the caller's already-resolved accessible set and is never derived
// inside this query. Keeping the permission decision out of the SQL is deliberate:
// an EXISTS subquery over membership would hard-code one authorization model into
// the query plan, and would have to be rewritten every time that model changes --
// which it already has once, when rooms became guild channels with per-channel
// overwrites. An empty set returns no rows without touching the database.
//
// Ordering is strictly `id DESC`. Snowflakes are globally time-ordered, so
// `id < cursor` is a correct and complete keyset predicate: no offsets, no
// duplicate rows when a message is inserted mid-pagination, and no rows skipped
// when one is deleted. Ranking by ts_rank was rejected precisely because it makes
// a stable cursor impossible without materializing the entire result set.
func (r *Repository) SearchGlobal(ctx context.Context, channelIDs []uuid.UUID, query string, f SearchFilter, limit int) ([]*Message, error) {
	if len(channelIDs) == 0 {
		return nil, nil
	}
	parsed := parseSearchQuery(query)

	conditions := []string{"m.room_id = ANY($1)", "m.deleted_at IS NULL"}
	args := []any{channelIDs}
	argIdx := 2

	// next appends an argument and returns its placeholder.
	next := func(v any) string {
		args = append(args, v)
		p := fmt.Sprintf("$%d", argIdx)
		argIdx++
		return p
	}

	if parsed.FTSQuery != "" {
		conditions = append(conditions,
			fmt.Sprintf("m.search_vector @@ plainto_tsquery('simple', %s)", next(parsed.FTSQuery)))
	}
	switch {
	case f.AuthorID != nil:
		conditions = append(conditions, fmt.Sprintf("m.author_id = %s", next(*f.AuthorID)))
	case parsed.FromHandle != "":
		conditions = append(conditions, fmt.Sprintf(
			"m.author_id = (SELECT id FROM users WHERE lower(handle) = lower(%s) LIMIT 1)",
			next(parsed.FromHandle)))
	}
	if f.BeforeID != nil {
		conditions = append(conditions, fmt.Sprintf("m.id < %s", next(*f.BeforeID)))
	}
	if f.SentAfter != nil {
		conditions = append(conditions, fmt.Sprintf("m.created_at >= %s", next(*f.SentAfter)))
	}
	if f.SentBefore != nil {
		conditions = append(conditions, fmt.Sprintf("m.created_at < %s", next(*f.SentBefore)))
	}
	if f.HasAttachment {
		conditions = append(conditions,
			"EXISTS (SELECT 1 FROM message_attachments a WHERE a.message_id = m.id)")
	}

	q := fmt.Sprintf(`SELECT %s FROM %s m WHERE %s ORDER BY m.id DESC LIMIT %s`,
		r.core.SelectColumns(), r.core.MessagesTable(),
		strings.Join(conditions, " AND "), next(limit))

	cs, err := r.core.QueryAndLoad(ctx, q, true, args...)
	if err != nil {
		return nil, err
	}
	out := make([]*Message, len(cs))
	for i, c := range cs {
		out[i] = fromCore(c)
	}
	return out, nil
}

// parsedSearch is a search string decomposed into its full-text portion
// (FTSQuery) and an optional author filter (FromHandle).
type parsedSearch struct {
	FTSQuery   string
	FromHandle string
}

// parseSearchQuery extracts a leading-or-embedded "from:<handle>" token as the
// author filter and joins the rest as the free-text query. The handle match is
// case-insensitive; only the last from: token wins.
func parseSearchQuery(raw string) parsedSearch {
	p := parsedSearch{}
	var remaining []string
	for _, part := range strings.Fields(raw) {
		if strings.HasPrefix(strings.ToLower(part), "from:") {
			p.FromHandle = strings.TrimPrefix(part, "from:")
		} else {
			remaining = append(remaining, part)
		}
	}
	p.FTSQuery = strings.Join(remaining, " ")
	return p
}

// CreateMentions inserts mention rows linking a message to the mentioned users,
// skipping duplicates (ON CONFLICT DO NOTHING). It is a no-op for an empty list.
func (r *Repository) CreateMentions(ctx context.Context, messageID int64, userIDs []uuid.UUID) error {
	if len(userIDs) == 0 {
		return nil
	}
	for _, userID := range userIDs {
		if _, err := r.pool.Exec(ctx,
			`INSERT INTO message_mentions (message_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
			messageID, userID); err != nil {
			return err
		}
	}
	return nil
}

// IncrementReplyCount bumps a parent message's cached reply_count by one; call
// it when a reply is created so thread counts stay accurate without a subquery.
func (r *Repository) IncrementReplyCount(ctx context.Context, messageID int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE messages SET reply_count = reply_count + 1 WHERE id = $1`, messageID)
	return err
}

// GetRoomSlowMode returns a room's slow-mode interval in seconds (0 = disabled),
// returning NotFound when the room does not exist.
func (r *Repository) GetRoomSlowMode(ctx context.Context, roomID uuid.UUID) (int, error) {
	var slowMode int
	err := r.pool.QueryRow(ctx,
		`SELECT COALESCE(slow_mode_interval, 0) FROM channels WHERE id = $1`, roomID,
	).Scan(&slowMode)
	if err == pgx.ErrNoRows {
		return 0, errors.NotFound("room not found")
	}
	if err != nil {
		return 0, err
	}
	return slowMode, nil
}
