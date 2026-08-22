package channels

import (
	"context"
	"fmt"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Channel types, mirroring commonv1.ChannelType and the channels_type_valid
// CHECK constraint. They are int16 because the column is SMALLINT and the domain
// struct deliberately does not import the generated proto package.
const (
	// TypeText is a normal text channel.
	TypeText int16 = 0
	// TypeVoice is a voice channel; only this type may carry a voice server,
	// a bitrate, or a user limit.
	TypeVoice int16 = 1
	// TypeAnnouncement is a text channel intended for broadcast posts.
	TypeAnnouncement int16 = 2
	// TypeStage is a moderated voice stage.
	TypeStage int16 = 3
	// TypeCategory is a folder in the sidebar. Categories are channels rather
	// than a separate table so permission overwrites have one target table and
	// one inheritance path; a category may not itself have a parent.
	TypeCategory int16 = 4
	// TypeForum is a threaded post board.
	TypeForum int16 = 5
)

// Channel is a single space inside a guild. ParentID is nil for a top-level
// channel and otherwise points at a category (type 4); VoiceServerID is nil until
// a voice server is attached; DeletedAt is nil unless the channel has been
// soft-deleted (every query filters on deleted_at IS NULL).
//
// Bitrate and UserLimit are only meaningful when Type is TypeVoice — they are
// stored for every row because the column defaults are cheaper than a side table.
type Channel struct {
	ID               uuid.UUID
	GuildID          uuid.UUID
	Name             string
	Topic            string
	Type             int16 // 0 text, 1 voice, 2 announcement, 3 stage, 4 category, 5 forum
	Position         int
	ParentID         *uuid.UUID
	NSFW             bool
	Archived         bool
	SlowModeInterval int
	CreatedBy        uuid.UUID
	VoiceServerID    *uuid.UUID
	Region           string
	Bitrate          int
	UserLimit        int
	CreatedAt        time.Time
	DeletedAt        *time.Time
}

// IsVoice reports whether the channel carries media, which is the precondition
// for a voice server, bitrate, or user limit.
func (c *Channel) IsVoice() bool {
	return c.Type == TypeVoice
}

// Member is a user's visibility of a channel, as resolved by the channel_members
// view: guild membership filtered down to the channels that user may see. Role is
// one of "member"/"moderator"/"admin"; Nickname and AvatarURL are the per-guild
// overrides and are nil when unset; Status and LastReadMessageID are joined in
// from the users and room_read_status tables.
type Member struct {
	ChannelID         uuid.UUID
	GuildID           uuid.UUID
	UserID            uuid.UUID
	Role              string
	Nickname          *string
	AvatarURL         *string
	Status            string
	LastReadMessageID int64
	JoinedAt          time.Time
}

// ChannelMove is one channel's new place in the sidebar tree. A nil ParentID
// moves the channel to top level. Moves are always applied as a batch (see
// Repository.Reorder), because applying them one at a time leaves a visibly
// scrambled sidebar if the client dies midway.
type ChannelMove struct {
	ChannelID uuid.UUID
	Position  int
	ParentID  *uuid.UUID
}

// Repository owns the channels table and reads membership through the
// channel_members view. cache is nil unless the repository was built with
// NewRepositoryWithCache; every method guards on cache != nil, so an uncached
// repository is fully functional.
type Repository struct {
	pool  *pgxpool.Pool
	cache *cache.Cache
}

// NewRepository builds a channels Repository with caching disabled.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// NewRepositoryWithCache builds a channels Repository that caches channel
// records, memberships, and per-guild channel lists; mutations invalidate the
// affected keys.
func NewRepositoryWithCache(pool *pgxpool.Pool, c *cache.Cache) *Repository {
	return &Repository{pool: pool, cache: c}
}

const (
	// channelCacheTTL is how long a channel record is cached.
	channelCacheTTL = 5 * time.Minute
	// guildChannelsCacheTTL is how long a guild's channel list is cached. It is
	// shorter than the record TTL because the list is invalidated by any member
	// of the guild creating, deleting, or reordering a channel.
	guildChannelsCacheTTL = 30 * time.Second
)

// channelCacheKey is the cache key for a single channel record.
//
// The key is deliberately not the legacy "room:<id>" used by the rooms package:
// during the migration both packages run against the same Redis, and a rooms.Room
// decoded into a channels.Channel would yield a plausible-looking record with the
// wrong shape. Only "u:<user>:rooms" keeps its old name, because the events hub
// reads it.
func (r *Repository) channelCacheKey(id uuid.UUID) string {
	return fmt.Sprintf("channel:%s", id.String())
}

// memberCacheKey is the cache key for a single (channel, user) membership.
func (r *Repository) memberCacheKey(channelID, userID uuid.UUID) string {
	return fmt.Sprintf("channel:member:%s:%s", channelID.String(), userID.String())
}

// memberListCacheKey is the cache key for a channel's full member list.
func (r *Repository) memberListCacheKey(channelID uuid.UUID) string {
	return fmt.Sprintf("channel:members:%s", channelID.String())
}

// guildChannelsCacheKey is the cache key for a guild's ordered channel list.
func (r *Repository) guildChannelsCacheKey(guildID uuid.UUID) string {
	return fmt.Sprintf("guild:%s:channels", guildID.String())
}

// userChannelsCacheKey is the cache key for the channel ids a user can see.
//
// The name is frozen: internal/events/hub.go reads exactly this key to
// auto-subscribe a connecting client to its channels. Renaming it silently breaks
// real-time delivery rather than failing to compile.
func userChannelsCacheKey(userID string) string {
	return fmt.Sprintf("u:%s:rooms", userID)
}

// channelColumns is the projection every channel read shares, aliased to `c`.
// position, archived, slow_mode_interval, region, and created_at are nullable
// (they were added by later migrations with a DEFAULT but no NOT NULL), so each
// is coalesced rather than scanned into a pointer.
const channelColumns = `
	c.id, c.guild_id, c.name, COALESCE(c.topic, ''), c.type,
	COALESCE(c.position, 0), c.parent_id, COALESCE(c.nsfw, false),
	COALESCE(c.archived, false), COALESCE(c.slow_mode_interval, 0),
	c.created_by, c.voice_server_id, COALESCE(c.region, ''),
	COALESCE(c.bitrate, 0), COALESCE(c.user_limit, 0),
	COALESCE(c.created_at, NOW()), c.deleted_at`

// rowScanner is satisfied by both pgx.Row and pgx.Rows, letting single-row and
// multi-row reads share one scan function.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanChannel reads one channelColumns projection into a Channel.
func scanChannel(s rowScanner) (*Channel, error) {
	ch := &Channel{}
	err := s.Scan(
		&ch.ID,
		&ch.GuildID,
		&ch.Name,
		&ch.Topic,
		&ch.Type,
		&ch.Position,
		&ch.ParentID,
		&ch.NSFW,
		&ch.Archived,
		&ch.SlowModeInterval,
		&ch.CreatedBy,
		&ch.VoiceServerID,
		&ch.Region,
		&ch.Bitrate,
		&ch.UserLimit,
		&ch.CreatedAt,
		&ch.DeletedAt,
	)
	if err != nil {
		return nil, err
	}
	return ch, nil
}

// parentTypeFor returns the parent_type value that must accompany parentID.
//
// parent_type is not a generated column (Postgres refuses a generated referencing
// column under ON DELETE SET NULL), so every writer has to keep it in sync by
// hand. The channels_parent_type_sync CHECK rejects any other pairing, and the
// composite foreign key channels(parent_id, parent_type) -> channels(id, type)
// is what actually forces a parent to be a category. Writing parent_id without
// parent_type fails at runtime, not at compile time.
func parentTypeFor(parentID *uuid.UUID) *int16 {
	if parentID == nil {
		return nil
	}
	t := TypeCategory
	return &t
}

// Create inserts a channel, assigning a UUID when none is set and filling
// CreatedAt from the DB. On success it warms the channel cache with the new
// record and drops the guild's cached channel list.
func (r *Repository) Create(ctx context.Context, ch *Channel) error {
	query := `
		INSERT INTO channels (
			id, guild_id, name, topic, type, position, parent_id, parent_type,
			nsfw, archived, slow_mode_interval, created_by, voice_server_id,
			region, bitrate, user_limit
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
		RETURNING COALESCE(created_at, NOW())
	`

	if ch.ID == uuid.Nil {
		ch.ID = uuid.New()
	}

	err := r.pool.QueryRow(ctx, query,
		ch.ID,
		ch.GuildID,
		ch.Name,
		ch.Topic,
		ch.Type,
		ch.Position,
		ch.ParentID,
		parentTypeFor(ch.ParentID),
		ch.NSFW,
		ch.Archived,
		ch.SlowModeInterval,
		ch.CreatedBy,
		ch.VoiceServerID,
		ch.Region,
		ch.Bitrate,
		ch.UserLimit,
	).Scan(&ch.CreatedAt)

	if err != nil {
		return err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, r.channelCacheKey(ch.ID), ch, channelCacheTTL)
		_ = r.cache.Delete(ctx, r.guildChannelsCacheKey(ch.GuildID))
	}

	return nil
}

