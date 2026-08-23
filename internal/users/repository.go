package users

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

// User is the persisted user record. Status stores the user's chosen preference;
// StatusPreference and the effective Status are derived at the service layer.
// PasswordHash and the OAuth fields are nil for accounts lacking that credential,
// and a non-nil DeletedAt marks a soft-deleted account excluded from queries.
//
// Invisible is the second half of the status preference and is stored separately
// from Status on purpose: an invisible user's Status column reads 'offline', so
// the several packages that hand-roll their own `JOIN users` and return
// users.status raw cannot leak the state. See migration 041 and EffectiveStatus.
type User struct {
	ID                 uuid.UUID
	Handle             string
	DisplayName        string
	AvatarURL          string
	AvatarThumbnailURL string
	Bio                string
	Status             string
	PasswordHash       *string
	OAuthProvider      *string
	OAuthSubject       *string
	CreatedAt          time.Time
	DeletedAt          *time.Time
	PurgeAfter         *time.Time
	StatusPreference   string

	// Invisible marks the user as connected-but-rendered-offline. Never returned
	// to anyone but its owner.
	Invisible bool

	// BannerURL is the profile backdrop; empty when unset.
	BannerURL string
	// Pronouns is a short self-description label ("she/her"); empty when unset.
	Pronouns string

	// BirthdayMonth/Day are set together or both nil. BirthdayYear is
	// independently nil when the user withheld it -- see Birthday.
	BirthdayMonth *int16
	BirthdayDay   *int16
	BirthdayYear  *int16
	// BirthdayVisibility is "private" (default), "friends" or "public".
	BirthdayVisibility string

	// CustomStatus* hold the free-text status line. Expiry is applied on read by
	// ActiveCustomStatus, so these may describe an already-expired status.
	CustomStatusText      string
	CustomStatusEmoji     string
	CustomStatusExpiresAt *time.Time
}

// UserAvatar is one entry in a user's avatar history, referencing the stored full
// and thumbnail images.
type UserAvatar struct {
	ID               uuid.UUID
	UserID           uuid.UUID
	FullURL          string
	ThumbnailURL     string
	OriginalFilename string
	SizeBytes        int64
	CreatedAt        time.Time
}

// Repository provides persistence for users and their avatar history. When cache
// is non-nil, reads are served from and writes populate/invalidate an optional
// cache layer; a nil cache disables all caching.
type Repository struct {
	pool  *pgxpool.Pool
	cache *cache.Cache
}

// NewRepository returns a Repository backed by pool with caching disabled.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// NewRepositoryWithCache returns a Repository backed by pool that also reads
// through and invalidates the given cache.
func NewRepositoryWithCache(pool *pgxpool.Pool, c *cache.Cache) *Repository {
	return &Repository{pool: pool, cache: c}
}

const (
	// userCacheTTL is how long a cached full user record stays valid.
	userCacheTTL = 5 * time.Minute
	// userByHandleTTL is how long a cached handle→ID mapping stays valid.
	userByHandleTTL = 5 * time.Minute
)

// userCacheKey returns the cache key for a full user record by ID.
func (r *Repository) userCacheKey(id uuid.UUID) string {
	return fmt.Sprintf("user:%s", id.String())
}

// userHandleCacheKey returns the cache key mapping a handle to a user ID.
func (r *Repository) userHandleCacheKey(handle string) string {
	return fmt.Sprintf("user:handle:%s", handle)
}

// userStatusCacheKey returns the cache key an older build used for a user's raw
// status column.
//
// Nothing writes it any more: the read that justified it returned users.status
// unfiltered, which is precisely the value that must not escape this package now
// that 'invisible' exists as a state. The key is still evicted, because a
// rolling deploy leaves entries written by the previous binary behind and a
// stale one must not outlive the record it describes.
func (r *Repository) userStatusCacheKey(id uuid.UUID) string {
	return fmt.Sprintf("user:status:%s", id.String())
}

// userFullColumns is the SELECT column list matching scanFullUser's scan order.
const userFullColumns = `id, handle, display_name, avatar_url, avatar_thumbnail_url, bio, status, password_hash, oauth_provider, oauth_subject, created_at, deleted_at, purge_after, invisible, COALESCE(banner_url, ''), COALESCE(pronouns, ''), birthday_month, birthday_day, birthday_year, COALESCE(birthday_visibility, 'private'), COALESCE(custom_status_text, ''), COALESCE(custom_status_emoji, ''), custom_status_expires_at`

