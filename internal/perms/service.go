package perms

import (
	"context"
	stderrors "errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/common/logging"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// Checker answers permission questions and enforces them. Services depend on
// this interface rather than on *Service so a handler test can substitute a
// fake without a database.
type Checker interface {
	// Guild returns a user's effective guild-wide permissions. A non-member gets
	// zero bits rather than an error; only a missing or deleted guild is NotFound.
	Guild(ctx context.Context, guildID, userID uuid.UUID) (permissions.Bits, error)

	// Channel returns a user's effective permissions inside one channel: the
	// guild-wide base with that channel's overwrites applied.
	Channel(ctx context.Context, channelID, userID uuid.UUID) (permissions.Bits, error)

	// RequireGuild returns nil when the user holds every bit in p guild-wide, and
	// a Forbidden error naming the missing bits otherwise.
	RequireGuild(ctx context.Context, guildID, userID uuid.UUID, p permissions.Bits) error

	// RequireChannel returns nil when the user holds every bit in p inside the
	// channel, and a Forbidden error naming the missing bits otherwise.
	RequireChannel(ctx context.Context, channelID, userID uuid.UUID, p permissions.Bits) error

	// TopRolePosition returns the position of the user's strongest role, used for
	// hierarchy checks ("you may not ban someone ranked at or above you"). It
	// returns math.MaxInt32 for the guild owner, who outranks every role, and 0
	// for a member holding only @everyone.
	TopRolePosition(ctx context.Context, guildID, userID uuid.UUID) (int32, error)

	// BumpEpoch invalidates every cached permission answer for a guild. Callers
	// must invoke it AFTER the transaction that changed roles, role membership or
	// overwrites has committed; bumping first would let a concurrent reader
	// repopulate the new epoch from the old rows.
	BumpEpoch(ctx context.Context, guildID uuid.UUID)
}

// Service is the database-backed Checker. It also owns a Repository for the role
// and overwrite CRUD the roles service needs.
//
// c may be nil: every call then resolves from Postgres. See the package doc for
// the cache design and the invariants that keep a stale ALLOW impossible outside
// the 30-second value TTL.
type Service struct {
	pool  *pgxpool.Pool
	cache *cache.Cache
	repo  *Repository
}

// Compile-time proof that the concrete service satisfies the interface callers
// depend on.
var _ Checker = (*Service)(nil)

// NewService builds a Service over pool, using c for the epoch-stamped
// permission cache. Pass a nil cache to run without Redis.
func NewService(pool *pgxpool.Pool, c *cache.Cache) *Service {
	return &Service{pool: pool, cache: c, repo: NewRepository(pool)}
}

// Repository exposes the role/overwrite CRUD backed by the same pool, so a
// caller that already holds the Service does not have to build a second one.
func (s *Service) Repository() *Repository { return s.repo }

// permTTL bounds how long a cached decision may outlive a role change when the
// epoch bump itself could not be recorded. It is the single accepted staleness
// window in this package; see the package doc before changing it.
const permTTL = 30 * time.Second

// epochKey names the per-guild epoch counter. It carries no TTL: it is the thing
// that makes every other key reachable or not.
func epochKey(guildID uuid.UUID) string {
	return fmt.Sprintf("permepoch:%s", guildID)
}

// guildValueKey names a cached guild-wide decision, stamped with the epoch that
// was current when it was written.
func guildValueKey(epoch int64, guildID, userID uuid.UUID) string {
	return fmt.Sprintf("perm:%d:g:%s:%s", epoch, guildID, userID)
}

// channelValueKey names a cached per-channel decision. The epoch is the owning
// guild's, so one guild-level bump invalidates every channel in it.
func channelValueKey(epoch int64, channelID, userID uuid.UUID) string {
	return fmt.Sprintf("perm:%d:c:%s:%s", epoch, channelID, userID)
}

// cachedBits is the cached value shape. The bitfield is stored as a DECIMAL
// STRING on purpose: the field is 63 bits wide and any path that lets it become
// a JSON number risks a float64 round-trip that silently drops precision above
// 2^53. A wrong answer in an authorization path must not be silent.
type cachedBits struct {
	Bits string `json:"b"`
}

// epoch returns the guild's current cache epoch and whether this call may use
// the cache at all. A nil cache, any Redis error, or a value that is not a
// positive integer yields ok=false, which degrades the call to a plain database
// read rather than risking a wrong key.
//
// A missing counter is seeded with SetNX to 1. Cache.SetNX JSON-encodes, so this
// writes the bytes "1", which is both valid JSON and a value INCR can parse and
// rewrite. Seeding a Go string would write "\"1\"" and break INCR permanently.
//
// The epoch is re-read from Redis on every call and deliberately never memoized
// in the process: a stale local epoch would keep serving pre-revocation
// decisions with no TTL bounding it.
func (s *Service) epoch(ctx context.Context, guildID uuid.UUID) (int64, bool) {
	if s.cache == nil {
		return 0, false
	}
	key := epochKey(guildID)

	var e int64
	err := s.cache.Get(ctx, key, &e)
	if err == nil && e > 0 {
		return e, true
	}
	if err != nil && !stderrors.Is(err, cache.ErrCacheMiss) {
		return 0, false
	}

	ok, err := s.cache.SetNX(ctx, key, 1, 0)
	if err != nil {
		return 0, false
	}
	if ok {
		return 1, true
	}

	// Another process seeded (or incremented) the counter between the GET and the
	// SetNX; take whatever it wrote rather than guessing.
	if err := s.cache.Get(ctx, key, &e); err != nil || e <= 0 {
		return 0, false
	}
	return e, true
}

// getBits reads a cached decision. It reports ok=false on a miss, a transport
// error, or a value that does not parse as an integer, so a corrupt entry
// degrades to a database read instead of to an arbitrary bitfield.
func (s *Service) getBits(ctx context.Context, key string) (permissions.Bits, bool) {
	var v cachedBits
	if err := s.cache.Get(ctx, key, &v); err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(v.Bits, 10, 64)
	if err != nil {
		return 0, false
	}
	return permissions.Bits(n), true
}

// putBits writes a decision under an epoch-stamped key. Failures are ignored:
// the cache is an optimization, and the value it would have held is always
// recomputable.
func (s *Service) putBits(ctx context.Context, key string, b permissions.Bits) {
	_ = s.cache.Set(ctx, key, cachedBits{Bits: strconv.FormatInt(int64(b), 10)}, permTTL)
}

// BumpEpoch invalidates every cached decision for a guild with one atomic INCR.
// It must run after the mutating transaction has committed.
//
// If the INCR fails the epoch key is deleted instead, which forces the next
// reader to re-seed. Re-seeding returns the counter to 1, so value keys written
// under epoch 1 within the last permTTL can briefly be read again; that is the
// same 30-second window the package doc already accepts as the backstop, and it
// is bounded by the value TTL either way. If the delete also fails, only the TTL
// remains.
func (s *Service) BumpEpoch(ctx context.Context, guildID uuid.UUID) {
	if s.cache == nil {
		return
	}
	key := epochKey(guildID)
	if _, err := s.cache.Incr(ctx, key); err != nil {
		log := logging.FromContext(ctx)
		log.Warn("perms: permission epoch bump failed, dropping epoch key",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		if delErr := s.cache.Delete(ctx, key); delErr != nil {
			log.Error("perms: could not drop permission epoch key; cached permissions stay stale until TTL",
				zap.String("guild_id", guildID.String()),
				zap.Duration("ttl", permTTL),
				zap.Error(delErr))
		}
	}
}

// Guild returns a user's effective guild-wide permissions.
//
// On a cache hit this costs two Redis round trips and no database work. The two
// trips are structural, not accidental: the value key embeds the epoch, so the
// epoch must be known before the key exists.
func (s *Service) Guild(ctx context.Context, guildID, userID uuid.UUID) (permissions.Bits, error) {
	epoch, cacheable := s.epoch(ctx, guildID)
	var key string
	if cacheable {
		key = guildValueKey(epoch, guildID, userID)
		if b, ok := s.getBits(ctx, key); ok {
			return b, nil
		}
	}

	snap, err := s.loadGuildSnapshot(ctx, guildID, userID)
	if err != nil {
		return 0, err
	}
	b := permissions.Base(snap)

	if cacheable {
		s.putBits(ctx, key, b)
	}
	return b, nil
}

// Channel returns a user's effective permissions inside one channel.
//
// The channel's guild has to be resolved from the database before the cache can
// even be consulted, because the epoch is per guild — so a hit costs one small
// indexed query plus two Redis round trips, and a miss costs exactly two
// queries.
func (s *Service) Channel(ctx context.Context, channelID, userID uuid.UUID) (permissions.Bits, error) {
	meta, err := s.loadChannelMeta(ctx, channelID, userID)
	if err != nil {
		return 0, err
	}

	epoch, cacheable := s.epoch(ctx, meta.guildID)
	var key string
	if cacheable {
		key = channelValueKey(epoch, channelID, userID)
		if b, ok := s.getBits(ctx, key); ok {
			return b, nil
		}
	}

	snap := permissions.Snapshot{
		GuildOwnerID: meta.ownerID,
		UserID:       userID,
		IsMember:     meta.isMember,
	}
	if err := s.loadRolesAndOverwrites(ctx, meta.guildID, channelID, userID, &snap); err != nil {
		return 0, err
	}
	b := permissions.InChannel(snap)

	if cacheable {
		s.putBits(ctx, key, b)
	}
	return b, nil
}

// RequireGuild enforces p guild-wide, returning a Forbidden error whose message
// names exactly the bits the user lacked. Naming them is the point: "missing
// permission" alone leaves an operator guessing which of a compound requirement
// failed.
func (s *Service) RequireGuild(ctx context.Context, guildID, userID uuid.UUID, p permissions.Bits) error {
	have, err := s.Guild(ctx, guildID, userID)
	if err != nil {
		return err
	}
	return requireErr(have, p)
}

// RequireChannel enforces p inside one channel, returning a Forbidden error
// naming the missing bits.
func (s *Service) RequireChannel(ctx context.Context, channelID, userID uuid.UUID, p permissions.Bits) error {
	have, err := s.Channel(ctx, channelID, userID)
	if err != nil {
		return err
	}
	return requireErr(have, p)
}

// requireErr turns a have/want pair into nil or a Forbidden error listing the
// missing permission names. It falls back to the Bits String form if a bit has
// no name, so an unallocated bit still produces a diagnosable message rather
// than an empty one.
func requireErr(have, want permissions.Bits) error {
	missing := permissions.Missing(have, want)
	if missing == 0 {
		return nil
	}
	detail := strings.Join(missing.Names(), ", ")
	if detail == "" {
		detail = missing.String()
	}
	return errors.Forbidden("missing permission: " + detail)
}

// TopRolePosition returns the position of the user's strongest role.
//
// The owner is reported as math.MaxInt32 (via permissions.TopPosition) because
// ownership is not a role and must outrank every role, including one positioned
// above the owner's own. A member with no explicit roles gets 0, the @everyone
// position.
func (s *Service) TopRolePosition(ctx context.Context, guildID, userID uuid.UUID) (int32, error) {
	var ownerID uuid.UUID
	var positions []int32

	err := s.pool.QueryRow(ctx, `
		SELECT g.owner_id,
		       ARRAY(SELECT r.position
		             FROM role_members rm
		             JOIN guild_roles r ON r.id = rm.role_id
		             WHERE rm.guild_id = g.id AND rm.user_id = $2)
		FROM guilds g
		WHERE g.id = $1 AND g.deleted_at IS NULL
	`, guildID, userID).Scan(&ownerID, &positions)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return 0, errors.NotFound("guild not found")
	}
	if err != nil {
		return 0, err
	}

	return permissions.TopPosition(positions, ownerID == userID), nil
}

// guildMeta is the per-guild half of a snapshot: the facts that do not come from
// the role tables.
type guildMeta struct {
	guildID  uuid.UUID
	ownerID  uuid.UUID
	isMember bool
}

// loadGuildSnapshot builds a guild-scoped Snapshot in two queries: one for the
// guild's owner and the caller's membership, one for the roles that apply to
// them. Overwrites is left nil — Base ignores it.
func (s *Service) loadGuildSnapshot(ctx context.Context, guildID, userID uuid.UUID) (permissions.Snapshot, error) {
	var meta guildMeta
	err := s.pool.QueryRow(ctx, `
		SELECT g.owner_id,
		       EXISTS(SELECT 1 FROM guild_members gm WHERE gm.guild_id = g.id AND gm.user_id = $2)
		FROM guilds g
		WHERE g.id = $1 AND g.deleted_at IS NULL
	`, guildID, userID).Scan(&meta.ownerID, &meta.isMember)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return permissions.Snapshot{}, errors.NotFound("guild not found")
	}
	if err != nil {
		return permissions.Snapshot{}, err
	}

	snap := permissions.Snapshot{
		GuildOwnerID: meta.ownerID,
		UserID:       userID,
		IsMember:     meta.isMember,
	}

	rows, err := s.pool.Query(ctx, `
		SELECT r.id, r.permissions, r.position, r.is_default
		FROM guild_roles r
		LEFT JOIN role_members rm ON rm.role_id = r.id AND rm.user_id = $2
		WHERE r.guild_id = $1 AND (r.is_default OR rm.user_id IS NOT NULL)
		ORDER BY r.position ASC
	`, guildID, userID)
	if err != nil {
		return permissions.Snapshot{}, err
	}
	defer rows.Close()

	for rows.Next() {
		var id uuid.UUID
		var bits int64
		var position int32
		var isDefault bool
		if err := rows.Scan(&id, &bits, &position, &isDefault); err != nil {
			return permissions.Snapshot{}, err
		}
		addRole(&snap, id, permissions.Bits(bits), isDefault)
	}
	if err := rows.Err(); err != nil {
		return permissions.Snapshot{}, err
	}

	return snap, nil
}

