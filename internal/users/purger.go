package users

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// Purger irreversibly anonymises accounts whose grace period has elapsed.
//
// It follows internal/retention's shape (PurgeOnce + RunPurger on a ticker,
// launched as a goroutine from the composition root) because that is the only job
// pattern this system has -- there is no scheduler. That means the purger runs in
// every API replica. Concurrent runs are safe by construction: the anonymising
// UPDATE clears purge_after, so its own WHERE clause stops matching. A second
// runner either finds no rows or blocks on the row locks and then finds none.
type Purger struct {
	pool        *pgxpool.Pool
	logger      *zap.Logger
	storagePath string
	storageURL  string
}

// NewPurger builds a Purger. storagePath and storageURL are the same values the
// avatar service uses; they are needed to turn a stored avatar URL back into a file
// on disk. Pass empty strings to skip blob unlinking entirely (the database work
// still happens, and the files are left as logged orphans).
func NewPurger(pool *pgxpool.Pool, logger *zap.Logger, storagePath, storageURL string) *Purger {
	return &Purger{pool: pool, logger: logger, storagePath: storagePath, storageURL: storageURL}
}

// purgedAvatar is one avatar blob pair to unlink after the transaction commits.
type purgedAvatar struct {
	full  string
	thumb string
}

// PurgeOnce anonymises every account past its purge deadline and returns how many
// it processed.
//
// It is one transaction, not one statement, and that is forced: the row must be
// anonymised and its dependent rows removed atomically, and the ids of the affected
// rows are only known from the UPDATE's RETURNING. A single statement could not
// then drive the dependent DELETEs.
//
// Anonymise in place; never DELETE FROM users. blocked_users, guild_members,
// refresh_tokens and the messages.author_id FK all cascade or reference the row, so
// a hard delete would erase one side of every conversation for the *other*
// participants -- punishing everyone the departing user ever spoke to. Overwriting
// the identifying columns achieves erasure without that collateral damage.
// deleted_at stays set, so the row remains invisible to every read path; the old
// handle is freed for reuse, and unique_oauth tolerates the NULLs because Postgres
// treats NULLs in a unique constraint as distinct.
//
// audit_log is included deliberately. It stores actor_id/target_id as TEXT rather
// than FKs precisely so moderation history outlives an account -- a moderator still
// needs to know a ban was issued -- but it also stores ip_address and user_agent,
// which are personal data and identify a device. Those two are nulled; the action
// rows stay. Without this step, claiming the purge removes personal data would be
// false.
//
// Avatar blobs are unlinked AFTER commit, never inside it: the filesystem is not a
// transaction participant, so an unlink cannot be rolled back and its failure must
// not roll back the purge. A failed unlink is a logged orphan. Re-running PurgeOnce
// will not retry it (the row no longer matches), which is the accepted cost of not
// building a blob-GC queue.
func (p *Purger) PurgeOnce(ctx context.Context) (int64, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Collect the ids first, locking them, so the avatar read below and the UPDATE
	// that follows operate on exactly the same set even under a concurrent runner.
	rows, err := tx.Query(ctx, `
		SELECT id FROM users
		WHERE purge_after IS NOT NULL AND purge_after <= NOW()
		FOR UPDATE SKIP LOCKED
	`)
	if err != nil {
		return 0, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	// Blob paths must be read before the rows are deleted. They come from
	// user_avatars rather than from the UPDATE's RETURNING, because RETURNING on an
	// UPDATE in Postgres yields the NEW row -- which is exactly the row with the
	// avatar columns already nulled.
	avatars, err := p.collectAvatars(ctx, tx, ids)
	if err != nil {
		return 0, err
	}

	// Banner URLs, like avatars, must be read before the row is overwritten.
	banners, err := p.collectBanners(ctx, tx, ids)
	if err != nil {
		return 0, err
	}

	// Every column added to the profile surface has to be listed here or the purge
	// silently stops being a purge: a pronoun, a birthday and a custom status line
	// are personal data, and a birthday in particular is the kind of thing an
	// account is deleted to remove.
	if _, err := tx.Exec(ctx, `
		UPDATE users SET
			handle = 'deleted_' || replace(id::text, '-', ''),
			display_name = 'Deleted User',
			avatar_url = '',
			avatar_thumbnail_url = '',
			bio = '',
			banner_url = '',
			pronouns = '',
			birthday_month = NULL,
			birthday_day = NULL,
			birthday_year = NULL,
			birthday_visibility = 'private',
			custom_status_text = '',
			custom_status_emoji = '',
			custom_status_expires_at = NULL,
			invisible = FALSE,
			password_hash = NULL,
			oauth_provider = NULL,
			oauth_subject = NULL,
			purge_after = NULL
		WHERE id = ANY($1)
	`, ids); err != nil {
		return 0, err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM user_avatars WHERE user_id = ANY($1)`, ids); err != nil {
		return 0, err
	}
	// user_connections cascades on users.id, but the row is anonymised rather than
	// deleted, so nothing would ever fire that cascade. Linked external accounts
	// name the person more directly than anything else on the profile.
	if _, err := tx.Exec(ctx, `DELETE FROM user_connections WHERE user_id = ANY($1)`, ids); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM push_devices WHERE user_id = ANY($1)`, ids); err != nil {
		return 0, err
	}

	// audit_log keys actors by the stringified UUID, not by a uuid column.
	actorIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		actorIDs = append(actorIDs, id.String())
	}
	if _, err := tx.Exec(ctx, `
		UPDATE audit_log SET ip_address = NULL, user_agent = NULL
		WHERE actor_id = ANY($1) OR target_id = ANY($1)
	`, actorIDs); err != nil {
		return 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}

	p.unlinkAvatars(avatars)
	p.unlinkBanners(banners)
	return int64(len(ids)), nil
}

