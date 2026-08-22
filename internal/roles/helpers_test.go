package roles

import (
	"context"
	stderrors "errors"
	"os"
	"strconv"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// fixture is a seeded guild with an @everyone role and one channel, plus the
// roles Service under test.
//
// Every test builds its own guild with freshly generated ids, so tests never
// contend for rows and the (optional) Redis instance never sees key collisions.
type fixture struct {
	pool    *pgxpool.Pool
	svc     *Service
	perms   *perms.Service
	repo    *perms.Repository
	ctx     context.Context
	owner   uuid.UUID
	guildID uuid.UUID
	chanID  uuid.UUID
	everyID uuid.UUID
}

// newFixture seeds an owner (who is also a member, so member-only reads work), a
// guild with its @everyone role, and one channel.
func newFixture(t *testing.T, c *cache.Cache) *fixture {
	t.Helper()

	pool := testutil.Pool(t)
	permsSvc := perms.NewService(pool, c)
	f := &fixture{
		pool:  pool,
		perms: permsSvc,
		repo:  permsSvc.Repository(),
		svc:   NewService(pool, permsSvc, nil),
		ctx:   context.Background(),
	}

	f.owner = testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	f.guildID = testutil.SeedGuild(t, pool, f.owner)
	f.chanID = testutil.SeedChannel(t, pool, f.guildID, f.owner, 0)
	testutil.SeedGuildMembership(t, pool, f.guildID, f.owner, "member")
	f.everyID = testutil.SeedEveryoneRole(t, pool, f.guildID, int64(permissions.DefaultEveryone))

	return f
}

// mustRole creates a role by direct insert, bypassing the service's
// authorization so a test can set up a hierarchy it is not yet allowed to build.
func (f *fixture) mustRole(t *testing.T, name string, position int32, bits permissions.Bits) uuid.UUID {
	t.Helper()
	return testutil.SeedRole(t, f.pool, f.guildID, name, position, int64(bits))
}

// join seeds a user, adds them to the guild and grants them roleID (pass
// uuid.Nil for a plain member), returning the new user's id. The grant goes in
// directly, for the same reason mustRole does.
func (f *fixture) join(t *testing.T, handle string, roleID uuid.UUID) uuid.UUID {
	t.Helper()
	id := testutil.SeedUser(t, f.pool, handle+"-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, f.pool, f.guildID, id, "member")
	if roleID != uuid.Nil {
		testutil.SeedMemberRole(t, f.pool, roleID, f.guildID, id)
	}
	return id
}

// as returns a context authenticated as userID, the shape every RPC in this
// package expects.
func (f *fixture) as(userID uuid.UUID) context.Context {
	return interceptor.ContextWithAuth(context.Background(), userID.String(), "", nil)
}

// role reloads a role so a test can assert on what was actually persisted rather
// than on the value the service returned.
func (f *fixture) role(t *testing.T, roleID uuid.UUID) *perms.Role {
	t.Helper()
	r, err := f.repo.GetRole(f.ctx, roleID)
	if err != nil {
		t.Fatalf("reload role: %v", err)
	}
	return r
}

// mustSetOverwrite writes a channel overwrite directly through the repository,
// bypassing the service's authorization so a test can set up state it is not
// allowed to create.
func (f *fixture) mustSetOverwrite(t *testing.T, targetID uuid.UUID, targetType string, allow, deny permissions.Bits) {
	t.Helper()
	o := &perms.Overwrite{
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

// requireCode asserts that err is an AppError carrying the expected gRPC code.
// The code is asserted rather than the message so a reworded error does not
// break a security test, while a downgraded one (Forbidden → OK) still does.
func requireCode(t *testing.T, err error, want codes.Code, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected %s, got nil error", what, want)
	}
	var appErr *errors.AppError
	if !stderrors.As(err, &appErr) {
		t.Fatalf("%s: expected an *errors.AppError, got %T: %v", what, err, err)
	}
	if appErr.Code != want {
		t.Fatalf("%s: expected %s, got %s (%v)", what, want, appErr.Code, err)
	}
}

// newTestCache connects to the Redis instance named by REDIS_HOST/REDIS_PORT/
// REDIS_PASSWORD, skipping the test when it is unreachable. Only the
// cache-invalidation test needs it; every other test runs with a nil cache.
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
