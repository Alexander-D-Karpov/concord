package tasks

import (
	"context"
	stderrors "errors"
	"sync"
	"testing"
	"time"

	tasksv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/tasks/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// fixture is a seeded guild with one board and the tasks Service under test.
//
// Every test builds its own guild and board with freshly generated ids, so tests
// never contend for rows and can run against the shared package pool.
type fixture struct {
	pool  *pgxpool.Pool
	repo  *Repository
	svc   *Service
	sink  *recordingSink
	perms *perms.Service

	owner   uuid.UUID
	guildID uuid.UUID
	boardID uuid.UUID
	columns []*Column
}

// newFixture seeds an owner, their guild (with @everyone carrying
// permissions.DefaultEveryone) and a board with the default columns.
//
// The board is created through the repository rather than the service so that a
// test of CreateBoard's own permission gate does not depend on that gate already
// passing.
func newFixture(t *testing.T) *fixture {
	t.Helper()

	pool := testutil.Pool(t)
	repo := NewRepository(pool)
	sink := &recordingSink{}
	permsSvc := perms.NewService(pool, nil)

	svc := NewService(repo, sink)
	svc.SetPermissionChecker(permsSvc)

	f := &fixture{pool: pool, repo: repo, svc: svc, sink: sink, perms: permsSvc}
	f.owner = testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	f.guildID = testutil.SeedGuild(t, pool, f.owner)
	testutil.SeedGuildMembership(t, pool, f.guildID, f.owner, "member")

	board, columns, err := repo.CreateBoard(context.Background(), &Board{
		GuildID:   f.guildID,
		Name:      "board",
		CreatedBy: f.owner,
	}, DefaultColumnNames)
	if err != nil {
		t.Fatalf("seed board: %v", err)
	}
	f.boardID = board.ID
	f.columns = columns
	return f
}

// as returns a context authenticated as userID, the shape every service method
// in this package expects.
func (f *fixture) as(userID uuid.UUID) context.Context {
	return interceptor.ContextWithAuth(context.Background(), userID.String(), "", nil)
}

// member seeds a user and joins them to the guild with no roles beyond
// @everyone, which carries VIEW_TASKS and CREATE_TASKS but nothing more.
func (f *fixture) member(t *testing.T, handle string) uuid.UUID {
	t.Helper()
	id := testutil.SeedUser(t, f.pool, handle+"-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, f.pool, f.guildID, id, "member")
	return id
}

// memberWith seeds a member holding a role that carries the given bits on top of
// the @everyone baseline. position must be unique within the guild.
func (f *fixture) memberWith(t *testing.T, handle string, position int32, bits permissions.Bits) uuid.UUID {
	t.Helper()
	id := f.member(t, handle)
	role := testutil.SeedRole(t, f.pool, f.guildID, handle+"-role-"+uuid.NewString()[:8],
		position, int64(permissions.DefaultEveryone|bits))
	testutil.SeedMemberRole(t, f.pool, role, f.guildID, id)
	return id
}

// stranger seeds a user who is not a member of the guild. The permission checker
// reports zero bits for them, so every gated call must refuse.
func (f *fixture) stranger(t *testing.T) uuid.UUID {
	t.Helper()
	return testutil.SeedUser(t, f.pool, "stranger-"+uuid.NewString()[:8])
}

// column returns the fixture board's column with the given name.
func (f *fixture) column(t *testing.T, name string) *Column {
	t.Helper()
	for _, c := range f.columns {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("fixture has no column %q", name)
	return nil
}

// mustCard creates a card as the given user and fails the test if it does not
// work, for the many tests whose subject is something other than creation.
func (f *fixture) mustCard(t *testing.T, as uuid.UUID, columnID uuid.UUID, title string) *Card {
	t.Helper()
	card, err := f.svc.CreateCard(f.as(as), CreateCardInput{
		ColumnID: columnID.String(),
		Title:    title,
	})
	if err != nil {
		t.Fatalf("create card %q: %v", title, err)
	}
	return card
}

// cardsIn returns the ids of a column's cards in stored rank order, which is what
// every client renders.
func (f *fixture) cardsIn(t *testing.T, columnID uuid.UUID) []uuid.UUID {
	t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT id FROM task_cards WHERE column_id = $1 ORDER BY rank ASC, id ASC`, columnID)
	if err != nil {
		t.Fatalf("list cards: %v", err)
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan card: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list cards: %v", err)
	}
	return ids
}

// ranksIn returns a column's ranks in order, for assertions about the ordering
// itself rather than about which cards are where.
func (f *fixture) ranksIn(t *testing.T, columnID uuid.UUID) []string {
	t.Helper()
	rows, err := f.pool.Query(context.Background(),
		`SELECT rank FROM task_cards WHERE column_id = $1 ORDER BY rank ASC, id ASC`, columnID)
	if err != nil {
		t.Fatalf("list ranks: %v", err)
	}
	defer rows.Close()

	var ranks []string
	for rows.Next() {
		var r string
		if err := rows.Scan(&r); err != nil {
			t.Fatalf("scan rank: %v", err)
		}
		ranks = append(ranks, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("list ranks: %v", err)
	}
	return ranks
}

// reloadCard reads a card back from the database, so a test asserts on what was
// actually persisted rather than on the value a method returned.
func (f *fixture) reloadCard(t *testing.T, id uuid.UUID) *Card {
	t.Helper()
	card, err := f.repo.GetCard(context.Background(), id)
	if err != nil {
		t.Fatalf("reload card %s: %v", id, err)
	}
	return card
}

// columnExists reports whether a column row is still present.
func (f *fixture) columnExists(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	var exists bool
	if err := f.pool.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM task_columns WHERE id = $1)`, id).Scan(&exists); err != nil {
		t.Fatalf("check column %s: %v", id, err)
	}
	return exists
}

// concurrency is how many goroutines a contention test may run.
//
// It is bounded by the connection pool, not picked arbitrarily: each contending
// transaction holds a connection while it waits for the container lock, so more
// goroutines than connections would deadlock the test on pool acquisition rather
// than exercise the thing under test.
func (f *fixture) concurrency() int {
	n := int(f.pool.Config().MaxConns) - 1
	if n > 8 {
		n = 8
	}
	if n < 2 {
		n = 2
	}
	return n
}

// waitEvents blocks until the sink has recorded at least want events, or fails
// the test. Fan-out is detached from the request on purpose (see
// Service.broadcast), so a test that asserts on events has to wait for it.
func (f *fixture) waitEvents(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.sink.mu.Lock()
		got := len(f.sink.events)
		f.sink.mu.Unlock()
		if got >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d events, saw %d", want, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// assertStrictlyAscending is the invariant a board's ordering must satisfy: the
// ranks of a column, read back in stored order, are strictly increasing. Two
// equal ranks mean two cards claiming one slot, which is exactly what the
// container lock and the unique constraint exist to prevent.
func assertStrictlyAscending(t *testing.T, ranks []string) {
	t.Helper()
	for i := 1; i < len(ranks); i++ {
		if ranks[i-1] >= ranks[i] {
			t.Fatalf("ranks are not strictly ascending at %d: %q >= %q", i, ranks[i-1], ranks[i])
		}
	}
	for i, r := range ranks {
		if !validRank(r) {
			t.Fatalf("stored rank %d is malformed: %q", i, r)
		}
	}
}

// recordingSink captures the events a mutation announced, so tests can assert on
// the real-time contract without standing up a Hub and a subscriber.
type recordingSink struct {
	mu     sync.Mutex
	events []*tasksv1.TaskEvent
	users  []uuid.UUID
}

// PublishToUser implements EventSink.
func (s *recordingSink) PublishToUser(_ context.Context, userID uuid.UUID, ev *tasksv1.TaskEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	s.users = append(s.users, userID)
}

// reset drops everything recorded so far.
func (s *recordingSink) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = nil
	s.users = nil
}

// snapshot returns a copy of the recorded events.
func (s *recordingSink) snapshot() []*tasksv1.TaskEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*tasksv1.TaskEvent(nil), s.events...)
}

// requireCode asserts that err is an AppError carrying the expected gRPC code.
// The code is asserted rather than the message so a reworded error does not break
// a security test, while a downgraded one (Forbidden → OK) still does.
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