// addRole files one role row into the snapshot. @everyone is kept out of
// RoleIDs/RolePerms and stored in the dedicated Everyone fields, because the
// resolver applies the @everyone channel overwrite in its own step before the
// role overwrites; listing it in both places would apply its overwrite twice, in
// two different phases, and change the outcome.
func addRole(snap *permissions.Snapshot, id uuid.UUID, bits permissions.Bits, isDefault bool) {
	if isDefault {
		snap.EveryoneRole = id
		snap.Everyone = bits
		return
	}
	snap.RoleIDs = append(snap.RoleIDs, id)
	snap.RolePerms = append(snap.RolePerms, bits)
}

// loadChannelMeta resolves a channel to its guild along with that guild's owner
// and whether the user is a member — the same three facts loadGuildSnapshot
// needs, plus the guild id the epoch key is built from.
//
// The join to guilds means a channel with a NULL guild_id (or in a soft-deleted
// guild) is reported as NotFound: it has no permission context to evaluate, and
// answering "zero bits" would conflate "denied" with "does not exist".
func (s *Service) loadChannelMeta(ctx context.Context, channelID, userID uuid.UUID) (guildMeta, error) {
	var meta guildMeta
	err := s.pool.QueryRow(ctx, `
		SELECT c.guild_id, g.owner_id,
		       EXISTS(SELECT 1 FROM guild_members gm WHERE gm.guild_id = c.guild_id AND gm.user_id = $2)
		FROM channels c
		JOIN guilds g ON g.id = c.guild_id
		WHERE c.id = $1 AND c.deleted_at IS NULL AND g.deleted_at IS NULL
	`, channelID, userID).Scan(&meta.guildID, &meta.ownerID, &meta.isMember)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return guildMeta{}, errors.NotFound("channel not found")
	}
	if err != nil {
		return guildMeta{}, err
	}
	return meta, nil
}

