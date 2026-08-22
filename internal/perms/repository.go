package perms

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Postgres SQLSTATEs this package translates into typed application errors, so a
// constraint the schema already enforces surfaces as Conflict/BadRequest rather
// than an opaque Internal.
const (
	// uniqueViolation fires on guild_roles_position_uniq (two roles at one
	// position) and on the role_members primary key.
	uniqueViolation = "23505"
	// checkViolation fires on channel_overwrites_disjoint (allow and deny share a
	// bit) and on the guild_roles position CHECKs.
	checkViolation = "23514"
)

// Role is one row of guild_roles: a named bundle of permission bits that members
// can hold.
//
// Position orders the hierarchy — higher is stronger, and positions are unique
// within a guild (guild_roles_position_uniq) so comparisons need no tiebreak.
// Position 0 is always the guild's @everyone role, which is the one row with
// IsDefault set; it is implied by guild membership and is never listed in
// role_members.
//
// Managed marks a system-owned role that the roles service refuses to let users
// edit. Hoist and Mentionable are presentation-only and carry no authority.
type Role struct {
	ID          uuid.UUID
	GuildID     uuid.UUID
	Name        string
	Color       int32
	Position    int32
	Permissions permissions.Bits
	Hoist       bool
	Mentionable bool
	Managed     bool
	IsDefault   bool
}

// Overwrite is one row of channel_overwrites: a per-channel adjustment to the
// permissions a role or a single member has in one channel.
//
// TargetType is "role" (TargetID is a guild_roles.id) or "member" (TargetID is a
// users.id). Allow and Deny are disjoint — the channel_overwrites_disjoint CHECK
// enforces it in SQL so the resolver never has to define what an overlapping bit
// would mean.
type Overwrite struct {
	ChannelID  uuid.UUID
	TargetID   uuid.UUID
	TargetType string
	Allow      permissions.Bits
	Deny       permissions.Bits
	UpdatedAt  time.Time
}

// Overwrite target types. These re-export the resolver's constants rather than
// redeclaring the literals, so the storage layer and the algebra can never
// disagree about what a target_type string is.
const (
	// TargetRole marks an overwrite whose TargetID is a guild_roles.id.
	TargetRole = permissions.TargetRole
	// TargetMember marks an overwrite whose TargetID is a users.id.
	TargetMember = permissions.TargetMember
)

// Repository owns the guild_roles, role_members and channel_overwrites tables.
//
// It performs no authorization of its own: deciding whether a caller may edit a
// role is the roles service's job, using Checker. What the Repository does
// enforce are the invariants the resolver depends on and that SQL alone cannot
// express — chiefly that @everyone is never handed out through role_members.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository builds a Repository over pool. It is deliberately uncached: role
// tables are read through Service, which owns the epoch-stamped cache, and a
// second cache here would be a second thing to invalidate.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// roleColumns is the shared SELECT list for a role row, kept beside scanRole so
// the two cannot drift.
const roleColumns = `
	r.id, r.guild_id, r.name, r.color, r.position, r.permissions,
	r.hoist, r.mentionable, r.managed, r.is_default
`

// rowScanner is satisfied by both pgx.Row and pgx.Rows, letting scanRole serve
// single-row and multi-row queries alike.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanRole reads one role row selected with roleColumns.
func scanRole(row rowScanner) (*Role, error) {
	r := &Role{}
	var bits int64
	err := row.Scan(
		&r.ID, &r.GuildID, &r.Name, &r.Color, &r.Position, &bits,
		&r.Hoist, &r.Mentionable, &r.Managed, &r.IsDefault,
	)
	if err != nil {
		return nil, err
	}
	r.Permissions = permissions.Bits(bits)
	return r, nil
}

// ListRoles returns every role in a guild, strongest first (position DESC), so
// @everyone is always the last element. It returns an empty slice, not an error,
// for a guild with no roles.
func (r *Repository) ListRoles(ctx context.Context, guildID uuid.UUID) ([]Role, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+roleColumns+` FROM guild_roles r WHERE r.guild_id = $1 ORDER BY r.position DESC`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	roles := []Role{}
	for rows.Next() {
		role, err := scanRole(rows)
		if err != nil {
			return nil, err
		}
		roles = append(roles, *role)
	}
	return roles, rows.Err()
}

