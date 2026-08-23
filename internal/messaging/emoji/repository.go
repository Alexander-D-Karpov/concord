package emoji

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Emoji is one row of custom_emojis. GuildID is nil for an instance-wide emoji.
type Emoji struct {
	ID          uuid.UUID
	GuildID     *uuid.UUID
	Name        string
	FileURL     string
	FilePath    string
	ContentType string
	Animated    bool
	CreatorID   uuid.UUID
	Available   bool
	CreatedAt   time.Time
}

// Repository is the data access layer over custom_emojis and
// message_custom_emojis.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository constructs a Repository over pool.
func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

// emojiColumns is the shared SELECT list, so every scan site stays in step with
// scanEmoji.
const emojiColumns = `id, guild_id, name, file_url, file_path, content_type, animated, creator_id, available, created_at`

// scanEmoji reads one row in emojiColumns order.
func scanEmoji(row pgx.Row) (Emoji, error) {
	var e Emoji
	err := row.Scan(&e.ID, &e.GuildID, &e.Name, &e.FileURL, &e.FilePath,
		&e.ContentType, &e.Animated, &e.CreatorID, &e.Available, &e.CreatedAt)
	return e, err
}

// Insert creates an emoji row and returns it as stored.
//
// A name already taken in the guild surfaces as a Conflict rather than a raw
// constraint violation: uniqueness is enforced by idx_custom_emojis_guild_name
// (which folds case and treats every instance-wide emoji as one namespace), and
// a pre-check would race.
func (r *Repository) Insert(ctx context.Context, e Emoji) (Emoji, error) {
	row := r.pool.QueryRow(ctx, `
		INSERT INTO custom_emojis (guild_id, name, file_url, file_path, content_type, animated, creator_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING `+emojiColumns,
		e.GuildID, e.Name, e.FileURL, e.FilePath, e.ContentType, e.Animated, e.CreatorID)

	out, err := scanEmoji(row)
	if err != nil {
		if isUniqueViolation(err) {
			return Emoji{}, errors.Conflict(fmt.Sprintf("an emoji named %q already exists here", e.Name))
		}
		return Emoji{}, fmt.Errorf("insert custom emoji: %w", err)
	}
	return out, nil
}

