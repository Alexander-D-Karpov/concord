package invites

import (
	"context"
	stderrors "errors"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Invite is a row of guild_invites. ChannelID is the landing channel a joiner is
// dropped into (nil = the guild's system channel). TargetUserID is nil for an
// open link invite and set for an invite addressed to one user's inbox. MaxUses
// 0 means unlimited and ExpiresAt nil means never; RevokedAt is nil while the
// invite is live.
type Invite struct {
	Code         string
	GuildID      uuid.UUID
	ChannelID    *uuid.UUID
	InviterID    uuid.UUID
	TargetUserID *uuid.UUID
	MaxUses      int
	Uses         int
	ExpiresAt    *time.Time
	IsVanity     bool
	RevokedAt    *time.Time
	CreatedAt    time.Time
}

// IsLive reports whether the invite can still be claimed: not revoked, not past
// its expiry, and not out of uses. It is advisory only — it is evaluated in Go
// against a snapshot, so it may go stale the instant it is read. The
// authoritative check is the conditional UPDATE in Claim.
func (i *Invite) IsLive() bool {
	if i.RevokedAt != nil {
		return false
	}
	if i.ExpiresAt != nil && !i.ExpiresAt.After(time.Now()) {
		return false
	}
	if i.MaxUses > 0 && i.Uses >= i.MaxUses {
		return false
	}
	return true
}

// Claim is what a successful invite claim yields: enough to complete the join
// without re-reading the invite. The caller (not this package) turns it into
// guild membership.
type Claim struct {
	GuildID   uuid.UUID
	ChannelID *uuid.UUID
	InviterID uuid.UUID
}

// Repository is the data access layer for guild_invites.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository builds a Repository over the given connection pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// inviteColumns is the canonical select list, shared so every scan target below
// stays in the same order as scanInvite expects.
const inviteColumns = `code, guild_id, channel_id, inviter_id, target_user_id,
	max_uses, uses, expires_at, is_vanity, revoked_at, created_at`

// scanInvite reads one guild_invites row in inviteColumns order.
func scanInvite(row pgx.Row) (*Invite, error) {
	inv := &Invite{}
	err := row.Scan(
		&inv.Code,
		&inv.GuildID,
		&inv.ChannelID,
		&inv.InviterID,
		&inv.TargetUserID,
		&inv.MaxUses,
		&inv.Uses,
		&inv.ExpiresAt,
		&inv.IsVanity,
		&inv.RevokedAt,
		&inv.CreatedAt,
	)
	if err != nil {
		return nil, err
	}
	return inv, nil
}

// pgUniqueViolation returns the *pgconn.PgError behind err when it is a unique
// constraint violation (SQLSTATE 23505), else nil. The constraint name lets
// callers tell a code collision apart from the vanity and addressed-invite
// partial unique indexes, which mean entirely different things to the user.
func pgUniqueViolation(err error) *pgconn.PgError {
	var pgErr *pgconn.PgError
	if stderrors.As(err, &pgErr) && pgErr.Code == "23505" {
		return pgErr
	}
	return nil
}

// Create inserts an invite. When inv.Code is empty a random code is generated
// and a collision on the primary key is retried up to codeMaxAttempts times; a
// caller-supplied code (a vanity URL) is used verbatim and a collision is
// reported as a Conflict, because silently picking a different code would not be
// what the caller asked for. On success inv.Code and inv.CreatedAt are populated
// from the row that was actually written.
func (r *Repository) Create(ctx context.Context, inv *Invite) error {
	const query = `
		INSERT INTO guild_invites (
			code, guild_id, channel_id, inviter_id, target_user_id,
			max_uses, uses, expires_at, is_vanity
		)
		VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8)
		RETURNING created_at
	`

	explicitCode := inv.Code != ""
	attempts := codeMaxAttempts
	if explicitCode {
		attempts = 1
	}

	for attempt := 0; attempt < attempts; attempt++ {
		if !explicitCode {
			code, err := generateCode()
			if err != nil {
				return errors.Internal("failed to generate invite code", err)
			}
			inv.Code = code
		}

		err := r.pool.QueryRow(ctx, query,
			inv.Code,
			inv.GuildID,
			inv.ChannelID,
			inv.InviterID,
			inv.TargetUserID,
			inv.MaxUses,
			inv.ExpiresAt,
			inv.IsVanity,
		).Scan(&inv.CreatedAt)
		if err == nil {
			return nil
		}

		if pgErr := pgUniqueViolation(err); pgErr != nil {
			switch pgErr.ConstraintName {
			case "idx_guild_invites_target":
				return errors.Conflict("an invite for this user is already pending")
			case "idx_guild_invites_vanity":
				return errors.Conflict("this guild already has a vanity url")
			default:
				// Primary-key collision on the code itself.
				if explicitCode {
					return errors.Conflict("invite code is already taken")
				}
				continue
			}
		}

		return errors.Internal("failed to create invite", err)
	}

	return errors.Internal("failed to allocate a unique invite code", nil)
}

// GetByCode loads an invite by its code regardless of whether it is still live,
// so callers can render "this invite has expired" instead of a bare 404.
// Returns NotFound when no such code exists.
func (r *Repository) GetByCode(ctx context.Context, code string) (*Invite, error) {
	inv, err := scanInvite(r.pool.QueryRow(ctx,
		`SELECT `+inviteColumns+` FROM guild_invites WHERE code = $1`, code))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("invite not found")
	}
	if err != nil {
		return nil, errors.Internal("failed to load invite", err)
	}
	return inv, nil
}

