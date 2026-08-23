package guilds

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// settingsCacheTTL bounds how long a cached GuildSettings may be stale.
const settingsCacheTTL = 30 * time.Second

// settingsCacheKey is the cache key for a guild's settings.
func settingsCacheKey(guildID uuid.UUID) string {
	return fmt.Sprintf("guild:settings:%s", guildID)
}

// GuildSettings is the full set of per-guild settings: the scalar columns of
// guild_settings plus the word list from guild_word_filters.
//
// Three policy fields the old room settings carried are deliberately absent,
// because each is now expressed as a permission and encoding a rule twice gives
// two answers to one question. who_can_post is the SEND_MESSAGES bit;
// who_can_invite is the CREATE_INVITE bit on the guild's @everyone role
// (migration 028 folded the column into it and then dropped it). slow_mode_interval
// and is_private are absent for a different reason — they moved: slow mode is a
// per-channel concern and lives on channels, and public/private is is_public on the
// guild row itself.
//
// require_approval is absent for a third reason: it was never implemented.
// It was stored, echoed back and audited, and read by no enforcement path at all,
// so switching it on changed nothing. Migration 042 drops the column and member
// screening (see onboarding.go) is what now expresses "vet people before they can
// participate" — through the permission system rather than beside it.
type GuildSettings struct {
	MemberCap           int  // 0 = unlimited
	RetentionDays       int  // 0 = keep forever
	LinkPreviewsEnabled bool // advisory
	GifsEnabled         bool // advisory
	StickersEnabled     bool // advisory
	WordFilters         []string
}

// defaultGuildSettings returns the settings a guild has before any
// UpdateSettings call, matching the guild_settings column defaults. A guild has
// no guild_settings row until it is first configured, so these defaults are the
// common case rather than a fallback.
func defaultGuildSettings() GuildSettings {
	return GuildSettings{
		LinkPreviewsEnabled: true,
		GifsEnabled:         true,
		StickersEnabled:     true,
	}
}

// GetSettings returns the guild's effective settings: the scalar fields from
// guild_settings (or defaults when no row exists) and the word list from
// guild_word_filters.
func (r *Repository) GetSettings(ctx context.Context, guildID uuid.UUID) (GuildSettings, error) {
	if r.cache != nil {
		var cached GuildSettings
		if err := r.cache.Get(ctx, settingsCacheKey(guildID), &cached); err == nil {
			return cached, nil
		}
	}

	s := defaultGuildSettings()

	err := r.pool.QueryRow(ctx, `
		SELECT member_cap, retention_days,
		       link_previews_enabled, gifs_enabled, stickers_enabled
		FROM guild_settings WHERE guild_id = $1
	`, guildID).Scan(
		&s.MemberCap, &s.RetentionDays,
		&s.LinkPreviewsEnabled, &s.GifsEnabled, &s.StickersEnabled,
	)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return GuildSettings{}, err
	}

	filters, err := r.ListWordFilters(ctx, guildID)
	if err != nil {
		return GuildSettings{}, err
	}
	s.WordFilters = filters

	if r.cache != nil {
		_ = r.cache.Set(ctx, settingsCacheKey(guildID), s, settingsCacheTTL)
	}
	return s, nil
}

// UpdateSettings persists s for the guild in a single transaction: the scalar
// settings are upserted into guild_settings and the word-filter set is fully
// replaced (delete-then-insert, so removing a word is expressible).
func (r *Repository) UpdateSettings(ctx context.Context, guildID uuid.UUID, s GuildSettings) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO guild_settings
			(guild_id, member_cap, retention_days,
			 link_previews_enabled, gifs_enabled, stickers_enabled, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, NOW())
		ON CONFLICT (guild_id) DO UPDATE SET
			member_cap = EXCLUDED.member_cap,
			retention_days = EXCLUDED.retention_days,
			link_previews_enabled = EXCLUDED.link_previews_enabled,
			gifs_enabled = EXCLUDED.gifs_enabled,
			stickers_enabled = EXCLUDED.stickers_enabled,
			updated_at = NOW()
	`, guildID, s.MemberCap, s.RetentionDays,
		s.LinkPreviewsEnabled, s.GifsEnabled, s.StickersEnabled,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM guild_word_filters WHERE guild_id = $1`, guildID); err != nil {
		return err
	}
	for _, w := range s.WordFilters {
		if w == "" {
			continue
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO guild_word_filters (guild_id, word) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
			guildID, w,
		); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if r.cache != nil {
		_ = r.cache.Delete(ctx, settingsCacheKey(guildID))
	}
	return nil
}

// ListWordFilters returns the guild's configured filter words, sorted so the list
// is stable across reads.
func (r *Repository) ListWordFilters(ctx context.Context, guildID uuid.UUID) ([]string, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT word FROM guild_word_filters WHERE guild_id = $1 ORDER BY word`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var words []string
	for rows.Next() {
		var w string
		if err := rows.Scan(&w); err != nil {
			return nil, err
		}
		words = append(words, w)
	}
	return words, rows.Err()
}