// GetRole returns a single role by id, or NotFound.
func (r *Repository) GetRole(ctx context.Context, roleID uuid.UUID) (*Role, error) {
	role, err := scanRole(r.pool.QueryRow(ctx,
		`SELECT `+roleColumns+` FROM guild_roles r WHERE r.id = $1`, roleID))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("role not found")
	}
	if err != nil {
		return nil, err
	}
	return role, nil
}

// CreateRole inserts a role, assigning an ID when one is not already set and
// writing the generated id back into r.
//
// The caller chooses Position; a collision with an existing role in the same
// guild surfaces as Conflict, because guild_roles_position_uniq is what makes
// hierarchy comparisons total. Creating a second IsDefault role is rejected by
// the guild_roles_one_default index and likewise reported as Conflict.
func (r *Repository) CreateRole(ctx context.Context, role *Role) error {
	if role.ID == uuid.Nil {
		role.ID = uuid.New()
	}

	_, err := r.pool.Exec(ctx, `
		INSERT INTO guild_roles (id, guild_id, name, color, position, permissions,
		                         hoist, mentionable, managed, is_default)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`,
		role.ID, role.GuildID, role.Name, role.Color, role.Position, int64(role.Permissions),
		role.Hoist, role.Mentionable, role.Managed, role.IsDefault,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if stderrors.As(err, &pgErr) {
			switch pgErr.Code {
			case uniqueViolation:
				return errors.Conflict("a role already occupies that position")
			case checkViolation:
				return errors.BadRequest("invalid role position")
			}
		}
		return err
	}
	return nil
}

// UpdateRole writes a role's mutable fields, returning NotFound when the role is
// absent.
//
// Position is deliberately NOT written here. Positions are unique per guild, so
// moving one role always means renumbering others, and doing that one UPDATE at
// a time would transiently violate the constraint. ReorderRoles owns position
// and does the whole renumber inside one deferred-constraint transaction.
// Managed and IsDefault are likewise immutable: they classify a row rather than
// configure it.
func (r *Repository) UpdateRole(ctx context.Context, role *Role) error {
	tag, err := r.pool.Exec(ctx, `
		UPDATE guild_roles
		SET name = $2, color = $3, permissions = $4, hoist = $5, mentionable = $6, updated_at = NOW()
		WHERE id = $1
	`, role.ID, role.Name, role.Color, int64(role.Permissions), role.Hoist, role.Mentionable)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.NotFound("role not found")
	}
	return nil
}