// GetByID returns a non-deleted channel, served from cache when present and
// back-filled on a miss. Returns NotFound for missing or soft-deleted channels.
func (r *Repository) GetByID(ctx context.Context, id uuid.UUID) (*Channel, error) {
	if r.cache != nil {
		var cached Channel
		if err := r.cache.Get(ctx, r.channelCacheKey(id), &cached); err == nil {
			return &cached, nil
		}
	}

	query := `
		SELECT ` + channelColumns + `
		FROM channels c
		WHERE c.id = $1 AND c.deleted_at IS NULL
	`

	ch, err := scanChannel(r.pool.QueryRow(ctx, query, id))
	if err == pgx.ErrNoRows {
		return nil, errors.NotFound("channel not found")
	}
	if err != nil {
		return nil, err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, r.channelCacheKey(id), ch, channelCacheTTL)
	}

	return ch, nil
}

// Update writes a channel's mutable settings (skipping soft-deleted rows),
// returning NotFound when nothing matched, and evicts the channel and
// guild-list caches so the next read reloads.
//
// Position and ParentID on ch are deliberately ignored: placement in the tree is
// owned exclusively by Reorder, which applies a whole batch atomically and is the
// single place that keeps parent_type in sync. Letting Update write them too
// would give a read-modify-write path that can silently undo a concurrent
// reorder.
func (r *Repository) Update(ctx context.Context, ch *Channel) error {
	query := `
		UPDATE channels
		SET name = $2, topic = $3, nsfw = $4, archived = $5,
		    slow_mode_interval = $6, voice_server_id = $7, region = $8,
		    bitrate = $9, user_limit = $10
		WHERE id = $1 AND deleted_at IS NULL
	`

	result, err := r.pool.Exec(ctx, query,
		ch.ID,
		ch.Name,
		ch.Topic,
		ch.NSFW,
		ch.Archived,
		ch.SlowModeInterval,
		ch.VoiceServerID,
		ch.Region,
		ch.Bitrate,
		ch.UserLimit,
	)

	if err != nil {
		return err
	}

	if result.RowsAffected() == 0 {
		return errors.NotFound("channel not found")
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx,
			r.channelCacheKey(ch.ID),
			r.guildChannelsCacheKey(ch.GuildID),
		)
	}

	return nil
}

