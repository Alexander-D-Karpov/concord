package testutil

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SeedUser inserts a user with the given handle (also used as the display name) and
// returns its generated ID, failing the test on error.
func SeedUser(t *testing.T, pool *pgxpool.Pool, handle string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO users (handle, display_name) VALUES ($1, $2) RETURNING id`,
		handle, handle,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed user %q: %v", handle, err)
	}
	return id
}

// SeedGuild inserts a guild owned by owner with a random unique name, gives it an
// @everyone role carrying permissions.DefaultEveryone, and returns the guild ID.
// It does not add the owner as a member; use SeedMembership for that, so a test can
// exercise the not-a-member path.
//
// The @everyone role is not optional decoration. Nothing in the schema creates one
// — migration 028 only backfills guilds that predate it — and the resolver treats a
// guild without one as granting nobody anything, so a seeded member would fail
// every permission check for reasons that have nothing to do with the test.
func SeedGuild(t *testing.T, pool *pgxpool.Pool, owner uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO guilds (name, owner_id) VALUES ($1, $2) RETURNING id`,
		fmt.Sprintf("guild-%s", uuid.NewString()[:8]), owner,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed guild: %v", err)
	}
	SeedEveryoneRole(t, pool, id, int64(permissions.DefaultEveryone))
	return id
}

// SeedRole inserts a non-default role in guildID and returns its ID. position must
// be unique within the guild (guild_roles_position_uniq) and above 0, which belongs
// to @everyone; perms is the raw bitfield, so a caller writes
// int64(permissions.ManageChannels|permissions.KickMembers) rather than a name.
func SeedRole(t *testing.T, pool *pgxpool.Pool, guildID uuid.UUID, name string, position int32, perms int64) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO guild_roles (guild_id, name, position, permissions)
		 VALUES ($1, $2, $3, $4) RETURNING id`,
		guildID, name, position, perms,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed role %q: %v", name, err)
	}
	return id
}

// SeedEveryoneRole inserts (or, if the guild already has one, updates) the guild's
// @everyone role: is_default, position 0, managed. It returns the role ID.
//
// It updates an existing @everyone rather than failing, because SeedGuild already
// creates one: a test that wants a different baseline just calls this again. The
// update-then-insert is written out longhand instead of as ON CONFLICT because
// guild_roles_position_uniq is DEFERRABLE, and Postgres refuses to infer a
// deferrable constraint in an ON CONFLICT clause.
func SeedEveryoneRole(t *testing.T, pool *pgxpool.Pool, guildID uuid.UUID, perms int64) uuid.UUID {
	t.Helper()
	ctx := context.Background()

	var id uuid.UUID
	err := pool.QueryRow(ctx,
		`UPDATE guild_roles SET permissions = $2 WHERE guild_id = $1 AND is_default RETURNING id`,
		guildID, perms,
	).Scan(&id)
	if err == nil {
		return id
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("seed @everyone role: %v", err)
	}

	if err := pool.QueryRow(ctx,
		`INSERT INTO guild_roles (guild_id, name, position, permissions, is_default, managed)
		 VALUES ($1, '@everyone', 0, $2, true, true) RETURNING id`,
		guildID, perms,
	).Scan(&id); err != nil {
		t.Fatalf("seed @everyone role: %v", err)
	}
	return id
}

// SeedMemberRole grants roleID to userID in guildID. guildID is passed explicitly
// (rather than looked up from the role) because role_members stores it denormalized
// and verifies it against guild_roles with a composite foreign key — a mismatch is
// a constraint violation, which is exactly the mistake worth failing a test on.
func SeedMemberRole(t *testing.T, pool *pgxpool.Pool, roleID, guildID, userID uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO role_members (role_id, guild_id, user_id) VALUES ($1, $2, $3)
		 ON CONFLICT (role_id, user_id) DO NOTHING`,
		roleID, guildID, userID,
	)
	if err != nil {
		t.Fatalf("seed member role: %v", err)
	}
}