// DeleteRole removes a role and every channel overwrite that targeted it,
// returning NotFound when the role is absent and BadRequest when it is the
// @everyone role (which membership implies and which therefore cannot be
// removed while the guild exists).
//
// role_members rows disappear via the composite FK's ON DELETE CASCADE.
// channel_overwrites has no FK to guild_roles — target_id is polymorphic across
// roles and users — so those rows are cleaned up explicitly. Leaving them would
// be harmless to the resolver (a snapshot never contains a deleted role, so the
// overwrite could never match) but would accumulate rows forever. The cleanup
// filters on target_id, which is not indexed; role deletion is rare enough that
// the scan is acceptable.
//
// The vacated position is left as a hole. Positions must be unique, not
// contiguous, so renumbering here would be a second write path into the
// hierarchy for no benefit.
func (r *Repository) DeleteRole(ctx context.Context, roleID uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var isDefault bool
	err = tx.QueryRow(ctx, `SELECT is_default FROM guild_roles WHERE id = $1`, roleID).Scan(&isDefault)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return errors.NotFound("role not found")
	}
	if err != nil {
		return err
	}
	if isDefault {
		return errors.BadRequest("the @everyone role cannot be deleted")
	}

	if _, err := tx.Exec(ctx,
		`DELETE FROM channel_overwrites WHERE target_id = $1 AND target_type = $2`,
		roleID, TargetRole); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM guild_roles WHERE id = $1`, roleID); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// ReorderRoles rewrites a guild's entire role ordering in one transaction:
// orderedIDs[i] is given position i, so the slice reads bottom-up (weakest
// first).
//
// It requires orderedIDs to be exactly the guild's current set of role ids — no
// duplicates, nothing missing, nothing foreign — and requires orderedIDs[0] to
// be the @everyone role, because guild_roles_default_at_zero pins @everyone to
// position 0. A partial ordering is rejected rather than interpreted: silently
// inventing positions for the roles the caller omitted would be a guess about
// authority.
//
// The transaction opens with SET CONSTRAINTS guild_roles_position_uniq DEFERRED,
// which is why the constraint was declared DEFERRABLE. That lets the final
// positions be written directly. The usual alternative — shifting every role to
// a scratch offset first, then back — doubles the writes and leaves the table in
// a bogus state that a concurrent reader with a different snapshot could see.
//
// The current rows are locked FOR UPDATE so two concurrent reorders of the same
// guild serialize instead of racing on the set-equality check.
func (r *Repository) ReorderRoles(ctx context.Context, guildID uuid.UUID, orderedIDs []uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `SET CONSTRAINTS guild_roles_position_uniq DEFERRED`); err != nil {
		return err
	}

	rows, err := tx.Query(ctx,
		`SELECT id, is_default FROM guild_roles WHERE guild_id = $1 FOR UPDATE`, guildID)
	if err != nil {
		return err
	}
	current := make(map[uuid.UUID]bool, len(orderedIDs))
	var defaultID uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var isDefault bool
		if err := rows.Scan(&id, &isDefault); err != nil {
			rows.Close()
			return err
		}
		current[id] = true
		if isDefault {
			defaultID = id
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	if len(current) == 0 {
		return errors.NotFound("guild has no roles")
	}
	if len(orderedIDs) != len(current) {
		return errors.BadRequest("reorder must list every role in the guild exactly once")
	}
	seen := make(map[uuid.UUID]bool, len(orderedIDs))
	for _, id := range orderedIDs {
		if !current[id] {
			return errors.BadRequest("reorder lists a role that is not in this guild")
		}
		if seen[id] {
			return errors.BadRequest("reorder lists the same role twice")
		}
		seen[id] = true
	}
	if orderedIDs[0] != defaultID {
		return errors.BadRequest("the @everyone role must stay at position 0")
	}

	for i, id := range orderedIDs {
		if _, err := tx.Exec(ctx,
			`UPDATE guild_roles SET position = $2, updated_at = NOW() WHERE id = $1`, id, int32(i)); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		var pgErr *pgconn.PgError
		if stderrors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
			// Only reachable if a concurrent writer inserted a role between the
			// FOR UPDATE snapshot and the commit.
			return errors.Conflict("role positions changed concurrently; retry the reorder")
		}
		return err
	}
	return nil
}

// AddMemberRole grants roleID to userID within guildID, recording addedBy (pass
// uuid.Nil for a system grant, which stores NULL). Re-granting a role the user
// already holds is a no-op, not an error.
//
// It rejects the @everyone role. role_members has no constraint that would stop
// such a row — the composite FK only checks that the role belongs to the guild —
// but @everyone is implied by guild membership and the resolver reads it from
// the guild_roles row, never from role_members. A row granting @everyone would
// therefore be invisible to the resolver while looking authoritative in the
// admin UI, and revoking it would appear to do nothing.
//
// It also rejects a user who is not a member of the guild. Base() ignores every
// role of a non-member, so such a row would grant nothing today and then
// silently pre-authorize the user the moment they joined.
func (r *Repository) AddMemberRole(ctx context.Context, roleID, guildID, userID, addedBy uuid.UUID) error {
	var isDefault, isMember bool
	err := r.pool.QueryRow(ctx, `
		SELECT r.is_default,
		       EXISTS(SELECT 1 FROM guild_members gm WHERE gm.guild_id = $2 AND gm.user_id = $3)
		FROM guild_roles r
		WHERE r.id = $1 AND r.guild_id = $2
	`, roleID, guildID, userID).Scan(&isDefault, &isMember)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return errors.NotFound("role not found in this guild")
	}
	if err != nil {
		return err
	}
	if isDefault {
		return errors.BadRequest("the @everyone role is implied by membership and cannot be assigned")
	}
	if !isMember {
		return errors.BadRequest("user is not a member of this guild")
	}

	var by *uuid.UUID
	if addedBy != uuid.Nil {
		by = &addedBy
	}

	_, err = r.pool.Exec(ctx, `
		INSERT INTO role_members (role_id, guild_id, user_id, added_by)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (role_id, user_id) DO NOTHING
	`, roleID, guildID, userID, by)
	return err
}

// RemoveMemberRole revokes roleID from userID, returning NotFound when the user
// did not hold it. The role_members primary key is (role_id, user_id), so no
// guild id is needed to identify the row.
func (r *Repository) RemoveMemberRole(ctx context.Context, roleID, userID uuid.UUID) error {
	tag, err := r.pool.Exec(ctx,
		`DELETE FROM role_members WHERE role_id = $1 AND user_id = $2`, roleID, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.NotFound("member does not hold that role")
	}
	return nil
}

// ListMemberRoleIDs returns the ids of the explicit roles a user holds in a
// guild, strongest first. @everyone is NOT included: it is implied by membership
// and has no role_members row.
func (r *Repository) ListMemberRoleIDs(ctx context.Context, guildID, userID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT rm.role_id
		FROM role_members rm
		JOIN guild_roles r ON r.id = rm.role_id
		WHERE rm.guild_id = $1 AND rm.user_id = $2
		ORDER BY r.position DESC
	`, guildID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ListOverwrites returns every permission overwrite on a channel, roles before
