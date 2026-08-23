package stickers

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Pack is one row of sticker_packs. GuildID is nil for a user-owned pack.
// Stickers and InLibrary are decorations filled by the read paths, not columns.
type Pack struct {
	ID          uuid.UUID
	GuildID     *uuid.UUID
	Name        string
	Description string
	CreatorID   uuid.UUID
	CreatedAt   time.Time

	Stickers  []Sticker
	InLibrary bool
}

// Sticker is one row of stickers.
type Sticker struct {
	ID          uuid.UUID
	PackID      uuid.UUID
	Name        string
	Tags        string
	FormatType  int
	FileURL     string
	FilePath    string
	ContentType string
	Width       int
	Height      int
	Available   bool
}

// Repository is the data access layer over sticker_packs, stickers and
// user_sticker_packs.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository constructs a Repository over pool.
func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

// Column lists shared by every query, so the SELECT order can never drift from
// the scan order. The "p."-qualified variant exists only because the library
// query joins and therefore needs an alias; both must list the same columns in
// the same order.
const (
	packColumns        = `id, guild_id, name, COALESCE(description, ''), creator_id, created_at`
	packColumnsAliased = `p.id, p.guild_id, p.name, COALESCE(p.description, ''), p.creator_id, p.created_at`

	stickerColumns = `id, pack_id, name, COALESCE(tags, ''), format_type, file_url, file_path,
	                  content_type, COALESCE(width, 0), COALESCE(height, 0), available`
)

// scanPack reads one row in packColumns order.
func scanPack(row pgx.Row) (Pack, error) {
	var p Pack
	err := row.Scan(&p.ID, &p.GuildID, &p.Name, &p.Description, &p.CreatorID, &p.CreatedAt)
	return p, err
}

// scanSticker reads one row in stickerColumns order.
func scanSticker(row pgx.Row) (Sticker, error) {
	var s Sticker
	err := row.Scan(&s.ID, &s.PackID, &s.Name, &s.Tags, &s.FormatType, &s.FileURL,
		&s.FilePath, &s.ContentType, &s.Width, &s.Height, &s.Available)
	return s, err
}

// InsertPack creates a pack. A duplicate name within a guild surfaces as a
// Conflict; user-owned packs have no name uniqueness at all, since two users may
// each keep a pack called "reactions".
func (r *Repository) InsertPack(ctx context.Context, p Pack) (Pack, error) {
	out, err := scanPack(r.pool.QueryRow(ctx, `
		INSERT INTO sticker_packs (guild_id, name, description, creator_id)
		VALUES ($1, $2, $3, $4)
		RETURNING `+packColumns, p.GuildID, p.Name, p.Description, p.CreatorID))
	if err != nil {
		if isUniqueViolation(err) {
			return Pack{}, errors.Conflict(fmt.Sprintf("a pack named %q already exists in this guild", p.Name))
		}
		return Pack{}, fmt.Errorf("insert sticker pack: %w", err)
	}
	return out, nil
}

// GetPack loads one pack, returning NotFound when it does not exist.
func (r *Repository) GetPack(ctx context.Context, packID uuid.UUID) (Pack, error) {
	p, err := scanPack(r.pool.QueryRow(ctx, `SELECT `+packColumns+` FROM sticker_packs WHERE id = $1`, packID))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return Pack{}, errors.NotFound("sticker pack not found")
	}
	if err != nil {
		return Pack{}, fmt.Errorf("load sticker pack: %w", err)
	}
	return p, nil
}