// Delete soft-deletes a channel (sets deleted_at), returning NotFound if it was
// already deleted or absent.
//
// It runs in a transaction because a soft delete does not fire the
// channels_parent_is_category foreign key's ON DELETE SET NULL: deleting a
// category would leave its children pointing at a row the channel_members view no
// longer exposes, so the children are re-parented to top level in the same
// statement batch. parent_id and parent_type must be cleared together or the
// channels_parent_type_sync CHECK rejects the update.
func (r *Repository) Delete(ctx context.Context, channelID uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var guildID uuid.UUID
	var chType int16
	err = tx.QueryRow(ctx,
		`UPDATE channels SET deleted_at = NOW()
		 WHERE id = $1 AND deleted_at IS NULL
		 RETURNING guild_id, type`,
		channelID,
	).Scan(&guildID, &chType)

	if err == pgx.ErrNoRows {
		return errors.NotFound("channel not found")
	}
	if err != nil {
		return err
	}

	if chType == TypeCategory {
		if _, err := tx.Exec(ctx,
			`UPDATE channels SET parent_id = NULL, parent_type = NULL WHERE parent_id = $1`,
			channelID,
		); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx,
			r.channelCacheKey(channelID),
			r.memberListCacheKey(channelID),
			r.guildChannelsCacheKey(guildID),
		)
	}

	return nil
}