// members and ordered by target id within each group so the output is stable.
func (r *Repository) ListOverwrites(ctx context.Context, channelID uuid.UUID) ([]Overwrite, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT o.channel_id, o.target_id, o.target_type, o.allow, o.deny, o.updated_at
		FROM channel_overwrites o
		WHERE o.channel_id = $1
		ORDER BY o.target_type DESC, o.target_id ASC
	`, channelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Overwrite{}
	for rows.Next() {
		var o Overwrite
		var allow, deny int64
		if err := rows.Scan(&o.ChannelID, &o.TargetID, &o.TargetType, &allow, &deny, &o.UpdatedAt); err != nil {
			return nil, err
		}
		o.Allow = permissions.Bits(allow)
		o.Deny = permissions.Bits(deny)
		out = append(out, o)
	}
	return out, rows.Err()
}

// SetOverwrite inserts or replaces the overwrite for (ChannelID, TargetID,
// TargetType) and fills o.UpdatedAt from the database.
//
// Allow and Deny must be disjoint; an overlap is rejected by the
// channel_overwrites_disjoint CHECK and reported as BadRequest. An unknown
// TargetType is rejected here rather than left to the column CHECK, so the
// message names the valid values.
func (r *Repository) SetOverwrite(ctx context.Context, o *Overwrite) error {
	if o.TargetType != TargetRole && o.TargetType != TargetMember {
		return errors.BadRequest(`overwrite target_type must be "role" or "member"`)
	}

	err := r.pool.QueryRow(ctx, `
		INSERT INTO channel_overwrites (channel_id, target_id, target_type, allow, deny)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (channel_id, target_id, target_type)
		DO UPDATE SET allow = EXCLUDED.allow, deny = EXCLUDED.deny, updated_at = NOW()
		RETURNING updated_at
	`, o.ChannelID, o.TargetID, o.TargetType, int64(o.Allow), int64(o.Deny)).Scan(&o.UpdatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if stderrors.As(err, &pgErr) && pgErr.Code == checkViolation {
			return errors.BadRequest("an overwrite cannot both allow and deny the same permission")
		}
		return err
	}
	return nil
}

// DeleteOverwrite removes one channel overwrite, returning NotFound when there
// was none for that target.
func (r *Repository) DeleteOverwrite(ctx context.Context, channelID, targetID uuid.UUID, targetType string) error {
	tag, err := r.pool.Exec(ctx, `
		DELETE FROM channel_overwrites
		WHERE channel_id = $1 AND target_id = $2 AND target_type = $3
	`, channelID, targetID, targetType)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.NotFound("overwrite not found")
	}
	return nil
}
