package guilds

import (
	"context"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Guild is a server container: the parent of channels and the scope of
// membership, bans, and settings. The pointer fields are nil when unset (they are
// nullable columns); DeletedAt is nil unless the guild has been soft-deleted, and
// every read filters on deleted_at IS NULL.
//
// MemberCount is denormalized on the guilds row and maintained by the
// trg_guild_member_count trigger — it is read-only from Go. Writing it here would
// race the trigger and corrupt discovery ordering, which indexes that column.
type Guild struct {
	ID               uuid.UUID
	Name             string
	Description      string
	OwnerID          uuid.UUID
	Region           string
	IconURL          *string
	BannerURL        *string
	SplashURL        *string
	IsPublic         bool
	VanityURL        *string
	DiscoverySummary string
	DiscoveryTags    []string
	MemberCount      int
	SystemChannelID  *uuid.UUID
	RulesChannelID   *uuid.UUID
	AFKChannelID     *uuid.UUID
	AFKTimeoutSecs   int
	CreatedAt        time.Time
	DeletedAt        *time.Time
}

// Member is a user's membership in a guild.
//
// RoleIDs are the roles the member has been granted, read from role_members. It
// does NOT include the guild's @everyone role: @everyone is implied by membership
// and is never stored as a role_members row, which is also what the permission
// resolver expects (permissions.Snapshot.Everyone carries it separately). The
// slice is descriptive only — this package resolves no permissions from it, it
// just reports what the member holds.
//
// Nickname and AvatarURL are per-guild overrides and are nil when unset; Status is
// joined in from the users table as the status PREFERENCE, not an effective
// status -- Service.resolveMemberStatus combines it with live presence before
// anything renders it. It is not stored
// membership state. TimeoutUntil is nil unless the member is currently timed out.
type Member struct {
	GuildID      uuid.UUID
	UserID       uuid.UUID
	RoleIDs      []uuid.UUID
	Nickname     *string
	AvatarURL    *string
	Status       string
	JoinedAt     time.Time
	TimeoutUntil *time.Time
}

// Repository owns the guild, membership, ban, mute, settings, and word-filter
// tables. cache is nil unless the repository was built with
// NewRepositoryWithCache; every method guards on cache != nil, so an uncached
// repository is fully functional.
type Repository struct {
	pool  *pgxpool.Pool
	cache *cache.Cache
}

// NewRepository builds a guilds Repository with caching disabled.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// NewRepositoryWithCache builds a guilds Repository that caches guild records and
// guild settings; mutations invalidate the affected keys. Member reads stay
// uncached on purpose — a Member carries presence-derived status.
func NewRepositoryWithCache(pool *pgxpool.Pool, c *cache.Cache) *Repository {
	return &Repository{pool: pool, cache: c}
}

// guildCacheTTL is how long a guild record is cached.
const guildCacheTTL = 5 * time.Minute

// uniqueViolation is the Postgres SQLSTATE for a unique-constraint breach, used to
// turn a vanity-url collision into a Conflict instead of an opaque Internal.
const uniqueViolation = "23505"

// guildColumnsTemplate is the shared SELECT list for a guild row, kept in one
// place so every query below stays in step with scanGuild. {a} is the table alias,
// substituted by guildColumnsFor; every column is qualified so adding a
// same-named column to a joined table can never make a query ambiguous.
const guildColumnsTemplate = `
	{a}.id, {a}.name, {a}.description, {a}.owner_id, COALESCE({a}.region, ''),
	{a}.icon_url, {a}.banner_url, {a}.splash_url, {a}.is_public, {a}.vanity_url,
	{a}.discovery_summary, {a}.discovery_tags, {a}.member_count,
	{a}.system_channel_id, {a}.rules_channel_id, {a}.afk_channel_id, {a}.afk_timeout_secs,
	{a}.created_at, {a}.deleted_at
`

// guildColumnsFor renders the guild SELECT list for a given table alias.
func guildColumnsFor(alias string) string {
	return strings.ReplaceAll(guildColumnsTemplate, "{a}", alias)
}

// rowScanner is satisfied by both pgx.Row and pgx.Rows, letting scanGuild serve
// single-row and multi-row queries alike.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanGuild reads one guild row selected with guildColumnsFor.
func scanGuild(row rowScanner) (*Guild, error) {
	g := &Guild{}
	err := row.Scan(
		&g.ID, &g.Name, &g.Description, &g.OwnerID, &g.Region,
		&g.IconURL, &g.BannerURL, &g.SplashURL, &g.IsPublic, &g.VanityURL,
		&g.DiscoverySummary, &g.DiscoveryTags, &g.MemberCount,
		&g.SystemChannelID, &g.RulesChannelID, &g.AFKChannelID, &g.AFKTimeoutSecs,
		&g.CreatedAt, &g.DeletedAt,
	)
	if err != nil {
		return nil, err
	}
	return g, nil
}

// guildCacheKey is the cache key for a single guild record.
func guildCacheKey(id uuid.UUID) string {
	return fmt.Sprintf("guild:%s", id)
}

// Create inserts a guild together with its owner's membership and the guild's
// @everyone role, in one transaction.
//
// The three writes are deliberately inseparable. guilds.owner_id is NOT NULL and
// every authorization path (and LeaveGuild's refusal to let an owner leave)
// assumes the owner is a live member, so a guild that briefly existed without its
// owner's membership row would be a guild nobody could administer. The @everyone
// role is load-bearing for the same reason from the other direction: nothing in
// the schema creates one, and the permission resolver reads a guild without an
// @everyone role as granting every member exactly zero bits — a guild that would
// look normal and in which nobody could do anything.
//
// The owner's membership carries no role grant. Ownership is guilds.owner_id and
// the resolver expands it to every permission on its own; writing an owner role
// as well would create a second, drifting source for the same fact.
//
// It assigns a UUID when none is set, fills CreatedAt from the DB, and sets
// MemberCount to the 1 that the member-count trigger just recorded.
func (r *Repository) Create(ctx context.Context, g *Guild) error {
	if g.ID == uuid.Nil {
		g.ID = uuid.New()
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	err = tx.QueryRow(ctx, `
		INSERT INTO guilds (
			id, name, description, owner_id, region, icon_url, banner_url, splash_url,
			is_public, discovery_summary, discovery_tags, afk_timeout_secs
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		RETURNING created_at
	`,
		g.ID, g.Name, g.Description, g.OwnerID, nullableRegion(g.Region),
		g.IconURL, g.BannerURL, g.SplashURL, g.IsPublic,
		g.DiscoverySummary, discoveryTags(g.DiscoveryTags), g.AFKTimeoutSecs,
	).Scan(&g.CreatedAt)
	if err != nil {
		return err
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO guild_members (guild_id, user_id) VALUES ($1, $2)`,
		g.ID, g.OwnerID,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO guild_roles (guild_id, name, position, permissions, is_default, managed)
		VALUES ($1, '@everyone', 0, $2, true, true)
	`, g.ID, int64(permissions.DefaultEveryone)); err != nil {
		return err
	}

	// Seed a text and a voice channel, matching what migration 025 gave every
	// backfilled guild. A guild with no channels has nowhere to post and nowhere
	// to talk, so it is not a usable guild -- which is why this is inside the
	// transaction rather than a follow-up call. Doing it afterwards would let a
	// crash in between leave a guild permanently empty.
	//
	// The rows are written here rather than through internal/channels because
	// they must share this transaction; channels owns the table everywhere else.
	if err := tx.QueryRow(ctx, `
		INSERT INTO channels (guild_id, name, type, created_by, position)
		VALUES ($1, 'general', 0, $2, 0)
		RETURNING id
	`, g.ID, g.OwnerID).Scan(&g.SystemChannelID); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO channels (guild_id, name, type, created_by, position, region)
		VALUES ($1, 'General Voice', 1, $2, 1, $3)
	`, g.ID, g.OwnerID, nullableRegion(g.Region)); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx,
		`UPDATE guilds SET system_channel_id = $2 WHERE id = $1`,
		g.ID, g.SystemChannelID,
	); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	g.MemberCount = 1

	if r.cache != nil {
		_ = r.cache.Set(ctx, guildCacheKey(g.ID), g, guildCacheTTL)
	}

	return nil
}

// nullableRegion maps the empty region string to NULL, matching the nullable
// column (COALESCE on read gives "" back).
func nullableRegion(region string) *string {
	if region == "" {
		return nil
	}
	return &region
}

// discoveryTags normalizes a nil tag slice to an empty one, because the column is
// NOT NULL DEFAULT '{}' and a nil slice would be encoded as SQL NULL.
func discoveryTags(tags []string) []string {
	if tags == nil {
		return []string{}
	}
	return tags
}

// GetByID returns a non-deleted guild, served from cache when present and
// back-filled on a miss. Returns NotFound for missing or soft-deleted guilds.
func (r *Repository) GetByID(ctx context.Context, id uuid.UUID) (*Guild, error) {
	if r.cache != nil {
		var cached Guild
		if err := r.cache.Get(ctx, guildCacheKey(id), &cached); err == nil {
			return &cached, nil
		}
	}

	g, err := scanGuild(r.pool.QueryRow(ctx,
		`SELECT `+guildColumnsFor("g")+` FROM guilds g WHERE g.id = $1 AND g.deleted_at IS NULL`, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("guild not found")
	}
	if err != nil {
		return nil, err
	}

	if r.cache != nil {
		_ = r.cache.Set(ctx, guildCacheKey(id), g, guildCacheTTL)
	}

	return g, nil
}

// GetByVanity returns a non-deleted guild by its vanity url, or NotFound. It is
// uncached: the vanity is a second key for the same row, and caching it would
// need its own invalidation on every SetVanity.
func (r *Repository) GetByVanity(ctx context.Context, vanity string) (*Guild, error) {
	g, err := scanGuild(r.pool.QueryRow(ctx,
		`SELECT `+guildColumnsFor("g")+` FROM guilds g WHERE g.vanity_url = $1 AND g.deleted_at IS NULL`, vanity))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("guild not found")
	}
	if err != nil {
		return nil, err
	}
	return g, nil
}

// Update writes a guild's mutable fields (skipping soft-deleted rows), returning
// NotFound when nothing matched, and evicts the guild cache so the next read
// reloads. owner_id, vanity_url, and member_count are not written here — they have
// dedicated paths (TransferOwnership, SetVanity, the member-count trigger).
func (r *Repository) Update(ctx context.Context, g *Guild) error {
	result, err := r.pool.Exec(ctx, `
		UPDATE guilds SET
			name = $2, description = $3, region = $4,
			icon_url = $5, banner_url = $6, splash_url = $7,
			is_public = $8, discovery_summary = $9, discovery_tags = $10,
			system_channel_id = $11, rules_channel_id = $12, afk_channel_id = $13,
			afk_timeout_secs = $14, updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NULL
	`,
		g.ID, g.Name, g.Description, nullableRegion(g.Region),
		g.IconURL, g.BannerURL, g.SplashURL,
		g.IsPublic, g.DiscoverySummary, discoveryTags(g.DiscoveryTags),
		g.SystemChannelID, g.RulesChannelID, g.AFKChannelID,
		g.AFKTimeoutSecs,
	)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("guild not found")
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, guildCacheKey(g.ID))
	}

	return nil
}

// Delete soft-deletes a guild (sets deleted_at), returning NotFound if it was
// already deleted or absent, and evicts the guild and settings caches.
//
// The membership rows are left in place: the ON DELETE CASCADE only fires on a
// hard delete, and keeping them means a soft delete stays reversible.
func (r *Repository) Delete(ctx context.Context, guildID uuid.UUID) error {
	result, err := r.pool.Exec(ctx,
		`UPDATE guilds SET deleted_at = NOW(), updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`,
		guildID)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("guild not found")
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, guildCacheKey(guildID), settingsCacheKey(guildID))
	}

	return nil
}

// ListForUser returns the non-deleted guilds a user belongs to, newest first.
// This query is uncached; the service layer caches the per-user list separately.
func (r *Repository) ListForUser(ctx context.Context, userID uuid.UUID) ([]*Guild, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+guildColumnsFor("g")+`
		FROM guilds g
		INNER JOIN guild_members gm ON gm.guild_id = g.id
		WHERE gm.user_id = $1 AND g.deleted_at IS NULL
		ORDER BY g.created_at DESC
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var guilds []*Guild
	for rows.Next() {
		g, err := scanGuild(rows)
		if err != nil {
			return nil, err
		}
		guilds = append(guilds, g)
	}

	return guilds, rows.Err()
}

// Discover returns public, non-deleted guilds for the discovery directory,
// ordered by member count (descending) then id, which is exactly the ordering
// idx_guilds_public serves.
//
// query is matched case-insensitively against the name and discovery summary as a
// substring — via position() rather than ILIKE, so a '%' typed by the user is a
// literal and not a wildcard. tags, when non-empty, requires an overlap with
// discovery_tags.
//
// Pagination is keyset, not OFFSET: cursorMemberCount/cursorID carry the last row
// of the previous page, so a guild gaining members mid-scan cannot make a page
// repeat or skip. Both must be supplied together (or both nil for the first page).
func (r *Repository) Discover(
	ctx context.Context,
	query string,
	tags []string,
	limit int,
	cursorMemberCount *int,
	cursorID *uuid.UUID,
) ([]*Guild, error) {
	if limit <= 0 {
		limit = defaultPageSize
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}

	rows, err := r.pool.Query(ctx, `
		SELECT `+guildColumnsFor("g")+`
		FROM guilds g
		WHERE g.deleted_at IS NULL
		  AND g.is_public
		  AND ($1 = '' OR position(lower($1) in lower(g.name)) > 0
		               OR position(lower($1) in lower(g.discovery_summary)) > 0)
		  AND (cardinality($2::text[]) = 0 OR g.discovery_tags && $2::text[])
		  AND ($3::int IS NULL
		       OR g.member_count < $3::int
		       OR (g.member_count = $3::int AND g.id > $4::uuid))
		ORDER BY g.member_count DESC, g.id ASC
		LIMIT $5
	`, query, discoveryTags(tags), cursorMemberCount, cursorID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var guilds []*Guild
	for rows.Next() {
		g, err := scanGuild(rows)
		if err != nil {
			return nil, err
		}
		guilds = append(guilds, g)
	}

	return guilds, rows.Err()
}

// SetVanity sets or clears (nil) a guild's vanity url. A collision with another
// guild's vanity surfaces as Conflict rather than an opaque Internal, and a
// malformed vanity is rejected by the guilds_vanity_fmt CHECK.
func (r *Repository) SetVanity(ctx context.Context, guildID uuid.UUID, vanity *string) error {
	result, err := r.pool.Exec(ctx,
		`UPDATE guilds SET vanity_url = $2, updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`,
		guildID, vanity)
	if err != nil {
		var pgErr *pgconn.PgError
		if stderrors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
			return errors.Conflict("vanity url is already taken")
		}
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("guild not found")
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, guildCacheKey(guildID))
	}

	return nil
}

// TransferOwnership makes newOwner the guild's owner, in one transaction with the
// membership check that newOwner is actually in the guild.
//
// No role is granted to the new owner and none is taken from the old one.
// Ownership is guilds.owner_id alone: the permission resolver hands the owner
// every bit and ranks them above every role position, so a promotion would only
// add a second place for the same authority to be recorded — and, on the way out,
// a role the previous owner would silently keep.
//
// newOwner must already be a member; the membership check selects zero rows
// otherwise, which is reported as NotFound.
func (r *Repository) TransferOwnership(ctx context.Context, guildID, newOwner uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// FOR UPDATE so the membership cannot be deleted between this check and the
	// commit, which would leave owner_id naming a non-member.
	var memberID uuid.UUID
	err = tx.QueryRow(ctx,
		`SELECT user_id FROM guild_members WHERE guild_id = $1 AND user_id = $2 FOR UPDATE`,
		guildID, newOwner).Scan(&memberID)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return errors.NotFound("member not found")
	}
	if err != nil {
		return err
	}

	transferred, err := tx.Exec(ctx,
		`UPDATE guilds SET owner_id = $2, updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`,
		guildID, newOwner)
	if err != nil {
		return err
	}
	if transferred.RowsAffected() == 0 {
		return errors.NotFound("guild not found")
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, guildCacheKey(guildID))
	}

	return nil
}