// ListByGuild returns a guild's non-revoked invites, newest first. Expired and
// exhausted invites are included: an admin managing the list needs to see them
// to clean them up.
func (r *Repository) ListByGuild(ctx context.Context, guildID uuid.UUID) ([]*Invite, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+inviteColumns+`
		 FROM guild_invites
		 WHERE guild_id = $1 AND revoked_at IS NULL
		 ORDER BY created_at DESC`, guildID)
	if err != nil {
		return nil, errors.Internal("failed to list guild invites", err)
	}
	defer rows.Close()

	return collectInvites(rows)
}

// ListForTarget returns the user's invite inbox: invites addressed to them that
// are still claimable. Dead invites are filtered out here rather than shown with
// a flag, because an inbox is a to-do list, not an audit log.
func (r *Repository) ListForTarget(ctx context.Context, userID uuid.UUID) ([]*Invite, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+inviteColumns+`
		 FROM guild_invites
		 WHERE target_user_id = $1
		   AND revoked_at IS NULL
		   AND (expires_at IS NULL OR expires_at > NOW())
		   AND (max_uses = 0 OR uses < max_uses)
		 ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, errors.Internal("failed to list invites", err)
	}
	defer rows.Close()

	return collectInvites(rows)
}

// collectInvites drains rows into invites, failing on the first scan error.
func collectInvites(rows pgx.Rows) ([]*Invite, error) {
	invites := make([]*Invite, 0)
	for rows.Next() {
		inv, err := scanInvite(rows)
		if err != nil {
			return nil, errors.Internal("failed to scan invite", err)
		}
		invites = append(invites, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to read invites", err)
	}
	return invites, nil
}

// Revoke marks an invite revoked and reports whether it changed anything. A
// second revoke of the same code returns (false, nil) rather than an error: the
// caller's intent is already satisfied, and reporting it lets the caller skip a
// duplicate event.
func (r *Repository) Revoke(ctx context.Context, code string) (bool, error) {
	tag, err := r.pool.Exec(ctx,
		`UPDATE guild_invites SET revoked_at = NOW()
		 WHERE code = $1 AND revoked_at IS NULL`, code)
	if err != nil {
		return false, errors.Internal("failed to revoke invite", err)
	}
	return tag.RowsAffected() > 0, nil
}

// SetVanity replaces a guild's vanity invite with one bearing the given code.
//
// The old vanity row is demoted (is_vanity = false) and revoked in the same
// transaction as the insert: the schema allows only one is_vanity row per guild,
// so doing this in two statements outside a transaction could leave a guild with
// no vanity at all if the insert failed. Demoting rather than deleting keeps the
// old code dead instead of reusable by someone else.
func (r *Repository) SetVanity(ctx context.Context, guildID uuid.UUID, vanity string, inviterID uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return errors.Internal("failed to begin transaction", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx,
		`UPDATE guild_invites SET is_vanity = false, revoked_at = COALESCE(revoked_at, NOW())
		 WHERE guild_id = $1 AND is_vanity`, guildID); err != nil {
		return errors.Internal("failed to clear previous vanity url", err)
	}

	// A vanity link never expires and has no use limit; that is the whole point
	// of publishing it.
	if _, err := tx.Exec(ctx,
		`INSERT INTO guild_invites (code, guild_id, inviter_id, max_uses, uses, is_vanity)
		 VALUES ($1, $2, $3, 0, 0, true)`, vanity, guildID, inviterID); err != nil {
		if pgErr := pgUniqueViolation(err); pgErr != nil {
			return errors.Conflict("this vanity url is already taken")
		}
		return errors.Internal("failed to set vanity url", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return errors.Internal("failed to commit vanity url", err)
	}
	return nil
}

// ClearVanity removes a guild's vanity invite by demoting and revoking it. It is
// a no-op when the guild has none.
func (r *Repository) ClearVanity(ctx context.Context, guildID uuid.UUID) error {
	if _, err := r.pool.Exec(ctx,
		`UPDATE guild_invites SET is_vanity = false, revoked_at = COALESCE(revoked_at, NOW())
		 WHERE guild_id = $1 AND is_vanity`, guildID); err != nil {
		return errors.Internal("failed to clear vanity url", err)
	}
	return nil
}

// Claim consumes one use of an invite on behalf of userID and returns what the
// caller needs to finish the join.
//
// Validity and consumption happen in one conditional UPDATE on purpose. Reading
// the invite and then incrementing it lets two concurrent joins both observe
// uses < max_uses and both succeed, blowing past a single-use invite; here the
// row lock taken by the UPDATE serializes them and the loser matches zero rows.
//
// Zero rows means "not claimable" and is always reported as the same NotFound.
// Distinguishing expired from revoked from addressed-to-someone-else from
// never-existed would turn this endpoint into an oracle for probing which codes
// are real.
func (r *Repository) Claim(ctx context.Context, code string, userID uuid.UUID) (*Claim, error) {
	claim := &Claim{}
	err := r.pool.QueryRow(ctx, `
		UPDATE guild_invites SET uses = uses + 1
		WHERE code = $1 AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > NOW())
		  AND (max_uses = 0 OR uses < max_uses) AND (target_user_id IS NULL OR target_user_id = $2)
		RETURNING guild_id, channel_id, inviter_id
	`, code, userID).Scan(&claim.GuildID, &claim.ChannelID, &claim.InviterID)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("invite is invalid or expired")
	}
	if err != nil {
		return nil, errors.Internal("failed to claim invite", err)
	}
	return claim, nil
}
