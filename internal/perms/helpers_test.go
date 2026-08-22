package perms

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// newTestCache connects to the Redis instance named by REDIS_HOST/REDIS_PORT/
// REDIS_PASSWORD (defaulting to localhost:6379, db 0), skipping the test when it
// is unreachable. Tests never flush the database: every fixture uses freshly
// generated guild ids, so keys cannot collide with anything else in it.
func newTestCache(t *testing.T) *cache.Cache {
	t.Helper()

	host := os.Getenv("REDIS_HOST")
	if host == "" {
		host = "localhost"
	}
	port := 6379
	if p := os.Getenv("REDIS_PORT"); p != "" {
		if n, err := strconv.Atoi(p); err == nil {
			port = n
		}
	}
	c, err := cache.New(host, port, os.Getenv("REDIS_PASSWORD"), 0)
	if err != nil {
		t.Skipf("redis unavailable, skipping: %v", err)
	}
	return c
}

// fixture is a seeded guild with an @everyone role and one text channel, plus
// the Service under test.
type fixture struct {
	pool    *pgxpool.Pool
	svc     *Service
	repo    *Repository
	ctx     context.Context
	owner   uuid.UUID
	guildID uuid.UUID
	chanID  uuid.UUID
	everyID uuid.UUID
}

// newFixture seeds an owner, a guild, that guild's @everyone role (carrying
// permissions.DefaultEveryone) and one channel, then builds a Service over c.
//
// The @everyone role has to be created explicitly: migration 028 backfills one
// for guilds that existed when it ran, but nothing in the schema creates one for
// a guild inserted afterwards — that is the guild service's job, not the
// database's.
func newFixture(t *testing.T, c *cache.Cache) *fixture {
	t.Helper()

	pool := testutil.Pool(t)
	f := &fixture{
		pool: pool,
		svc:  NewService(pool, c),
		ctx:  context.Background(),
	}
	f.repo = f.svc.Repository()

	f.owner = testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	f.guildID = testutil.SeedGuild(t, pool, f.owner)
	f.chanID = testutil.SeedChannel(t, pool, f.guildID, f.owner, 0)
	// SeedGuild already creates @everyone, so this updates it in place rather than
	// inserting a second role at position 0, which guild_roles_position_uniq
	// would reject.
	f.everyID = testutil.SeedEveryoneRole(t, pool, f.guildID, int64(permissions.DefaultEveryone))

	if c != nil {
		t.Cleanup(func() { _ = c.Delete(f.ctx, epochKey(f.guildID)) })
	}
	return f
}

// mustRole creates a role in the fixture's guild and returns its id.
func (f *fixture) mustRole(t *testing.T, name string, position int32, bits permissions.Bits, isDefault bool) uuid.UUID {
	t.Helper()
	role := &Role{
		GuildID:     f.guildID,
		Name:        name,
		Position:    position,
		Permissions: bits,
		IsDefault:   isDefault,
	}
	if err := f.repo.CreateRole(f.ctx, role); err != nil {
		t.Fatalf("create role %q: %v", name, err)
	}
	return role.ID
}

// mustJoin adds a fresh user to the fixture's guild and returns their id.
func (f *fixture) mustJoin(t *testing.T, handle string) uuid.UUID {
	t.Helper()
	id := testutil.SeedUser(t, f.pool, handle+"-"+uuid.NewString()[:8])
	f.addMember(t, id)
	return id
}

// addMember joins userID to the fixture's guild carrying nothing beyond
// @everyone, so a test grants authority explicitly rather than inheriting it.
func (f *fixture) addMember(t *testing.T, userID uuid.UUID) {
	t.Helper()
	testutil.SeedGuildMembership(t, f.pool, f.guildID, userID, "")
}

// mustGrant assigns a role to a member, failing the test on error.
func (f *fixture) mustGrant(t *testing.T, roleID, userID uuid.UUID) {
	t.Helper()
	if err := f.repo.AddMemberRole(f.ctx, roleID, f.guildID, userID, f.owner); err != nil {
		t.Fatalf("grant role: %v", err)
	}
}

// mustOverwrite writes a channel overwrite, failing the test on error.
func (f *fixture) mustOverwrite(t *testing.T, targetID uuid.UUID, targetType string, allow, deny permissions.Bits) {
	t.Helper()
	o := &Overwrite{
		ChannelID:  f.chanID,
		TargetID:   targetID,
		TargetType: targetType,
		Allow:      allow,
		Deny:       deny,
	}
	if err := f.repo.SetOverwrite(f.ctx, o); err != nil {
		t.Fatalf("set overwrite: %v", err)
	}
}