// SeedChannel inserts a text channel in guildID and returns its ID.
func SeedChannel(t *testing.T, pool *pgxpool.Pool, guildID, owner uuid.UUID, slowModeInterval int) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO channels (guild_id, name, type, created_by, slow_mode_interval)
		 VALUES ($1, $2, 0, $3, $4) RETURNING id`,
		guildID, fmt.Sprintf("chan-%s", uuid.NewString()[:8]), owner, slowModeInterval,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed channel: %v", err)
	}
	return id
}

// SeedRoom creates a guild and one text channel inside it, returning the CHANNEL
// id. It exists so the many tests written against the old flat room model keep
// working: a "room" is now a channel, and its guild is implicit.
func SeedRoom(t *testing.T, pool *pgxpool.Pool, owner uuid.UUID, slowModeInterval int) uuid.UUID {
	t.Helper()
	guildID := SeedGuild(t, pool, owner)
	return SeedChannel(t, pool, guildID, owner, slowModeInterval)
}

// SeedMembership joins userID to the guild owning channelID, at the authority
// level named by role. Membership is guild-level now, so passing any channel of a
// guild has the same effect. Callers that already hold a guild id should use
// SeedGuildMembership.
func SeedMembership(t *testing.T, pool *pgxpool.Pool, channelID, userID uuid.UUID, role string) {
	t.Helper()
	var guildID uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT guild_id FROM channels WHERE id = $1`, channelID).Scan(&guildID); err != nil {
		t.Fatalf("seed membership: resolve guild for channel %s: %v", channelID, err)
	}
	SeedGuildMembership(t, pool, guildID, userID, role)
}

// SeedGuildMembership joins userID to guildID and, when role names more authority
// than a plain member, grants them a role that carries it.
//
// The guild_members.legacy_role column is gone (migration 028), so role is no
// longer a column value — it is a shorthand this helper translates into real rows
// in guild_roles/role_members:
//
//	"" / "member"  membership only; @everyone already carries the member baseline
//	"moderator"    a Moderator role with the moderation bits
//	"admin"        an Admin role holding ADMINISTRATOR, which implies every bit
//
// The shorthand is kept (rather than deleted along with the enum) purely so the
// large body of tests written against the old model keeps expressing the same
// intent. New tests should say what they mean with SeedRole and SeedMemberRole.
func SeedGuildMembership(t *testing.T, pool *pgxpool.Pool, guildID, userID uuid.UUID, role string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO guild_members (guild_id, user_id) VALUES ($1, $2)
		 ON CONFLICT (guild_id, user_id) DO NOTHING`,
		guildID, userID,
	)
	if err != nil {
		t.Fatalf("seed guild membership: %v", err)
	}

	name, position, perms, ok := seededRole(role)
	if !ok {
		return
	}
	SeedMemberRole(t, pool, findOrCreateRole(t, pool, guildID, name, position, perms), guildID, userID)
}

// seededRole maps the legacy role shorthand onto the role SeedGuildMembership
// should grant, reporting false when membership alone is enough. An unrecognized
// string is treated as "member": a typo must not silently confer authority.
func seededRole(role string) (name string, position int32, perms int64, ok bool) {
	switch role {
	case "moderator":
		return "Moderator", 1, int64(permissions.DefaultEveryone |
			permissions.KickMembers | permissions.ModerateMembers |
			permissions.ManageMessages | permissions.ManageNicknames |
			permissions.MuteMembers | permissions.BypassSlowMode |
			permissions.ViewAuditLog), true
	case "admin":
		return "Admin", 2, int64(permissions.Administrator), true
	default:
		return "", 0, 0, false
	}
}

// findOrCreateRole returns the id of the guild's role with the given name,
// creating it if absent. Seeding two members at the same level must reuse one role:
// guild_roles_position_uniq forbids a second role at the same position, and giving
// the second one a different position would make the two members' hierarchy ranks
// differ for no reason the test asked for.
func findOrCreateRole(t *testing.T, pool *pgxpool.Pool, guildID uuid.UUID, name string, position int32, perms int64) uuid.UUID {
	t.Helper()

	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`SELECT id FROM guild_roles WHERE guild_id = $1 AND name = $2`, guildID, name).Scan(&id)
	if err == nil {
		return id
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("look up role %q: %v", name, err)
	}
	return SeedRole(t, pool, guildID, name, position, perms)
}

// SeedDMChannel inserts a direct-message channel between users a and b and returns its
// ID. The two IDs are stored in a canonical (sorted) order so the pair maps to a single
// channel regardless of argument order. Fails the test on error.
func SeedDMChannel(t *testing.T, pool *pgxpool.Pool, a, b uuid.UUID) uuid.UUID {
	t.Helper()
	u1, u2 := a, b
	if u1.String() > u2.String() {
		u1, u2 = u2, u1
	}
	var id uuid.UUID
	err := pool.QueryRow(context.Background(),
		`INSERT INTO dm_channels (user1_id, user2_id) VALUES ($1, $2) RETURNING id`,
		u1, u2,
	).Scan(&id)
	if err != nil {
		t.Fatalf("seed dm channel: %v", err)
	}
	return id
}