// scanUserRow scans a full user row in userFullColumns order. Shared by
// scanFullUser and the multi-row readers so the two can never drift out of
// step -- they did not used to be shared, and a column added to one list but not
// the other is a scan error that only shows up on the batch path.
func scanUserRow(row pgx.Row, user *User) error {
	return row.Scan(
		&user.ID, &user.Handle, &user.DisplayName,
		&user.AvatarURL, &user.AvatarThumbnailURL,
		&user.Bio, &user.Status, &user.PasswordHash,
		&user.OAuthProvider, &user.OAuthSubject,
		&user.CreatedAt, &user.DeletedAt, &user.PurgeAfter,
		&user.Invisible, &user.BannerURL, &user.Pronouns,
		&user.BirthdayMonth, &user.BirthdayDay, &user.BirthdayYear,
		&user.BirthdayVisibility,
		&user.CustomStatusText, &user.CustomStatusEmoji, &user.CustomStatusExpiresAt,
	)
}

// scanFullUser scans a full user row (in userFullColumns order), mapping
// pgx.ErrNoRows to a NotFound error.
func scanFullUser(row pgx.Row) (*User, error) {
	user := &User{}
	err := scanUserRow(row, user)
	if err == pgx.ErrNoRows {
		return nil, errors.NotFound("user not found")
	}
	if err != nil {
		return nil, err
	}
	return user, nil
}

// Create inserts a new user, assigning a random ID if unset and populating
// CreatedAt from the DB. On success it warms the user and handle caches.
func (r *Repository) Create(ctx context.Context, user *User) error {
	query := `
		INSERT INTO users (id, handle, display_name, avatar_url, avatar_thumbnail_url, bio, password_hash, oauth_provider, oauth_subject)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING created_at
	`
	if user.ID == uuid.Nil {
		user.ID = uuid.New()
	}

	err := r.pool.QueryRow(ctx, query,
		user.ID, user.Handle, user.DisplayName,
		user.AvatarURL, user.AvatarThumbnailURL,
		user.Bio, user.PasswordHash,
		user.OAuthProvider, user.OAuthSubject,
	).Scan(&user.CreatedAt)
	if err != nil {
		return err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, r.userCacheKey(user.ID), user, userCacheTTL)
		_ = r.cache.Set(ctx, r.userHandleCacheKey(user.Handle), user.ID, userByHandleTTL)
	}
	return nil
}

// GetByID returns the non-deleted user with the given ID, reading through the
// cache when enabled and caching the result on a miss. Returns NotFound if absent.
func (r *Repository) GetByID(ctx context.Context, id uuid.UUID) (*User, error) {
	if r.cache != nil {
		var cached User
		if err := r.cache.Get(ctx, r.userCacheKey(id), &cached); err == nil {
			return &cached, nil
		}
	}

	query := fmt.Sprintf(`SELECT %s FROM users WHERE id = $1 AND deleted_at IS NULL`, userFullColumns)
	user, err := scanFullUser(r.pool.QueryRow(ctx, query, id))
	if err != nil {
		return nil, err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, r.userCacheKey(id), user, userCacheTTL)
	}
	return user, nil
}

// GetByHandle returns the non-deleted user with the given handle. A cache hit on
// the handle→ID mapping is resolved via GetByID; on a miss it queries and warms
// both the user and handle caches. Returns NotFound if absent.
func (r *Repository) GetByHandle(ctx context.Context, handle string) (*User, error) {
	if r.cache != nil {
		var userID uuid.UUID
		if err := r.cache.Get(ctx, r.userHandleCacheKey(handle), &userID); err == nil {
			return r.GetByID(ctx, userID)
		}
	}

	query := fmt.Sprintf(`SELECT %s FROM users WHERE handle = $1 AND deleted_at IS NULL`, userFullColumns)
	user, err := scanFullUser(r.pool.QueryRow(ctx, query, handle))
	if err != nil {
		return nil, err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, r.userCacheKey(user.ID), user, userCacheTTL)
		_ = r.cache.Set(ctx, r.userHandleCacheKey(handle), user.ID, userByHandleTTL)
	}
	return user, nil
}