// AddMember adds a user to a guild, doing nothing if they are already in it. It
// evicts the guild cache because the member-count trigger has just changed the
// cached row.
//
// A new member holds no roles: @everyone is implied by membership and is what
// gives them their baseline permissions. Any further grant is the roles service's
// business, not the join path's.
func (r *Repository) AddMember(ctx context.Context, guildID, userID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO guild_members (guild_id, user_id)
		VALUES ($1, $2)
		ON CONFLICT (guild_id, user_id) DO NOTHING
	`, guildID, userID)
	if err != nil {
		return err
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, guildCacheKey(guildID))
	}

	return nil
}

// AddMemberIfBelowCap atomically adds userID to guildID only if the guild
// currently has fewer than cap members, returning whether the member was added
// (false means the cap was reached). It takes a FOR UPDATE lock on the *guild* row
// so concurrent joins serialize and cannot both slip past the cap. cap must be
// > 0; use AddMember for uncapped guilds. Re-adding an existing member is a no-op
// that returns true.
//
// The check counts guild_members rather than trusting guilds.member_count: the
// denormalized column is trigger-maintained and must never become an enforcement
// input.
func (r *Repository) AddMemberIfBelowCap(ctx context.Context, guildID, userID uuid.UUID, cap int) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the guild row so concurrent AddMemberIfBelowCap calls for this guild run
	// one at a time, making the count-then-insert atomic.
	var locked uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT id FROM guilds WHERE id = $1 FOR UPDATE`, guildID).Scan(&locked); err != nil {
		if stderrors.Is(err, pgx.ErrNoRows) {
			return false, errors.NotFound("guild not found")
		}
		return false, err
	}

	// An already-present member is fine (idempotent) and does not consume a slot.
	var alreadyMember bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM guild_members WHERE guild_id = $1 AND user_id = $2)`, guildID, userID,
	).Scan(&alreadyMember); err != nil {
		return false, err
	}
	if !alreadyMember {
		var count int
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM guild_members WHERE guild_id = $1`, guildID).Scan(&count); err != nil {
			return false, err
		}
		if count >= cap {
			return false, tx.Commit(ctx)
		}
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO guild_members (guild_id, user_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		guildID, userID,
	); err != nil {
		return false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return false, err
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, guildCacheKey(guildID))
	}

	return true, nil
}

