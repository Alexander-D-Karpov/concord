package integration

import (
	"context"
	"testing"
	"time"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/dm"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/social/blocks"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// blockUser writes the raw block edge. The friends service is not used here on
// purpose: these tests are about whether enforcement reads the relation, not about
// how it is written, and going through the service would drag in the whole friend
// event fan-out.
func blockUser(t *testing.T, pool *pgxpool.Pool, blocker, blocked uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO blocked_users (blocker_id, blocked_id) VALUES ($1, $2)
		 ON CONFLICT DO NOTHING`, blocker, blocked)
	require.NoError(t, err)
}

// seedUser inserts a user whose nullable text columns are empty strings rather than
// NULL.
//
// testutil.SeedUser leaves avatar_url NULL (001 declares it plain TEXT with no
// default), and users.Repository scans that column into a non-pointer string, so
// any read of such a row fails on the scan. Tests that only assert "an error came
// back" cannot tell that apart from the check they meant to exercise -- which is
// exactly the false pass this helper exists to avoid.
func seedUser(t *testing.T, pool *pgxpool.Pool, handle string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO users (handle, display_name, avatar_url, avatar_thumbnail_url, bio)
		 VALUES ($1, $1, '', '', '') RETURNING id`, handle).Scan(&id))
	return id
}

// newBlockedDMService builds a DM service with block enforcement wired and nothing
// else optional: no cache (so every lookup is a real query), no voice, no push.
func newBlockedDMService(t *testing.T, pool *pgxpool.Pool) *dm.Service {
	t.Helper()
	hub := events.NewHub(zap.NewNop(), pool, nil)
	svc := dm.NewService(
		dm.NewRepository(pool),
		dm.NewMessageRepository(pool, infra.NewSnowflakeGenerator(1), nil),
		users.NewRepository(pool),
		hub, nil, nil, nil, nil, nil, zap.NewNop(),
	)
	svc.SetBlocks(blocks.NewService(pool, nil))
	return svc
}

func authed(userID uuid.UUID) context.Context {
	return interceptor.ContextWithAuth(context.Background(), userID.String(), "handle", nil)
}

// TestBlockedUserCannotOpenOrUseDM is the core regression: before this, IsBlocked
// had exactly one caller in the whole repository (rejecting an inbound friend
// request), so a blocked user could open a DM and keep messaging.
func TestBlockedUserCannotOpenOrUseDM(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "dm_messages", "dm_channels", "blocked_users", "users")

	alice := seedUser(t, pool, "alice-blocks")
	bob := seedUser(t, pool, "bob-blocks")
	svc := newBlockedDMService(t, pool)

	// A pre-existing channel, so the send path is reachable at all.
	channelID := testutil.SeedDMChannel(t, pool, alice, bob)

	blockUser(t, pool, alice, bob)

	t.Run("blocked party cannot open a DM", func(t *testing.T) {
		_, err := svc.GetOrCreateDM(authed(bob), alice.String())
		require.Error(t, err)
	})

	t.Run("blocker cannot open a DM either", func(t *testing.T) {
		// Symmetric enforcement: the relation is not a one-way filter.
		_, err := svc.GetOrCreateDM(authed(alice), bob.String())
		require.Error(t, err)
	})

	t.Run("blocked party cannot send on the existing channel", func(t *testing.T) {
		_, err := svc.SendMessage(authed(bob), dm.SendParams{ChannelID: channelID.String(), Content: "hello?"})
		require.Error(t, err)
	})

	t.Run("blocker cannot send either", func(t *testing.T) {
		_, err := svc.SendMessage(authed(alice), dm.SendParams{ChannelID: channelID.String(), Content: "go away"})
		require.Error(t, err)
	})

	t.Run("an unrelated pair is unaffected", func(t *testing.T) {
		carol := seedUser(t, pool, "carol-blocks")
		ch, err := svc.GetOrCreateDM(authed(bob), carol.String())
		require.NoError(t, err)
		_, err = svc.SendMessage(authed(bob), dm.SendParams{ChannelID: ch.ID.String(), Content: "hi"})
		require.NoError(t, err)
	})
}