// roleKind and overwriteKind tag the two row shapes the combined query returns.
const (
	roleKind      = "role"
	overwriteKind = "overwrite"
)

// loadRolesAndOverwrites fills the role and overwrite halves of snap with a
// single query.
//
// The applicable roles are computed once in a CTE and then reused to filter the
// channel's overwrites, so a channel with hundreds of role overwrites still only
// returns the handful that could affect this user. Merging the two result sets
// with UNION ALL keeps the whole channel path to two queries; the alternative —
// a third round trip for the overwrites — is a third chance to see a torn view
// of a role edit that lands between them.
func (s *Service) loadRolesAndOverwrites(
	ctx context.Context,
	guildID, channelID, userID uuid.UUID,
	snap *permissions.Snapshot,
) error {
	rows, err := s.pool.Query(ctx, `
		WITH ur AS (
			SELECT r.id, r.permissions, r.position, r.is_default
			FROM guild_roles r
			LEFT JOIN role_members rm ON rm.role_id = r.id AND rm.user_id = $2
			WHERE r.guild_id = $1 AND (r.is_default OR rm.user_id IS NOT NULL)
		)
		SELECT 'role'::text AS kind, ur.id, ur.permissions, ur.position, ur.is_default,
		       0::bigint AS allow, 0::bigint AS deny, ''::text AS target_type
		FROM ur
		UNION ALL
		SELECT 'overwrite'::text, o.target_id, 0::bigint, 0, false,
		       o.allow, o.deny, o.target_type
		FROM channel_overwrites o
		WHERE o.channel_id = $3
		  AND ((o.target_type = 'member' AND o.target_id = $2)
		    OR (o.target_type = 'role' AND o.target_id IN (SELECT id FROM ur)))
	`, guildID, userID, channelID)
	if err != nil {
		return err
	}
	defer rows.Close()

	type rolePos struct {
		id        uuid.UUID
		bits      permissions.Bits
		position  int32
		isDefault bool
	}
	var roles []rolePos

	for rows.Next() {
		var (
			kind       string
			id         uuid.UUID
			bits       int64
			position   int32
			isDefault  bool
			allow      int64
			deny       int64
			targetType string
		)
		if err := rows.Scan(&kind, &id, &bits, &position, &isDefault, &allow, &deny, &targetType); err != nil {
			return err
		}

		switch kind {
		case roleKind:
			roles = append(roles, rolePos{id, permissions.Bits(bits), position, isDefault})
		case overwriteKind:
			if snap.Overwrites == nil {
				snap.Overwrites = make(map[permissions.OverwriteKey]permissions.Overwrite)
			}
			snap.Overwrites[permissions.OverwriteKey{TargetID: id, TargetType: targetType}] =
				permissions.Overwrite{Allow: permissions.Bits(allow), Deny: permissions.Bits(deny)}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	// UNION ALL does not preserve the CTE's ordering, so the hierarchy order is
	// restored here. Role permissions combine by OR and role overwrites accumulate,
	// both order-independent, but a deterministic snapshot keeps the resolver's
	// behaviour reproducible and its tests meaningful.
	sort.Slice(roles, func(i, j int) bool { return roles[i].position < roles[j].position })
	for _, r := range roles {
		addRole(snap, r.id, r.bits, r.isDefault)
	}

	return nil
}
