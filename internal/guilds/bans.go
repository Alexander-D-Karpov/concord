package guilds

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// Ban is an active or historical guild ban. ExpiresAt is nil for a permanent ban.
// Reason is stored so an unban review or an audit trail can explain the action;
// the column is NOT NULL, so an unexplained ban stores the empty string.
type Ban struct {
	GuildID   uuid.UUID
	UserID    uuid.UUID
	BannedBy  uuid.UUID
	Reason    string
	ExpiresAt *time.Time
	CreatedAt time.Time
}

// Mute is a guild-wide voice mute, keyed by (guild, user). It has no expiry: a
// voice mute is lifted explicitly.
type Mute struct {
	GuildID   uuid.UUID
	UserID    uuid.UUID
	MutedBy   uuid.UUID
	CreatedAt time.Time
}

// AddBan records (or refreshes) a ban of userID in guildID by bannedBy. A nil
// expiresAt means a permanent ban; an existing ban for the pair is overwritten,
// so re-banning extends rather than conflicts.
func (r *Repository) AddBan(ctx context.Context, guildID, userID, bannedBy uuid.UUID, reason string, expiresAt *time.Time) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO guild_bans (guild_id, user_id, banned_by, reason, expires_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (guild_id, user_id) DO UPDATE SET
			banned_by = EXCLUDED.banned_by,
			reason = EXCLUDED.reason,
			expires_at = EXCLUDED.expires_at,
			created_at = NOW()
	`, guildID, userID, bannedBy, reason, expiresAt)
	return err
}

// RemoveBan lifts any ban of userID in guildID, reporting whether a row was
// removed (false means there was no ban to lift).
func (r *Repository) RemoveBan(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM guild_bans WHERE guild_id = $1 AND user_id = $2`, guildID, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// IsBanned reports whether userID has an active (non-expired) ban in guildID.
// Expired rows are left in the table and filtered here, so a lapsed ban stays
// visible as history without blocking a rejoin.
func (r *Repository) IsBanned(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	var banned bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM guild_bans
			WHERE guild_id = $1 AND user_id = $2
			  AND (expires_at IS NULL OR expires_at > NOW())
		)
	`, guildID, userID).Scan(&banned)
	return banned, err
}

// ListBans returns the active (non-expired) bans in guildID, newest first.
func (r *Repository) ListBans(ctx context.Context, guildID uuid.UUID) ([]Ban, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT guild_id, user_id, banned_by, reason, expires_at, created_at
		FROM guild_bans
		WHERE guild_id = $1 AND (expires_at IS NULL OR expires_at > NOW())
		ORDER BY created_at DESC
	`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var bans []Ban
	for rows.Next() {
		var b Ban
		if err := rows.Scan(&b.GuildID, &b.UserID, &b.BannedBy, &b.Reason, &b.ExpiresAt, &b.CreatedAt); err != nil {
			return nil, err
		}
		bans = append(bans, b)
	}
	return bans, rows.Err()
}

// AddMute records (or refreshes) a voice mute of userID in guildID by mutedBy.
func (r *Repository) AddMute(ctx context.Context, guildID, userID, mutedBy uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO guild_voice_mutes (guild_id, user_id, muted_by)
		VALUES ($1, $2, $3)
		ON CONFLICT (guild_id, user_id) DO UPDATE SET
			muted_by = EXCLUDED.muted_by,
			created_at = NOW()
	`, guildID, userID, mutedBy)
	return err
}

// RemoveMute lifts any voice mute of userID in guildID, reporting whether a row
// was removed.
func (r *Repository) RemoveMute(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM guild_voice_mutes WHERE guild_id = $1 AND user_id = $2`, guildID, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ListMutes returns the voice mutes in guildID, newest first.
func (r *Repository) ListMutes(ctx context.Context, guildID uuid.UUID) ([]Mute, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT guild_id, user_id, muted_by, created_at
		FROM guild_voice_mutes
		WHERE guild_id = $1
		ORDER BY created_at DESC
	`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var mutes []Mute
	for rows.Next() {
		var m Mute
		if err := rows.Scan(&m.GuildID, &m.UserID, &m.MutedBy, &m.CreatedAt); err != nil {
			return nil, err
		}
		mutes = append(mutes, m)
	}
	return mutes, rows.Err()
}