// GetByID loads one emoji, returning NotFound when it does not exist.
func (r *Repository) GetByID(ctx context.Context, id uuid.UUID) (Emoji, error) {
	e, err := scanEmoji(r.pool.QueryRow(ctx, `SELECT `+emojiColumns+` FROM custom_emojis WHERE id = $1`, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return Emoji{}, errors.NotFound("emoji not found")
	}
	if err != nil {
		return Emoji{}, fmt.Errorf("load custom emoji: %w", err)
	}
	return e, nil
}

// ListByGuild returns a guild's emoji ordered by name, or the instance-wide set
// when guildID is nil.
//
// IS NOT DISTINCT FROM rather than '=' because guildID is nullable and
// `guild_id = NULL` matches nothing.
func (r *Repository) ListByGuild(ctx context.Context, guildID *uuid.UUID) ([]Emoji, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+emojiColumns+` FROM custom_emojis
		 WHERE guild_id IS NOT DISTINCT FROM $1
		 ORDER BY lower(name)`, guildID)
	if err != nil {
		return nil, fmt.Errorf("list custom emojis: %w", err)
	}
	defer rows.Close()

	var out []Emoji
	for rows.Next() {
		e, err := scanEmoji(rows)
		if err != nil {
			return nil, fmt.Errorf("scan custom emoji: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// LookupNames resolves the given names within a guild, falling back to the
// instance-wide set for any name the guild does not define.
//
// The two scopes are fetched in one query and merged in Go with the guild's own
// definition winning, so a guild can shadow an instance-wide name. Only
// available emoji are returned: an unavailable one must read as "not defined"
// so its shortcode is left as literal text rather than resolving to something a
// client cannot render.
func (r *Repository) LookupNames(ctx context.Context, guildID uuid.UUID, names []string) (map[string]Emoji, error) {
	if len(names) == 0 {
		return map[string]Emoji{}, nil
	}
	lowered := make([]string, len(names))
	for i, n := range names {
		lowered[i] = lower(n)
	}

	rows, err := r.pool.Query(ctx,
		`SELECT `+emojiColumns+` FROM custom_emojis
		 WHERE available AND lower(name) = ANY($1)
		   AND (guild_id = $2 OR guild_id IS NULL)`, lowered, guildID)
	if err != nil {
		return nil, fmt.Errorf("lookup custom emojis: %w", err)
	}
	defer rows.Close()

	out := make(map[string]Emoji, len(names))
	for rows.Next() {
		e, err := scanEmoji(rows)
		if err != nil {
			return nil, fmt.Errorf("scan custom emoji: %w", err)
		}
		key := lower(e.Name)
		// A guild definition overrides the instance-wide one of the same name.
		if prev, ok := out[key]; ok && prev.GuildID != nil {
			continue
		}
		out[key] = e
	}
	return out, rows.Err()
}

// CountByGuild returns how many static and animated emoji a guild holds, which
// is what the per-guild caps are enforced against.
func (r *Repository) CountByGuild(ctx context.Context, guildID *uuid.UUID) (static, animated int, err error) {
	err = r.pool.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE NOT animated), COUNT(*) FILTER (WHERE animated)
		FROM custom_emojis WHERE guild_id IS NOT DISTINCT FROM $1`, guildID).Scan(&static, &animated)
	if err != nil {
		return 0, 0, fmt.Errorf("count custom emojis: %w", err)
	}
	return static, animated, nil
}

// Delete removes an emoji and returns the row as it was, so the caller can also
// delete the stored blob. It returns NotFound when nothing matched.
func (r *Repository) Delete(ctx context.Context, id uuid.UUID) (Emoji, error) {
	e, err := scanEmoji(r.pool.QueryRow(ctx, `DELETE FROM custom_emojis WHERE id = $1 RETURNING `+emojiColumns, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return Emoji{}, errors.NotFound("emoji not found")
	}
	if err != nil {
		return Emoji{}, fmt.Errorf("delete custom emoji: %w", err)
	}
	return e, nil
}

// AttachToMessage records which emoji a message uses.
//
// scope is "room" or "dm"; message_id is polymorphic across messages and
// dm_messages, so the pair is the identity. Re-attaching is idempotent, which
// matters because an edit re-resolves the whole message.
func (r *Repository) AttachToMessage(ctx context.Context, messageID int64, scope string, ids []uuid.UUID) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO message_custom_emojis (message_id, scope, emoji_id)
		SELECT $1, $2, unnest($3::uuid[])
		ON CONFLICT DO NOTHING`, messageID, scope, ids)
	if err != nil {
		return fmt.Errorf("attach custom emojis to message %d: %w", messageID, err)
	}
	return nil
}

// DetachFromMessage drops every recorded emoji use for a message, so an edit can
// re-record from scratch rather than accumulating references to emoji the
// message no longer mentions.
func (r *Repository) DetachFromMessage(ctx context.Context, messageID int64, scope string) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM message_custom_emojis WHERE message_id = $1 AND scope = $2`, messageID, scope)
	if err != nil {
		return fmt.Errorf("detach custom emojis from message %d: %w", messageID, err)
	}
	return nil
}

// IsGuildMember reports whether userID is in guildID. Cross-guild emoji use
// needs this in addition to USE_EXTERNAL_EMOJI: the permission says the caller
// may use foreign emoji, membership says which foreign palettes they can see.
func (r *Repository) IsGuildMember(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	var ok bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM guild_members WHERE guild_id = $1 AND user_id = $2)`,
		guildID, userID).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check guild membership: %w", err)
	}
	return ok, nil
}

// lower is strings.ToLower under a name that documents intent at the call sites:
// every name comparison in this package folds case because the unique index does.
func lower(s string) string { return strings.ToLower(s) }

// isUniqueViolation reports whether err is Postgres SQLSTATE 23505.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return stderrors.As(err, &pgErr) && pgErr.Code == "23505"
}