// RemoveMember deletes a membership, returning NotFound if none matched, and
// evicts the guild cache (the member-count trigger just changed the cached row).
func (r *Repository) RemoveMember(ctx context.Context, guildID, userID uuid.UUID) error {
	result, err := r.pool.Exec(ctx,
		`DELETE FROM guild_members WHERE guild_id = $1 AND user_id = $2`, guildID, userID)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("member not found")
	}

	if r.cache != nil {
		_ = r.cache.Delete(ctx, guildCacheKey(guildID))
	}

	return nil
}

// memberColumns is the shared SELECT list for a membership joined with the user's
// their status preference and the ids of the roles they hold.
//
// The roles arrive as a correlated ARRAY subquery rather than a join, because a
// join would multiply the membership row once per role and force every caller to
// de-duplicate — including ListMembers, whose keyset pagination counts rows. The
// subquery is served by role_members_lookup (guild_id, user_id).
const memberColumns = `
	gm.guild_id, gm.user_id,
	ARRAY(SELECT rm.role_id FROM role_members rm
	      WHERE rm.guild_id = gm.guild_id AND rm.user_id = gm.user_id),
	gm.nickname, gm.avatar_url,
	COALESCE(u.status, 'offline'), gm.joined_at, gm.timeout_until
`

// scanMember reads one membership row selected with memberColumns.
func scanMember(row rowScanner) (*Member, error) {
	m := &Member{}
	err := row.Scan(
		&m.GuildID, &m.UserID, &m.RoleIDs, &m.Nickname, &m.AvatarURL,
		&m.Status, &m.JoinedAt, &m.TimeoutUntil,
	)
	if err != nil {
		return nil, err
	}
	return m, nil
}

