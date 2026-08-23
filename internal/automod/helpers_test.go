package automod

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// fixture is a seeded guild plus the automod Service under test.
//
// Every test builds its own guild with freshly generated ids, so tests never
// contend for rows and can share the package's process-wide pool.
type fixture struct {
	pool *pgxpool.Pool
	repo *Repository
	svc  *Service

	counter *fakeCounter
	mod     *recordingModerator

	owner     uuid.UUID
	guildID   uuid.UUID
	channelID uuid.UUID
	member    uuid.UUID
}

// newFixture seeds an owner, their guild (with @everyone carrying the default
// permissions), one channel and one ordinary member, and wires a Service with a
// real permission checker, a real audit logger, and deterministic stand-ins for
// the window counter and the member-timeout applier.
//
// The counter is faked rather than pointed at a real Redis because the two spam
// triggers and the raid detector are precisely the behaviours a real Redis makes
// hardest to test: asserting on them otherwise means either sleeping through a
// real window or depending on a service the test suite does not require.
func newFixture(t *testing.T) *fixture {
	t.Helper()

	pool := testutil.Pool(t)
	repo := NewRepository(pool)
	svc := NewService(repo, nil, zap.NewNop())
	svc.SetPermissionChecker(perms.NewService(pool, nil))
	svc.SetAuditLogger(audit.NewLogger(pool, zap.NewNop()))

	counter := &fakeCounter{counts: make(map[string]int64)}
	svc.counters = counter
	mod := &recordingModerator{}
	svc.SetModerator(mod)

	f := &fixture{pool: pool, repo: repo, svc: svc, counter: counter, mod: mod}
	f.owner = testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	f.guildID = testutil.SeedGuild(t, pool, f.owner)
	testutil.SeedGuildMembership(t, pool, f.guildID, f.owner, "admin")
	f.channelID = testutil.SeedChannel(t, pool, f.guildID, f.owner, 0)
	f.member = testutil.SeedUser(t, pool, "member-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, pool, f.guildID, f.member, "member")
	return f
}

// ownerCtx returns a context authenticated as the guild owner, who holds
// ADMINISTRATOR and therefore MANAGE_GUILD.
func (f *fixture) ownerCtx() context.Context {
	return interceptor.ContextWithAuth(context.Background(), f.owner.String(), "owner", nil)
}

// createRule stores a rule through the service (so authorization and validation
// are exercised) and returns it.
func (f *fixture) createRule(t *testing.T, r Rule) Rule {
	t.Helper()
	r.GuildID = f.guildID
	if r.Name == "" {
		r.Name = "rule-" + uuid.NewString()[:8]
	}
	r.Enabled = true
	out, err := f.svc.CreateRule(f.ownerCtx(), r)
	if err != nil {
		t.Fatalf("CreateRule(%+v): %v", r, err)
	}
	return out
}

// send evaluates one message from the ordinary member in the fixture's channel.
func (f *fixture) send(content string) Decision {
	return f.svc.EvaluateMessage(context.Background(), Message{
		GuildID: f.guildID, ChannelID: f.channelID, AuthorID: f.member, Content: content,
	})
}

// fakeCounter is an in-memory windowCounter. It ignores the window, because a
// test that wants to observe a threshold being crossed cares about the count and
// not about wall-clock expiry; failNext makes it report the Redis-is-down case on
// demand.
type fakeCounter struct {
	mu       sync.Mutex
	counts   map[string]int64
	failNext bool
}

// count increments the in-memory counter for key.
func (c *fakeCounter) count(_ context.Context, key string, _ time.Duration) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failNext {
		return 0, errNoCounter
	}
	c.counts[key]++
	return c.counts[key], nil
}

// recordingModerator captures the timeouts automod applies instead of writing
// them, so a test can assert on the consequence without depending on the guilds
// package.
type recordingModerator struct {
	mu    sync.Mutex
	calls []moderatorCall
}

// moderatorCall is one recorded timeout.
type moderatorCall struct {
	guildID uuid.UUID
	userID  uuid.UUID
	until   time.Time
}

// TimeoutMember records the call.
func (m *recordingModerator) TimeoutMember(_ context.Context, guildID, userID uuid.UUID, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, moderatorCall{guildID, userID, until})
	return nil
}

// snapshot returns a copy of the recorded calls.
func (m *recordingModerator) snapshot() []moderatorCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]moderatorCall, len(m.calls))
	copy(out, m.calls)
	return out
}

// auditActions returns the audit actions recorded for the fixture's guild, for
// asserting that automatic actions are auditable.
func (f *fixture) auditActions(t *testing.T) []string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT action FROM audit_log WHERE room_id = $1 ORDER BY created_at, id`, f.guildID.String())
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			t.Fatalf("scan audit action: %v", err)
		}
		out = append(out, a)
	}
	return out
}

// contains reports whether haystack holds needle.
func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// memberContext returns a context authenticated as an ordinary member, used to
// prove the administration surface fails closed.
func memberContext(userID uuid.UUID) context.Context {
	return interceptor.ContextWithAuth(context.Background(), userID.String(), "member", nil)
}