// ListByGuild returns a guild's non-deleted channels in sidebar order.
//
// The ORDER BY is (position, id): position is client-assigned and not unique, so
// id is the tiebreaker that makes the order total and stable. Snowflake-free UUID
// ids are not time-ordered, but the pairing still guarantees every client renders
// the same sequence, which is what the sidebar needs.
func (r *Repository) ListByGuild(ctx context.Context, guildID uuid.UUID) ([]*Channel, error) {
	if r.cache != nil {
		var cached []*Channel
		if err := r.cache.Get(ctx, r.guildChannelsCacheKey(guildID), &cached); err == nil {
			return cached, nil
		}
	}

	query := `
		SELECT ` + channelColumns + `
		FROM channels c
		WHERE c.guild_id = $1 AND c.deleted_at IS NULL
		ORDER BY COALESCE(c.position, 0), c.id
	`

	rows, err := r.pool.Query(ctx, query, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var channels []*Channel
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, r.guildChannelsCacheKey(guildID), channels, guildChannelsCacheTTL)
	}

	return channels, nil
}

// ListForUser returns every channel the user can see, across every guild they
// belong to, in (guild, position, id) order.
//
// The join is against the channel_members view rather than guild_members. The
// view is what T2 will teach about per-channel VIEW_CHANNEL denials; joining the
// underlying table here would keep listing channels the user has been denied.
func (r *Repository) ListForUser(ctx context.Context, userID uuid.UUID) ([]*Channel, error) {
	query := `
		SELECT ` + channelColumns + `
		FROM channels c
		JOIN channel_members cm ON cm.room_id = c.id
		WHERE cm.user_id = $1 AND c.deleted_at IS NULL
		ORDER BY c.guild_id, COALESCE(c.position, 0), c.id
	`

	rows, err := r.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var channels []*Channel
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		channels = append(channels, ch)
	}

	return channels, rows.Err()
}

// IsMember reports whether a user can see a channel. A cached member record is
// treated as a positive answer; otherwise it runs an EXISTS query against the
// channel_members view. It does not populate the cache on a miss (only
// GetMember-driven paths do).
func (r *Repository) IsMember(ctx context.Context, channelID, userID uuid.UUID) (bool, error) {
	if r.cache != nil {
		var cached Member
		if err := r.cache.Get(ctx, r.memberCacheKey(channelID, userID), &cached); err == nil {
			return true, nil
		}
	}

	query := `SELECT EXISTS(SELECT 1 FROM channel_members WHERE room_id = $1 AND user_id = $2)`

	var exists bool
	if err := r.pool.QueryRow(ctx, query, channelID, userID).Scan(&exists); err != nil {
		return false, err
	}

	return exists, nil
}