// DeletePack removes a pack; its stickers and every library entry cascade away
// (013 declares both foreign keys ON DELETE CASCADE). It returns the stickers it
// destroyed so their blobs can be cleaned up too.
func (r *Repository) DeletePack(ctx context.Context, packID uuid.UUID) ([]Sticker, error) {
	doomed, err := r.ListStickers(ctx, packID)
	if err != nil {
		return nil, err
	}
	tag, err := r.pool.Exec(ctx, `DELETE FROM sticker_packs WHERE id = $1`, packID)
	if err != nil {
		return nil, fmt.Errorf("delete sticker pack: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, errors.NotFound("sticker pack not found")
	}
	return doomed, nil
}

// ListPacksByGuild returns a guild's packs, or every pack a user owns when
// guildID is nil and creatorID is set.
//
// The two cases share one query because they are the same question — "who owns
// this pack" — asked of the two possible owners.
func (r *Repository) ListPacksByGuild(ctx context.Context, guildID *uuid.UUID, creatorID *uuid.UUID) ([]Pack, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+packColumns+` FROM sticker_packs
		WHERE ($1::uuid IS NOT NULL AND guild_id = $1)
		   OR ($1::uuid IS NULL AND guild_id IS NULL AND creator_id = $2)
		ORDER BY lower(name)`, guildID, creatorID)
	if err != nil {
		return nil, fmt.Errorf("list sticker packs: %w", err)
	}
	defer rows.Close()
	return collectPacks(rows)
}

// ListLibraryPacks returns the packs in a user's library.
func (r *Repository) ListLibraryPacks(ctx context.Context, userID uuid.UUID) ([]Pack, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+packColumnsAliased+`
		FROM user_sticker_packs usp
		JOIN sticker_packs p ON p.id = usp.pack_id
		WHERE usp.user_id = $1
		ORDER BY usp.added_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list library sticker packs: %w", err)
	}
	defer rows.Close()

	packs, err := collectPacks(rows)
	if err != nil {
		return nil, err
	}
	for i := range packs {
		packs[i].InLibrary = true
	}
	return packs, nil
}

// collectPacks drains a pack query.
func collectPacks(rows pgx.Rows) ([]Pack, error) {
	var out []Pack
	for rows.Next() {
		p, err := scanPack(rows)
		if err != nil {
			return nil, fmt.Errorf("scan sticker pack: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// LibraryPackIDs returns the subset of packIDs that are in a user's library, so
// a browse response can be decorated in one query instead of one per pack.
func (r *Repository) LibraryPackIDs(ctx context.Context, userID uuid.UUID, packIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	out := make(map[uuid.UUID]bool, len(packIDs))
	if len(packIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx,
		`SELECT pack_id FROM user_sticker_packs WHERE user_id = $1 AND pack_id = ANY($2)`, userID, packIDs)
	if err != nil {
		return nil, fmt.Errorf("load library membership: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan library membership: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ListStickers returns every sticker in the given packs, ordered by pack and
// name. Taking a variadic pack list keeps the browse path to one query for N
// packs instead of N.
func (r *Repository) ListStickers(ctx context.Context, packIDs ...uuid.UUID) ([]Sticker, error) {
	if len(packIDs) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx,
		`SELECT `+stickerColumns+` FROM stickers WHERE pack_id = ANY($1) ORDER BY pack_id, lower(name)`, packIDs)
	if err != nil {
		return nil, fmt.Errorf("list stickers: %w", err)
	}
	defer rows.Close()

	var out []Sticker
	for rows.Next() {
		s, err := scanSticker(rows)
		if err != nil {
			return nil, fmt.Errorf("scan sticker: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// CountStickers returns how many stickers a pack holds, which the per-pack cap
// is enforced against.
func (r *Repository) CountStickers(ctx context.Context, packID uuid.UUID) (int, error) {
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM stickers WHERE pack_id = $1`, packID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count stickers: %w", err)
	}
	return n, nil
}

