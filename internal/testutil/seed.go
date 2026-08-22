package testutil

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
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

// SeedGuild inserts a guild owned by owner with a random unique name and returns
// its ID. It does not add the owner as a member; use SeedMembership for that, so a
// test can exercise the not-a-member path.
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
	return id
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

// SeedMembership joins userID to the guild owning channelID with the given role.
// Membership is guild-level now, so passing any channel of a guild has the same
// effect. Callers that already hold a guild id should use SeedGuildMembership.
func SeedMembership(t *testing.T, pool *pgxpool.Pool, channelID, userID uuid.UUID, role string) {
	t.Helper()
	var guildID uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT guild_id FROM channels WHERE id = $1`, channelID).Scan(&guildID); err != nil {
		t.Fatalf("seed membership: resolve guild for channel %s: %v", channelID, err)
	}
	SeedGuildMembership(t, pool, guildID, userID, role)
}

// SeedGuildMembership joins userID to guildID with the given role
// ("member"/"moderator"/"admin"), failing the test on error.
func SeedGuildMembership(t *testing.T, pool *pgxpool.Pool, guildID, userID uuid.UUID, role string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO guild_members (guild_id, user_id, legacy_role) VALUES ($1, $2, $3)
		 ON CONFLICT (guild_id, user_id) DO UPDATE SET legacy_role = EXCLUDED.legacy_role`,
		guildID, userID, role,
	)
	if err != nil {
		t.Fatalf("seed guild membership: %v", err)
	}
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