// GetByOAuth returns the non-deleted user matching the OAuth provider/subject
// pair, caching the result by ID. Returns NotFound if absent.
func (r *Repository) GetByOAuth(ctx context.Context, provider, subject string) (*User, error) {
	query := fmt.Sprintf(`SELECT %s FROM users WHERE oauth_provider = $1 AND oauth_subject = $2 AND deleted_at IS NULL`, userFullColumns)
	user, err := scanFullUser(r.pool.QueryRow(ctx, query, provider, subject))
	if err != nil {
		return nil, err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, r.userCacheKey(user.ID), user, userCacheTTL)
	}
	return user, nil
}

// Update writes the user's display name, avatar URLs, and bio, and invalidates the
// cached user record. Returns NotFound if the user is missing or soft-deleted.
func (r *Repository) Update(ctx context.Context, user *User) error {
	query := `UPDATE users SET display_name = $2, avatar_url = $3, avatar_thumbnail_url = $4, bio = $5 WHERE id = $1 AND deleted_at IS NULL`

	result, err := r.pool.Exec(ctx, query,
		user.ID, user.DisplayName, user.AvatarURL, user.AvatarThumbnailURL, user.Bio,
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("user not found")
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.userCacheKey(user.ID))
	}
	return nil
}

// UpdatePasswordByHandle sets the bcrypt password hash for the user with the given
// handle and invalidates their cached record (which carries the hash), so a running
// server picks up the change immediately rather than after TTL. Returns false if no
// such user exists.
func (r *Repository) UpdatePasswordByHandle(ctx context.Context, handle, passwordHash string) (bool, error) {
	var id uuid.UUID
	err := r.pool.QueryRow(ctx,
		`UPDATE users SET password_hash = $2 WHERE handle = $1 RETURNING id`, handle, passwordHash,
	).Scan(&id)
	if err == pgx.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.userCacheKey(id))
	}
	return true, nil
}

// UpdateAvatar sets the user's current avatar and thumbnail URLs and invalidates
// the cached user record. Returns NotFound if the user is missing or soft-deleted.
func (r *Repository) UpdateAvatar(ctx context.Context, id uuid.UUID, avatarURL, thumbnailURL string) error {
	query := `UPDATE users SET avatar_url = $2, avatar_thumbnail_url = $3 WHERE id = $1 AND deleted_at IS NULL`
	result, err := r.pool.Exec(ctx, query, id, avatarURL, thumbnailURL)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("user not found")
	}
	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.userCacheKey(id))
	}
	return nil
}

// UpdateStatus persists the user's status preference as the pair (rendered
// status, invisible flag), refreshes the cached status entry, and invalidates the
// cached full user record. Returns NotFound if the user is missing or soft-deleted.
//
// The caller must pass a status that is safe to render raw -- for an invisible
// user that is StatusOffline, with invisible true. Writing 'invisible' into the
// status column would publish the state to every package that selects it without
// going through EffectiveStatus; see migration 041.
func (r *Repository) UpdateStatus(ctx context.Context, id uuid.UUID, status string, invisible bool) error {
	query := `UPDATE users SET status = $2, invisible = $3 WHERE id = $1 AND deleted_at IS NULL`
	result, err := r.pool.Exec(ctx, query, id, status, invisible)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("user not found")
	}
	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.userCacheKey(id), r.userStatusCacheKey(id))
	}
	return nil
}

// GetMultipleByIDs returns the non-deleted users for the given IDs. With caching
// enabled it serves cache hits first and queries only the missing IDs, warming the
// cache for each fetched user; order is not guaranteed and missing users are omitted.
func (r *Repository) GetMultipleByIDs(ctx context.Context, ids []uuid.UUID) ([]*User, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	users := make([]*User, 0, len(ids))
	missingIDs := make([]uuid.UUID, 0)

	if r.cache != nil {
		for _, id := range ids {
			var cached User
			if err := r.cache.Get(ctx, r.userCacheKey(id), &cached); err == nil {
				users = append(users, &cached)
			} else {
				missingIDs = append(missingIDs, id)
			}
		}
		if len(missingIDs) == 0 {
			return users, nil
		}
	} else {
		missingIDs = ids
	}

	query := fmt.Sprintf(`SELECT %s FROM users WHERE id = ANY($1) AND deleted_at IS NULL`, userFullColumns)
	rows, err := r.pool.Query(ctx, query, missingIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		user := &User{}
		if err := scanUserRow(rows, user); err != nil {
			return nil, err
		}
		users = append(users, user)
		if r.cache != nil {
			_ = r.cache.Set(ctx, r.userCacheKey(user.ID), user, userCacheTTL)
		}
	}
	return users, rows.Err()
}