// collectBanners reads the purged users' banner URLs inside the transaction, for
// the same reason collectAvatars does: after the anonymising UPDATE the column is
// empty and the file on disk is unreachable.
func (p *Purger) collectBanners(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]string, error) {
	rows, err := tx.Query(ctx,
		`SELECT COALESCE(banner_url, '') FROM users WHERE id = ANY($1) AND COALESCE(banner_url, '') <> ''`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var url string
		if err := rows.Scan(&url); err != nil {
			return nil, err
		}
		out = append(out, url)
	}
	return out, rows.Err()
}

// unlinkBanners best-effort removes purged users' banner files after commit. A
// URL that does not carry the configured storage prefix is counted and skipped
// rather than guessed at; see unlinkAvatars.
func (p *Purger) unlinkBanners(banners []string) {
	if p.storagePath == "" || len(banners) == 0 {
		return
	}
	orphans := 0
	for _, u := range banners {
		rel, ok := relativeStoragePath(p.storageURL, u)
		if !ok {
			orphans++
			continue
		}
		DeleteBannerFile(p.storagePath, rel)
	}
	if orphans > 0 && p.logger != nil {
		p.logger.Warn("purged banners left on disk: stored url did not match the configured storage base",
			zap.Int("orphans", orphans))
	}
}

// collectAvatars reads the avatar blob paths for the given users inside the
// transaction, so the list is consistent with the rows about to be purged.
func (p *Purger) collectAvatars(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]purgedAvatar, error) {
	rows, err := tx.Query(ctx, `SELECT full_url, thumbnail_url FROM user_avatars WHERE user_id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []purgedAvatar
	for rows.Next() {
		var a purgedAvatar
		if err := rows.Scan(&a.full, &a.thumb); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// unlinkAvatars best-effort removes the purged users' avatar files after commit.
//
// user_avatars stores absolute URLs (the upload path writes storageURL + "/" +
// relative), so the base URL has to be stripped back off to get a path relative to
// storagePath. Doing this wrong is silent -- filepath.Join would happily build a
// nonexistent path and os.Remove would ignore the miss -- so a row whose URL does
// not carry the expected prefix is skipped and counted rather than guessed at.
func (p *Purger) unlinkAvatars(avatars []purgedAvatar) {
	if p.storagePath == "" || len(avatars) == 0 {
		return
	}
	prefix := strings.TrimSuffix(p.storageURL, "/") + "/"
	orphans := 0
	for _, a := range avatars {
		full, okFull := strings.CutPrefix(a.full, prefix)
		thumb, okThumb := strings.CutPrefix(a.thumb, prefix)
		if !okFull || !okThumb {
			orphans++
			continue
		}
		DeleteAvatarFiles(p.storagePath, full, thumb)
	}
	if orphans > 0 && p.logger != nil {
		p.logger.Warn("purged avatars left on disk: stored url did not match the configured storage base",
			zap.Int("orphans", orphans), zap.String("expected_prefix", prefix))
	}
}

// RunPurger runs PurgeOnce on a fixed interval until ctx is cancelled, mirroring
// retention.Service.RunPurger. Errors are logged and the loop continues, so a
// transient database problem does not silently stop accounts from ever being
// purged.
func (p *Purger) RunPurger(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			n, err := p.PurgeOnce(ctx)
			if err != nil {
				p.logger.Warn("account purge failed", zap.Error(err))
				continue
			}
			if n > 0 {
				p.logger.Info("account purge", zap.Int64("accounts_purged", n))
			}
		}
	}
}