// memberColumns is the projection every membership read shares. The view calls
// the channel id room_id, because the child tables it has to line up with
// (messages, room_read_status) still spell it that way.
const memberColumns = `
	cm.room_id, cm.guild_id, cm.user_id, cm.role, cm.nickname, cm.avatar_url,
	COALESCE(u.status, 'offline'), cm.joined_at, COALESCE(rs.last_read_message_id, 0)`

// memberFrom is the shared FROM/JOIN clause for membership reads: the view for
// visibility, users for presence, room_read_status for the unread cursor.
const memberFrom = `
	FROM channel_members cm
	JOIN users u ON u.id = cm.user_id
	LEFT JOIN room_read_status rs ON rs.room_id = cm.room_id AND rs.user_id = cm.user_id`

// scanMember reads one memberColumns projection into a Member.
func scanMember(s rowScanner) (*Member, error) {
	m := &Member{}
	err := s.Scan(
		&m.ChannelID,
		&m.GuildID,
		&m.UserID,
		&m.Role,
		&m.Nickname,
		&m.AvatarURL,
		&m.Status,
		&m.JoinedAt,
		&m.LastReadMessageID,
	)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// GetMember loads a single membership from the channel_members view joined with
// the user's status and last-read position, returning NotFound when the user
// cannot see the channel. This read is uncached (the boolean IsMember path is the
// cached one).
func (r *Repository) GetMember(ctx context.Context, channelID, userID uuid.UUID) (*Member, error) {
	query := `SELECT ` + memberColumns + memberFrom + `
		WHERE cm.room_id = $1 AND cm.user_id = $2`

	m, err := scanMember(r.pool.QueryRow(ctx, query, channelID, userID))
	if err == pgx.ErrNoRows {
		return nil, errors.NotFound("member not found")
	}
	if err != nil {
		return nil, err
	}

	return m, nil
}

// ListMembers returns everyone who can see a channel, ordered by join time. This
// read is uncached.
func (r *Repository) ListMembers(ctx context.Context, channelID uuid.UUID) ([]*Member, error) {
	query := `SELECT ` + memberColumns + memberFrom + `
		WHERE cm.room_id = $1
		ORDER BY cm.joined_at ASC`

	rows, err := r.pool.Query(ctx, query, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []*Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		members = append(members, m)
	}

	return members, rows.Err()
}

// RoleFor returns the caller's role within a guild, as seen through the
// channel_members view.
//
// The view is per-channel, so this reads the role off any channel of the guild
// the user can see. That is exact today (T1 has no per-channel roles) and stays
// safe under T2: a user denied every channel of a guild has no row here and is
// treated as a non-member.
//
// It returns NotFound when the user has no visible channel in the guild — which
// includes the bootstrap case of a guild whose channels have all been deleted.
// Service.guildRole layers the guild-owner fallback on top for that case.
func (r *Repository) RoleFor(ctx context.Context, guildID, userID uuid.UUID) (string, error) {
	query := `
		SELECT role FROM channel_members
		WHERE guild_id = $1 AND user_id = $2
		LIMIT 1
	`

	var role string
	err := r.pool.QueryRow(ctx, query, guildID, userID).Scan(&role)
	if err == pgx.ErrNoRows {
		return "", errors.NotFound("not a member of this guild")
	}
	if err != nil {
		return "", err
	}

	return role, nil
}

// IsGuildOwner reports whether userID owns guildID.
//
// This is a guild-level question, not a channel-level one, so it deliberately
// does not go through channel_members — the view cannot answer it for a guild
// with no channels, which is exactly the case it exists to cover.
func (r *Repository) IsGuildOwner(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM guilds WHERE id = $1 AND owner_id = $2 AND deleted_at IS NULL)`

	var owner bool
	if err := r.pool.QueryRow(ctx, query, guildID, userID).Scan(&owner); err != nil {
		return false, err
	}

	return owner, nil
}

// Reorder applies a batch of moves to a guild's channels in a single transaction.
//
// One transaction is required, not preferred: positions are not unique while a
// batch is half-applied, and a client that dies midway would otherwise leave a
// permanently scrambled sidebar. Each UPDATE is scoped to guildID so a move
// naming a channel from another guild affects nothing rather than silently
// relocating it.
//
// parent_id and parent_type are always written together (see parentTypeFor); a
// move that sets one without the other fails the channels_parent_type_sync CHECK.
func (r *Repository) Reorder(ctx context.Context, guildID uuid.UUID, moves []ChannelMove) error {
	if len(moves) == 0 {
		return nil
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	const query = `
		UPDATE channels
		SET position = $3, parent_id = $4, parent_type = $5
		WHERE id = $1 AND guild_id = $2 AND deleted_at IS NULL
	`

	for _, mv := range moves {
		result, err := tx.Exec(ctx, query,
			mv.ChannelID,
			guildID,
			mv.Position,
			mv.ParentID,
			parentTypeFor(mv.ParentID),
		)
		if err != nil {
			return err
		}
		if result.RowsAffected() == 0 {
			return errors.NotFound(fmt.Sprintf("channel %s not found in guild", mv.ChannelID))
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	if r.cache != nil {
		keys := make([]string, 0, len(moves)+1)
		keys = append(keys, r.guildChannelsCacheKey(guildID))
		for _, mv := range moves {
			keys = append(keys, r.channelCacheKey(mv.ChannelID))
		}
		_ = r.cache.Delete(ctx, keys...)
	}

	return nil
}

// AssignVoiceServer pins a channel to a voice server and evicts the channel cache
// on success so the change is visible on the next read.
//
// The parameter is named roomID and the signature is frozen because
// voiceassign.RoomServerAssigner is satisfied structurally: voiceassign calls
// this to re-pin a channel when its media server dies. It performs no type check
// — the caller (Service.AttachVoiceServer, or voiceassign re-pinning a channel it
// already placed) is responsible for the channel being a voice channel.
func (r *Repository) AssignVoiceServer(ctx context.Context, roomID, serverID uuid.UUID) error {
	query := `UPDATE channels SET voice_server_id = $2 WHERE id = $1 AND deleted_at IS NULL`
	_, err := r.pool.Exec(ctx, query, roomID, serverID)

	if err == nil && r.cache != nil {
		_ = r.cache.Delete(ctx, r.channelCacheKey(roomID))
	}

	return err
}

// SetSlowMode sets a channel's per-message cooldown in seconds (0 disables it),
// returning NotFound when the channel is absent or soft-deleted.
//
// slow_mode_interval stayed on channels through migration 024 rather than moving
// to guild_settings: it is a per-channel concern, and the chat service reads it
// on the message path.
func (r *Repository) SetSlowMode(ctx context.Context, channelID uuid.UUID, seconds int) error {
	query := `UPDATE channels SET slow_mode_interval = $2 WHERE id = $1 AND deleted_at IS NULL`

	result, err := r.pool.Exec(ctx, query, channelID, seconds)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("channel not found")
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.channelCacheKey(channelID))
	}

	return nil
}

// GuildIDFor resolves the guild a channel belongs to, returning NotFound for a
// missing or soft-deleted channel. It exists so callers holding only a channel id
// (the chat and voice paths, which are keyed by the legacy room_id) can reach
// guild-scoped state without loading the whole record.
func (r *Repository) GuildIDFor(ctx context.Context, channelID uuid.UUID) (uuid.UUID, error) {
	query := `SELECT guild_id FROM channels WHERE id = $1 AND deleted_at IS NULL`

	var guildID uuid.UUID
	err := r.pool.QueryRow(ctx, query, channelID).Scan(&guildID)
	if err == pgx.ErrNoRows {
		return uuid.Nil, errors.NotFound("channel not found")
	}
	if err != nil {
		return uuid.Nil, err
	}

	return guildID, nil
}