// Search returns up to limit non-deleted users whose handle or display name
// matches query (case-insensitive substring), ranked with exact and prefix handle
// matches first.
func (r *Repository) Search(ctx context.Context, query string, limit int) ([]*User, error) {
	// invisible is selected alongside status because the two together are the
	// preference; a reader that took status alone would treat an invisible user as
	// a plain offline one. Both paths render "offline" today, but the pair keeps
	// storedPreference honest wherever it is called.
	sqlQuery := `
		SELECT id, handle, display_name, avatar_url, avatar_thumbnail_url, status, invisible, created_at
		FROM users
		WHERE deleted_at IS NULL
		AND (handle ILIKE '%' || $1 || '%' OR display_name ILIKE '%' || $1 || '%')
		ORDER BY
			CASE WHEN handle = $1 THEN 0
			     WHEN handle ILIKE $1 || '%' THEN 1
			     ELSE 2
			END, handle
		LIMIT $2
	`
	rows, err := r.pool.Query(ctx, sqlQuery, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []*User
	for rows.Next() {
		user := &User{}
		if err := rows.Scan(
			&user.ID, &user.Handle, &user.DisplayName,
			&user.AvatarURL, &user.AvatarThumbnailURL,
			&user.Status, &user.Invisible, &user.CreatedAt,
		); err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

// ListByIDs returns the non-deleted users for the given IDs (including bio),
// bypassing the cache; returns nil when ids is empty.
func (r *Repository) ListByIDs(ctx context.Context, ids []uuid.UUID) ([]*User, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query := `
		SELECT id, handle, display_name, avatar_url, avatar_thumbnail_url, status, invisible, bio, created_at
		FROM users WHERE id = ANY($1) AND deleted_at IS NULL
	`
	rows, err := r.pool.Query(ctx, query, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []*User
	for rows.Next() {
		user := &User{}
		if err := rows.Scan(
			&user.ID, &user.Handle, &user.DisplayName,
			&user.AvatarURL, &user.AvatarThumbnailURL,
			&user.Status, &user.Invisible, &user.Bio, &user.CreatedAt,
		); err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	return users, rows.Err()
}

// InvalidateCache evicts the user's cached record, handle mapping, and status. It
// looks up the user to learn the handle key; if that lookup fails it still deletes
// the ID-keyed record. A no-op when caching is disabled.
//
// Do NOT use this after soft-deleting a user: its GetByID filters deleted_at IS
// NULL, so post-delete it takes the error branch and leaves the handle key alive.
// Use InvalidateCacheFor, which needs no lookup.
func (r *Repository) InvalidateCache(ctx context.Context, userID uuid.UUID) error {
	if r.cache == nil {
		return nil
	}
	user, err := r.GetByID(ctx, userID)
	if err != nil {
		return r.cache.Delete(ctx, r.userCacheKey(userID))
	}
	return r.cache.Delete(ctx,
		r.userCacheKey(userID),
		r.userHandleCacheKey(user.Handle),
		r.userStatusCacheKey(userID),
	)
}

// InvalidateCacheFor evicts all three of a user's cache keys unconditionally, using
// a handle the caller already holds instead of looking one up.
//
// This exists because InvalidateCache cannot do the job once deleted_at is set, and
// the resulting failure is both intermittent and ordered exactly wrong. Post-delete,
// if user:<id> happens to be cold, InvalidateCache's GetByID misses the cache, hits
// the deleted_at-filtered query, errors, and deletes only user:<id> -- leaving
// user:handle:<h> pointing at the id. GetByHandle then resolves that stale key to
// the id and calls GetByID, which now also misses and 404s. But if user:<id>
// happened to be warm, GetByHandle returns the deleted user in full. Whether a
// soft-deleted account stays readable by handle would depend on which of two keys
// was warm. Callers that soft-delete must capture the handle before the write and
// call this.
func (r *Repository) InvalidateCacheFor(ctx context.Context, userID uuid.UUID, handle string) error {
	if r.cache == nil {
		return nil
	}
	return r.cache.Delete(ctx,
		r.userCacheKey(userID),
		r.userHandleCacheKey(handle),
		r.userStatusCacheKey(userID),
	)
}

// --- Account deletion ---

// GracePeriod is how long a deleted account stays recoverable before the purger
// may anonymise it. Fourteen days is long enough to cover a holiday and a
// forgotten password reset, which are the two realistic "I changed my mind" paths.
const GracePeriod = 14 * 24 * time.Hour

// GetByHandleIncludingDeleted returns the user with the given handle even when the
// account is soft-deleted, bypassing the read cache.
//
// This and GetByOAuthIncludingDeleted are the ONLY queries permitted to see
// soft-deleted rows; every other read keeps the deleted_at IS NULL filter, which is
// what makes a deletion request take effect everywhere at once. They exist for
// exactly two callers: login (which must find the account in order to cancel the
// deletion) and registration (which must keep the handle reserved).
//
// The cache bypass is not an optimisation: user:<id> may hold a pre-delete copy
// with deleted_at nil, and a caller that trusted it would resurrect the account.
func (r *Repository) GetByHandleIncludingDeleted(ctx context.Context, handle string) (*User, error) {
	query := fmt.Sprintf(`SELECT %s FROM users WHERE handle = $1`, userFullColumns)
	return scanFullUser(r.pool.QueryRow(ctx, query, handle))
}

// GetByOAuthIncludingDeleted returns the user matching the OAuth provider/subject
// pair even when soft-deleted, bypassing the read cache. See
// GetByHandleIncludingDeleted for why this exception exists.
func (r *Repository) GetByOAuthIncludingDeleted(ctx context.Context, provider, subject string) (*User, error) {
	query := fmt.Sprintf(`SELECT %s FROM users WHERE oauth_provider = $1 AND oauth_subject = $2`, userFullColumns)
	return scanFullUser(r.pool.QueryRow(ctx, query, provider, subject))
}

// MarkDeleted soft-deletes the user and sets the purge deadline, returning that
// deadline. It returns NotFound if the user is missing or already deleted, so a
// double request cannot silently extend the grace period.
//
// deleted_at and purge_after are stamped from the same NOW() in one statement,
// which is what keeps "deleted" and "recoverable until" from drifting apart.
func (r *Repository) MarkDeleted(ctx context.Context, id uuid.UUID, grace time.Duration) (time.Time, error) {
	var purgeAfter time.Time
	err := r.pool.QueryRow(ctx, `
		UPDATE users
		SET deleted_at = NOW(), purge_after = NOW() + $2::interval
		WHERE id = $1 AND deleted_at IS NULL
		RETURNING purge_after
	`, id, grace.String()).Scan(&purgeAfter)
	if err == pgx.ErrNoRows {
		return time.Time{}, errors.NotFound("user not found")
	}
	if err != nil {
		return time.Time{}, err
	}
	return purgeAfter, nil
}

// CancelDeletion restores a soft-deleted account that is still inside its grace
// period, reporting whether a row was actually restored.
//
// false means the purger already won the race (or there was nothing pending). The
// purge_after > NOW() predicate is the point: once the deadline passes the row
// belongs to the purger, and resurrecting it would hand back an account whose data
// is about to be, or has just been, anonymised.
func (r *Repository) CancelDeletion(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE users SET deleted_at = NULL, purge_after = NULL
		WHERE id = $1 AND deleted_at IS NOT NULL AND purge_after > NOW()
	`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// DeleteRefreshTokens removes every refresh token for the user, ending all their
// sessions. Called on deletion so an already-issued token cannot keep a
// pending-deletion account alive.
func (r *Repository) DeleteRefreshTokens(ctx context.Context, id uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM refresh_tokens WHERE user_id = $1`, id)
	return err
}

// --- Avatar History ---

// CreateUserAvatar inserts a new avatar history entry, assigning a random ID if
// unset and populating CreatedAt from the DB.
func (r *Repository) CreateUserAvatar(ctx context.Context, av *UserAvatar) error {
	if av.ID == uuid.Nil {
		av.ID = uuid.New()
	}
	query := `
		INSERT INTO user_avatars (id, user_id, full_url, thumbnail_url, original_filename, size_bytes)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING created_at
	`
	return r.pool.QueryRow(ctx, query,
		av.ID, av.UserID, av.FullURL, av.ThumbnailURL, av.OriginalFilename, av.SizeBytes,
	).Scan(&av.CreatedAt)
}

// GetUserAvatar returns the avatar history entry by ID, or NotFound if absent.
func (r *Repository) GetUserAvatar(ctx context.Context, id uuid.UUID) (*UserAvatar, error) {
	query := `SELECT id, user_id, full_url, thumbnail_url, original_filename, size_bytes, created_at FROM user_avatars WHERE id = $1`
	av := &UserAvatar{}
	err := r.pool.QueryRow(ctx, query, id).Scan(
		&av.ID, &av.UserID, &av.FullURL, &av.ThumbnailURL,
		&av.OriginalFilename, &av.SizeBytes, &av.CreatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, errors.NotFound("avatar not found")
	}
	return av, err
}

// ListUserAvatars returns a user's avatar history newest-first; limit is clamped
// to the range (0, MaxAvatarHistory].
func (r *Repository) ListUserAvatars(ctx context.Context, userID uuid.UUID, limit int) ([]*UserAvatar, error) {
	if limit <= 0 || limit > MaxAvatarHistory {
		limit = MaxAvatarHistory
	}
	query := `SELECT id, user_id, full_url, thumbnail_url, original_filename, size_bytes, created_at
		FROM user_avatars WHERE user_id = $1 ORDER BY created_at DESC LIMIT $2`
	rows, err := r.pool.Query(ctx, query, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var avatars []*UserAvatar
	for rows.Next() {
		av := &UserAvatar{}
		if err := rows.Scan(&av.ID, &av.UserID, &av.FullURL, &av.ThumbnailURL,
			&av.OriginalFilename, &av.SizeBytes, &av.CreatedAt); err != nil {
			return nil, err
		}
		avatars = append(avatars, av)
	}
	return avatars, rows.Err()
}

// DeleteUserAvatar removes an avatar history entry by ID, returning NotFound if it
// did not exist.
func (r *Repository) DeleteUserAvatar(ctx context.Context, id uuid.UUID) error {
	query := `DELETE FROM user_avatars WHERE id = $1`
	result, err := r.pool.Exec(ctx, query, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("avatar not found")
	}
	return nil
}

// CountUserAvatars returns how many avatar history entries the user has, used to
// enforce MaxAvatarHistory.
func (r *Repository) CountUserAvatars(ctx context.Context, userID uuid.UUID) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_avatars WHERE user_id = $1`, userID).Scan(&count)
	return count, err
}

// GetOldestUserAvatar returns the user's oldest avatar entry (the pruning
// candidate), or nil, nil if they have none.
func (r *Repository) GetOldestUserAvatar(ctx context.Context, userID uuid.UUID) (*UserAvatar, error) {
	query := `SELECT id, user_id, full_url, thumbnail_url, original_filename, size_bytes, created_at
		FROM user_avatars WHERE user_id = $1 ORDER BY created_at ASC LIMIT 1`
	av := &UserAvatar{}
	err := r.pool.QueryRow(ctx, query, userID).Scan(
		&av.ID, &av.UserID, &av.FullURL, &av.ThumbnailURL,
		&av.OriginalFilename, &av.SizeBytes, &av.CreatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return av, err
}

// GetLatestUserAvatar returns the user's most recent avatar entry (used to
// fall back to after deletion), or nil, nil if they have none.
func (r *Repository) GetLatestUserAvatar(ctx context.Context, userID uuid.UUID) (*UserAvatar, error) {
	query := `SELECT id, user_id, full_url, thumbnail_url, original_filename, size_bytes, created_at
		FROM user_avatars WHERE user_id = $1 ORDER BY created_at DESC LIMIT 1`
	av := &UserAvatar{}
	err := r.pool.QueryRow(ctx, query, userID).Scan(
		&av.ID, &av.UserID, &av.FullURL, &av.ThumbnailURL,
		&av.OriginalFilename, &av.SizeBytes, &av.CreatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return av, err
}

// GetStatusPreference reads the user's stored status preference and normalizes it
// to one of StatusInvisible, StatusDND, StatusOffline, or StatusOnline (the
// default for any other value).
//
// The invisible flag wins over the status column because the two are written as a
// pair: going invisible stores ('offline', true), so reading the column alone
// would report a plain offline user and the caller would lose the ability to
// suppress presence fan-out. This is the one place the pair is put back together.
func (r *Repository) GetStatusPreference(ctx context.Context, userID uuid.UUID) (string, error) {
	var status string
	var invisible bool

	err := r.pool.QueryRow(ctx,
		`SELECT COALESCE(status, 'online'), invisible FROM users WHERE id = $1`,
		userID,
	).Scan(&status, &invisible)
	if err != nil {
		return "", err
	}
	if invisible {
		return StatusInvisible, nil
	}

	switch status {
	case StatusDND:
		return StatusDND, nil
	case StatusOffline:
		return StatusOffline, nil
	default:
		return StatusOnline, nil
	}
}

// --- Profile ---

// UpdateProfileDetails writes the profile fields that UpdateUserProfile owns and
// invalidates the cached user record. Every argument is applied unconditionally,
// so the caller is responsible for having merged partial input over the current
// row first. Returns NotFound if the user is missing or soft-deleted.
func (r *Repository) UpdateProfileDetails(ctx context.Context, u *User) error {
	result, err := r.pool.Exec(ctx, `
		UPDATE users SET
			display_name = $2,
			bio = $3,
			pronouns = $4,
			birthday_month = $5,
			birthday_day = $6,
			birthday_year = $7,
			birthday_visibility = $8
		WHERE id = $1 AND deleted_at IS NULL
	`, u.ID, u.DisplayName, u.Bio, u.Pronouns,
		u.BirthdayMonth, u.BirthdayDay, u.BirthdayYear, u.BirthdayVisibility)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("user not found")
	}
	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.userCacheKey(u.ID))
	}
	return nil
}

// UpdateBanner sets the user's banner URL (empty to clear it) and returns the URL
// that was previously stored, so the caller can unlink the superseded file. It
// returns NotFound if the user is missing or soft-deleted.
//
// The previous URL is captured by a locking CTE in the same statement rather
// than by a preceding SELECT. Two concurrent banner uploads that each
// read-then-wrote would both observe the same old value, so both would try to
// unlink it and neither would unlink the file the other superseded -- leaving a
// blob on disk that no row references and nothing will ever collect. Postgres
// cannot return the pre-update row from RETURNING, hence the CTE.
func (r *Repository) UpdateBanner(ctx context.Context, id uuid.UUID, bannerURL string) (string, error) {
	var previous string
	err := r.pool.QueryRow(ctx, `
		WITH prev AS (
			SELECT id, COALESCE(banner_url, '') AS old_url
			FROM users WHERE id = $1 AND deleted_at IS NULL
			FOR UPDATE
		)
		UPDATE users SET banner_url = $2
		FROM prev WHERE users.id = prev.id
		RETURNING prev.old_url
	`, id, bannerURL).Scan(&previous)
	if err == pgx.ErrNoRows {
		return "", errors.NotFound("user not found")
	}
	if err != nil {
		return "", err
	}
	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.userCacheKey(id))
	}
	return previous, nil
}

// SetCustomStatus writes the user's custom status line; expiresAt may be nil for
// one that persists until changed. Returns NotFound if the user is missing or
// soft-deleted.
func (r *Repository) SetCustomStatus(ctx context.Context, id uuid.UUID, text, emoji string, expiresAt *time.Time) error {
	result, err := r.pool.Exec(ctx, `
		UPDATE users SET custom_status_text = $2, custom_status_emoji = $3, custom_status_expires_at = $4
		WHERE id = $1 AND deleted_at IS NULL
	`, id, text, emoji, expiresAt)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("user not found")
	}
	if r.cache != nil {
		_ = r.cache.Delete(ctx, r.userCacheKey(id))
	}
	return nil
}

// AreFriends reports whether two users have an accepted friendship, which is what
// the "friends" birthday visibility level resolves against.
//
// The pair is stored ordered (user_id1 < user_id2), so both orderings are matched
// explicitly rather than relying on the caller to sort them.
func (r *Repository) AreFriends(ctx context.Context, a, b uuid.UUID) (bool, error) {
	if a == b {
		return false, nil
	}
	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM friendships
			WHERE (user_id1 = $1 AND user_id2 = $2) OR (user_id1 = $2 AND user_id2 = $1)
		)
	`, a, b).Scan(&exists)
	return exists, err
}

// --- Connected accounts ---

// connectionColumns is the SELECT column list matching scanConnection's order.
const connectionColumns = `id, user_id, provider, external_id, display_name, profile_url, verified, visible, created_at`

// scanConnection scans one user_connections row in connectionColumns order.
func scanConnection(row pgx.Row, c *Connection) error {
	return row.Scan(&c.ID, &c.UserID, &c.Provider, &c.ExternalID,
		&c.DisplayName, &c.ProfileURL, &c.Verified, &c.Visible, &c.CreatedAt)
}

// CreateConnection inserts (or updates in place) a linked external account and
// returns the stored row.
//
// It upserts on (user_id, provider, external_id) rather than erroring on a
// duplicate: re-linking an account the user already linked is a retry, not a
// conflict, and the natural client behaviour after a failed OAuth round trip is
// to submit the same pair again.
func (r *Repository) CreateConnection(ctx context.Context, c *Connection) error {
	if c.ID == uuid.Nil {
		c.ID = uuid.New()
	}
	query := fmt.Sprintf(`
		INSERT INTO user_connections (id, user_id, provider, external_id, display_name, profile_url, verified, visible)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (user_id, provider, external_id) DO UPDATE
		SET display_name = EXCLUDED.display_name,
		    profile_url  = EXCLUDED.profile_url,
		    visible      = EXCLUDED.visible
		RETURNING %s
	`, connectionColumns)
	return scanConnection(r.pool.QueryRow(ctx, query,
		c.ID, c.UserID, c.Provider, c.ExternalID, c.DisplayName, c.ProfileURL, c.Verified, c.Visible), c)
}

// GetConnection returns one connection by ID, or NotFound if absent.
func (r *Repository) GetConnection(ctx context.Context, id uuid.UUID) (*Connection, error) {
	c := &Connection{}
	err := scanConnection(r.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM user_connections WHERE id = $1`, connectionColumns), id), c)
	if err == pgx.ErrNoRows {
		return nil, errors.NotFound("connection not found")
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// ListConnections returns a user's connections oldest-first. When visibleOnly is
// set, hidden connections are excluded by the query rather than filtered by the
// caller, so a caller that forgets to filter cannot leak them.
func (r *Repository) ListConnections(ctx context.Context, userID uuid.UUID, visibleOnly bool) ([]*Connection, error) {
	query := fmt.Sprintf(`SELECT %s FROM user_connections WHERE user_id = $1`, connectionColumns)
	if visibleOnly {
		query += ` AND visible`
	}
	query += ` ORDER BY created_at, id`

	rows, err := r.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*Connection
	for rows.Next() {
		c := &Connection{}
		if err := scanConnection(rows, c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// CountConnections returns how many connections the user has, used to enforce
// MaxConnectionsPerUser.
func (r *Repository) CountConnections(ctx context.Context, userID uuid.UUID) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_connections WHERE user_id = $1`, userID).Scan(&n)
	return n, err
}

// UpdateConnection writes a connection's display name, profile URL and visibility
// and returns the stored row. Ownership is enforced in the WHERE clause, so a
// caller cannot edit somebody else's connection even if it passes a valid ID.
func (r *Repository) UpdateConnection(ctx context.Context, c *Connection) error {
	query := fmt.Sprintf(`
		UPDATE user_connections
		SET display_name = $3, profile_url = $4, visible = $5
		WHERE id = $1 AND user_id = $2
		RETURNING %s
	`, connectionColumns)
	err := scanConnection(r.pool.QueryRow(ctx, query,
		c.ID, c.UserID, c.DisplayName, c.ProfileURL, c.Visible), c)
	if err == pgx.ErrNoRows {
		return errors.NotFound("connection not found")
	}
	return err
}

// DeleteConnection removes one of the user's connections, returning NotFound when
// it does not exist or belongs to somebody else.
func (r *Repository) DeleteConnection(ctx context.Context, userID, id uuid.UUID) error {
	tag, err := r.pool.Exec(ctx, `DELETE FROM user_connections WHERE id = $1 AND user_id = $2`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.NotFound("connection not found")
	}
	return nil
}
