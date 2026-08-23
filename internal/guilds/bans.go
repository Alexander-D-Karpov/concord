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

// Mute is a guild-wide voice mute, keyed by (guild, user). ExpiresAt is nil for a
// permanent mute, which is what every row created before 034 is. Reason is nil when
// none was recorded.
//
// This is a VOICE mute and nothing else. It does not silence chat.
//
// The decision, spelled out because it is the kind of thing that gets "fixed" by a
// later reader: a voice mute and a chat silence are different moderation actions
// with different permissions, granted for different reasons. This one is produced
// by VoiceMuteMember under MUTE_MEMBERS and means "you may be in the call but not
// speak in it" -- the standard meaning of a server mute, and the reason the table is
// named guild_voice_mutes rather than guild_mutes. Silencing a member's text is
// guild_members.timeout_until, produced by TimeoutMember under MODERATE_MEMBERS,
// and that is what chat/service.go enforces (see requireNotTimedOut). Making a
// voice mute also silence chat would hand every MUTE_MEMBERS holder a chat
// moderation power the permission was never granted for, and would leave no way to
// express "stop talking in voice, keep typing" at all.
type Mute struct {
	GuildID   uuid.UUID
	UserID    uuid.UUID
	MutedBy   uuid.UUID
	Reason    *string
	ExpiresAt *time.Time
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

// AddMute records (or refreshes) a voice mute of userID in guildID by mutedBy. A
// nil expiresAt means a permanent mute, matching AddBan.
//
// The upsert overwrites expires_at and reason rather than leaving them alone:
// re-muting an already-muted user must be able to shorten, extend, or make
// permanent an existing mute. Preserving the old expiry would make "mute for an
// hour" silently a no-op against a still-running permanent mute.
func (r *Repository) AddMute(ctx context.Context, guildID, userID, mutedBy uuid.UUID, expiresAt *time.Time, reason *string) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO guild_voice_mutes (guild_id, user_id, muted_by, expires_at, reason)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (guild_id, user_id) DO UPDATE SET
			muted_by = EXCLUDED.muted_by,
			expires_at = EXCLUDED.expires_at,
			reason = EXCLUDED.reason,
			created_at = NOW()
	`, guildID, userID, mutedBy, expiresAt, reason)
	return err
}

// IsVoiceMuted reports whether userID has an active (non-expired) guild voice mute
// in guildID.
//
// "Moderation voice mute", to be explicit: this is unrelated to push.MuteChecker's
// IsMuted, which is a notification preference ("do not ping me from this channel")
// chosen by the muted user themselves. The two names never collide at a call site
// because this one is a method on guilds.Repository, but they must never be
// conflated either.
//
// Expired rows are filtered here rather than deleted, exactly as IsBanned does, so
// a lapsed mute stays visible to moderators as history without still biting.
func (r *Repository) IsVoiceMuted(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	var muted bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM guild_voice_mutes
			WHERE guild_id = $1 AND user_id = $2
			  AND (expires_at IS NULL OR expires_at > NOW())
		)
	`, guildID, userID).Scan(&muted)
	return muted, err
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

// ListMutes returns the active (non-expired) voice mutes in guildID, newest first.
//
// Expired rows are filtered out to match ListBans: a moderator asking "who is
// muted" wants the answer to agree with what IsVoiceMuted enforces, not a list
// padded with mutes that stopped applying hours ago.
func (r *Repository) ListMutes(ctx context.Context, guildID uuid.UUID) ([]Mute, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT guild_id, user_id, muted_by, reason, expires_at, created_at
		FROM guild_voice_mutes
		WHERE guild_id = $1 AND (expires_at IS NULL OR expires_at > NOW())
		ORDER BY created_at DESC
	`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var mutes []Mute
	for rows.Next() {
		var m Mute
		if err := rows.Scan(&m.GuildID, &m.UserID, &m.MutedBy, &m.Reason, &m.ExpiresAt, &m.CreatedAt); err != nil {
			return nil, err
		}
		mutes = append(mutes, m)
	}
	return mutes, rows.Err()
}