// TestBlockDoesNotLeakThatABlockExists locks the error semantics. A distinct
// "you are blocked" status would turn GetOrCreateDM into an oracle: anyone could
// poll it to learn exactly who has blocked them, and to detect the moment a block
// was applied.
func TestBlockDoesNotLeakThatABlockExists(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "dm_messages", "dm_channels", "blocked_users", "users")

	alice := seedUser(t, pool, "alice-leak")
	bob := seedUser(t, pool, "bob-leak")
	svc := newBlockedDMService(t, pool)

	blockUser(t, pool, alice, bob)

	_, blockedErr := svc.GetOrCreateDM(authed(bob), alice.String())
	require.Error(t, blockedErr)

	// A user id that has never existed.
	_, missingErr := svc.GetOrCreateDM(authed(bob), uuid.NewString())
	require.Error(t, missingErr)

	require.Equal(t, missingErr.Error(), blockedErr.Error(),
		"a blocked target must be indistinguishable from a nonexistent one")
}

// TestBlockedMessagesAreFilterableWithoutAnNPlus1 checks the read-side answer:
// message reads are not filtered server-side, but the caller gets the whole block
// set in one call so it can collapse locally.
func TestBlockedMessagesAreFilterableWithoutAnNPlus1(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "dm_messages", "dm_channels", "blocked_users", "users")

	alice := seedUser(t, pool, "alice-filter")
	bob := seedUser(t, pool, "bob-filter")
	carol := seedUser(t, pool, "carol-filter")
	svc := newBlockedDMService(t, pool)

	blockUser(t, pool, alice, bob)   // alice blocked bob
	blockUser(t, pool, carol, alice) // carol blocked alice

	ids, err := svc.BlockedUserIDs(authed(alice))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{bob.String(), carol.String()}, ids,
		"the set must be symmetric: outgoing and incoming edges both hide messages")
}

// TestPresenceDoesNotReachABlocker covers the shared-room leak. Blocking deletes
// the friendship, so the friend fan-out was already safe, but blocking does not
// remove either party from a guild -- so without an exclusion set every
// online/away/offline transition was still delivered over the room broadcast.
func TestPresenceDoesNotReachABlocker(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool,
		"blocked_users", "role_members", "guild_roles", "guild_members", "channels", "guilds", "users")

	alice := seedUser(t, pool, "alice-presence")
	bob := seedUser(t, pool, "bob-presence")
	carol := seedUser(t, pool, "carol-presence")

	// channel_members is a view over guild_members joined to channels, so guild
	// membership is what puts all three in the same "room".
	roomID := testutil.SeedRoom(t, pool, alice, 0)
	for _, u := range []uuid.UUID{alice, bob, carol} {
		testutil.SeedMembership(t, pool, roomID, u, "member")
	}

	// Bob blocked Alice. Alice's presence must not reach Bob; Carol still gets it.
	blockUser(t, pool, bob, alice)

	hub := events.NewHub(zap.NewNop(), pool, nil)
	bobStream := newRecordingStream()
	carolStream := newRecordingStream()
	require.NotNil(t, hub.AddClient(bob.String(), bobStream))
	require.NotNil(t, hub.AddClient(carol.String(), carolStream))
	require.True(t, hub.Subscribe(bob.String(), roomID.String()))
	require.True(t, hub.Subscribe(carol.String(), roomID.String()))

	pm := users.NewPresenceManager(users.NewRepository(pool), hub)
	pm.SetBlocks(blocks.NewService(pool, nil))

	require.NoError(t, pm.SetOnline(context.Background(), alice))

	// Delivery is asynchronous (a per-client write pump), so wait for the event that
	// must arrive before asserting on the one that must not.
	require.Eventually(t, func() bool { return carolStream.count() > 0 }, 5*time.Second, 20*time.Millisecond,
		"an unrelated room member must still receive presence")
	require.Zero(t, bobStream.count(), "a blocker must not receive the blocked user's presence")
}

// recordingStream is a minimal StreamService_EventStreamServer that counts sends,
// so a broadcast can be observed without a gRPC connection.
type recordingStream struct {
	streamv1.StreamService_EventStreamServer
	ch chan *streamv1.ServerEvent
}

func newRecordingStream() *recordingStream {
	return &recordingStream{ch: make(chan *streamv1.ServerEvent, 64)}
}

func (r *recordingStream) Send(e *streamv1.ServerEvent) error {
	r.ch <- e
	return nil
}

func (r *recordingStream) Context() context.Context { return context.Background() }

// count reports how many events the write pump has delivered so far.
func (r *recordingStream) count() int { return len(r.ch) }