// GetMember loads a single membership joined with the user's presence, returning
// NotFound when the user is not a member. Uncached by design: Status is live
// presence and must not be served from a stale entry.
func (r *Repository) GetMember(ctx context.Context, guildID, userID uuid.UUID) (*Member, error) {
	m, err := scanMember(r.pool.QueryRow(ctx, `
		SELECT `+memberColumns+`
		FROM guild_members gm
		JOIN users u ON u.id = gm.user_id
		WHERE gm.guild_id = $1 AND gm.user_id = $2
	`, guildID, userID))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("member not found")
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// IsMember reports whether a user belongs to a guild.
func (r *Repository) IsMember(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	var exists bool
	err := r.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM guild_members WHERE guild_id = $1 AND user_id = $2)`,
		guildID, userID).Scan(&exists)
	return exists, err
}

const (
	// defaultPageSize is the page size used when a caller passes limit <= 0.
	defaultPageSize = 50
	// maxPageSize caps a client-supplied page size so one request cannot pull a
	// whole large guild's member list.
	maxPageSize = 200
)

// ListMembers returns a page of a guild's members joined with their status
// preference (resolved against live presence by the service),
// ordered by user id. Pagination is keyset on user_id (pass the last id of the
// previous page as cursor), so members joining or leaving mid-scan cannot shift a
// page. limit <= 0 uses defaultPageSize and anything above maxPageSize is clamped.
func (r *Repository) ListMembers(ctx context.Context, guildID uuid.UUID, limit int, cursor *uuid.UUID) ([]*Member, error) {
	if limit <= 0 {
		limit = defaultPageSize
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}

	rows, err := r.pool.Query(ctx, `
		SELECT `+memberColumns+`
		FROM guild_members gm
		JOIN users u ON u.id = gm.user_id
		WHERE gm.guild_id = $1
		  AND ($2::uuid IS NULL OR gm.user_id > $2::uuid)
		ORDER BY gm.user_id ASC
		LIMIT $3
	`, guildID, cursor, limit)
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

// listMemberIDs returns every member's user id. It exists so guild-scoped events
// can be fanned out without paging the full Member rows (and their presence join)
// into memory just to read one column.
func (r *Repository) listMemberIDs(ctx context.Context, guildID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `SELECT user_id FROM guild_members WHERE guild_id = $1`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SetMemberNickname sets or clears (nil) a member's per-guild nickname, returning
// NotFound if the member is absent.
func (r *Repository) SetMemberNickname(ctx context.Context, guildID, userID uuid.UUID, nickname *string) error {
	return r.updateMemberColumn(ctx, `nickname`, guildID, userID, nickname)
}

// SetMemberAvatar sets or clears (nil) a member's per-guild avatar, returning
// NotFound if the member is absent.
func (r *Repository) SetMemberAvatar(ctx context.Context, guildID, userID uuid.UUID, avatarURL *string) error {
	return r.updateMemberColumn(ctx, `avatar_url`, guildID, userID, avatarURL)
}

// SetMemberTimeout silences a member until the given instant, or clears the
// timeout when until is nil. Returns NotFound if the member is absent.
func (r *Repository) SetMemberTimeout(ctx context.Context, guildID, userID uuid.UUID, until *time.Time) error {
	return r.updateMemberColumn(ctx, `timeout_until`, guildID, userID, until)
}

// IsTimedOut reports whether userID currently has an unexpired timeout in guildID.
//
// A non-member is not timed out (the row is simply absent), which is the right
// answer here: this is one gate among several, and "not in the guild" is somebody
// else's rejection to issue.
//
// The comparison is done in SQL against NOW() rather than in Go against
// Member.TimeoutUntil so that a lapsed timeout needs no sweeper: the column keeps
// its value as a record of what was applied and simply stops matching. It is
// deliberately uncached -- a moderator issuing a timeout expects it to bite on the
// next message, not after a TTL, and it is one indexed primary-key lookup.
func (r *Repository) IsTimedOut(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	var timedOut bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM guild_members
			WHERE guild_id = $1 AND user_id = $2
			  AND timeout_until IS NOT NULL AND timeout_until > NOW()
		)
	`, guildID, userID).Scan(&timedOut)
	return timedOut, err
}

// updateMemberColumn writes one nullable guild_members column. column is a
// compile-time constant supplied by the three setters above — never client input —
// so interpolating it carries no injection risk.
func (r *Repository) updateMemberColumn(ctx context.Context, column string, guildID, userID uuid.UUID, value any) error {
	result, err := r.pool.Exec(ctx,
		`UPDATE guild_members SET `+column+` = $3 WHERE guild_id = $1 AND user_id = $2`,
		guildID, userID, value)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("member not found")
	}
	return nil
}

// CountMembers returns the number of members in guildID by counting rows, used for
// member-cap enforcement. It deliberately does not read guilds.member_count, which
// is a denormalized display value.
func (r *Repository) CountMembers(ctx context.Context, guildID uuid.UUID) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM guild_members WHERE guild_id = $1`, guildID).Scan(&n)
	return n, err
}