// InsertSticker adds a sticker to a pack. A duplicate name in the same pack is a
// Conflict: names are how a picker addresses a sticker within its pack.
func (r *Repository) InsertSticker(ctx context.Context, s Sticker) (Sticker, error) {
	out, err := scanSticker(r.pool.QueryRow(ctx, `
		INSERT INTO stickers (pack_id, name, tags, format_type, file_url, file_path, content_type, width, height)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING `+stickerColumns,
		s.PackID, s.Name, s.Tags, s.FormatType, s.FileURL, s.FilePath, s.ContentType, s.Width, s.Height))
	if err != nil {
		if isUniqueViolation(err) {
			return Sticker{}, errors.Conflict(fmt.Sprintf("a sticker named %q already exists in this pack", s.Name))
		}
		return Sticker{}, fmt.Errorf("insert sticker: %w", err)
	}
	return out, nil
}

// GetSticker loads one sticker, returning NotFound when it does not exist.
func (r *Repository) GetSticker(ctx context.Context, stickerID uuid.UUID) (Sticker, error) {
	s, err := scanSticker(r.pool.QueryRow(ctx, `SELECT `+stickerColumns+` FROM stickers WHERE id = $1`, stickerID))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return Sticker{}, errors.NotFound("sticker not found")
	}
	if err != nil {
		return Sticker{}, fmt.Errorf("load sticker: %w", err)
	}
	return s, nil
}

// DeleteSticker removes a sticker and returns the row as it was, so the blob can
// be deleted too. Messages that already carry it keep the message row; the FK is
// ON DELETE SET NULL (migration 031).
func (r *Repository) DeleteSticker(ctx context.Context, stickerID uuid.UUID) (Sticker, error) {
	s, err := scanSticker(r.pool.QueryRow(ctx,
		`DELETE FROM stickers WHERE id = $1 RETURNING `+stickerColumns, stickerID))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return Sticker{}, errors.NotFound("sticker not found")
	}
	if err != nil {
		return Sticker{}, fmt.Errorf("delete sticker: %w", err)
	}
	return s, nil
}

// AddToLibrary puts a pack in a user's library. Re-adding is a no-op rather than
// an error: the operation is idempotent by nature.
func (r *Repository) AddToLibrary(ctx context.Context, userID, packID uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`INSERT INTO user_sticker_packs (user_id, pack_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		userID, packID)
	if err != nil {
		return fmt.Errorf("add sticker pack to library: %w", err)
	}
	return nil
}

// RemoveFromLibrary drops a pack from a user's library; removing one that is not
// there is a no-op.
func (r *Repository) RemoveFromLibrary(ctx context.Context, userID, packID uuid.UUID) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM user_sticker_packs WHERE user_id = $1 AND pack_id = $2`, userID, packID)
	if err != nil {
		return fmt.Errorf("remove sticker pack from library: %w", err)
	}
	return nil
}

// IsInLibrary reports whether a pack is in a user's library.
func (r *Repository) IsInLibrary(ctx context.Context, userID, packID uuid.UUID) (bool, error) {
	var ok bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM user_sticker_packs WHERE user_id = $1 AND pack_id = $2)`,
		userID, packID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check sticker library: %w", err)
	}
	return ok, nil
}

// GuildForChannel resolves the guild a channel belongs to.
//
// It lives here rather than being passed in because the send-path validator
// needs it and its callers (chat, DM) hold a channel id, not a guild id. A
// channel with no guild, or in a soft-deleted guild, is NotFound: it has no
// sticker scope to evaluate.
func (r *Repository) GuildForChannel(ctx context.Context, channelID uuid.UUID) (uuid.UUID, error) {
	var guildID uuid.UUID
	err := r.pool.QueryRow(ctx, `
		SELECT c.guild_id FROM channels c
		JOIN guilds g ON g.id = c.guild_id
		WHERE c.id = $1 AND c.deleted_at IS NULL AND g.deleted_at IS NULL`, channelID).Scan(&guildID)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, errors.NotFound("channel not found")
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("resolve guild for channel: %w", err)
	}
	return guildID, nil
}

// isUniqueViolation reports whether err is Postgres SQLSTATE 23505.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return stderrors.As(err, &pgErr) && pgErr.Code == "23505"
}
