package users

import (
	"context"
	"testing"
	"time"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/stretchr/testify/require"
)

// TestEffectiveStatusCollapsesInvisible pins the pure function every read path is
// required to route through. If this ever returns "invisible", every caller in
// the system leaks simultaneously.
func TestEffectiveStatusCollapsesInvisible(t *testing.T) {
	for _, presence := range []string{StatusOnline, StatusIdle, StatusAway, StatusOffline, ""} {
		require.Equal(t, StatusOffline, EffectiveStatus(StatusInvisible, presence),
			"invisible must render offline regardless of live presence (%q)", presence)
	}

	// Idle is surfaced, which is the whole reason it was added: it is a real
	// third liveness value and not a synonym for away.
	require.Equal(t, StatusIdle, EffectiveStatus(StatusOnline, StatusIdle))
	require.Equal(t, StatusAway, EffectiveStatus(StatusOnline, StatusAway))
	require.Equal(t, StatusDND, EffectiveStatus(StatusDND, StatusIdle))
	require.Equal(t, StatusOffline, EffectiveStatus(StatusDND, StatusOffline))

	// Normalisation must preserve invisible rather than folding it into offline;
	// that fold is what made the feature fake before.
	require.Equal(t, StatusInvisible, NormalizeStatusPreference("invisible"))
	require.Equal(t, StatusOnline, NormalizeStatusPreference("nonsense"))
}

// TestInvisibleIsStoredAsOfflinePlusFlag pins the storage encoding, which is the
// load-bearing part of the design: several packages outside internal/users select
// users.status directly and return it, so the column must never contain a token
// that means anything other than what a naive reader would render.
func TestInvisibleIsStoredAsOfflinePlusFlag(t *testing.T) {
	svc, pm, pool := newProfileService(t)
	alice := seedProfileUser(t, pool, "inv-store")
	ctx := asUser(alice)

	require.NoError(t, pm.SetOnline(context.Background(), alice))
	_, err := svc.UpdateStatus(ctx, "invisible")
	require.NoError(t, err)

	var status string
	var invisible bool
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT status, invisible FROM users WHERE id = $1`, alice).Scan(&status, &invisible))
	require.Equal(t, StatusOffline, status,
		"the raw status column must be safe for a caller that never heard of invisible")
	require.True(t, invisible)

	// ...and the pair must reassemble into the real preference for the code that
	// does know, otherwise presence suppression cannot work.
	preference, err := svc.repo.GetStatusPreference(context.Background(), alice)
	require.NoError(t, err)
	require.Equal(t, StatusInvisible, preference)
}

// TestInvisibleDoesNotLeakThroughAnyReadPath walks every path in this package
// that returns a status to somebody else and asserts it says "offline", with a
// dnd user alongside as a control: if decoration silently stopped running, the
// control would report "offline" too and the invisible assertions would pass for
// the wrong reason.
func TestInvisibleDoesNotLeakThroughAnyReadPath(t *testing.T) {
	svc, pm, pool := newProfileService(t)
	ghost := seedProfileUser(t, pool, "inv-ghost")
	busy := seedProfileUser(t, pool, "inv-busy")
	viewer := seedProfileUser(t, pool, "inv-viewer")

	// Both are genuinely connected. That is what makes this a leak test rather
	// than a tautology: their live presence is online, so anything that reports
	// their real state would say so.
	require.NoError(t, pm.SetOnline(context.Background(), ghost))
	require.NoError(t, pm.SetOnline(context.Background(), busy))
	_, err := svc.UpdateStatus(asUser(ghost), "invisible")
	require.NoError(t, err)
	_, err = svc.UpdateStatus(asUser(busy), StatusDND)
	require.NoError(t, err)

	viewerCtx := asUser(viewer)

	t.Run("GetUser", func(t *testing.T) {
		u, err := svc.GetUser(viewerCtx, ghost.String())
		require.NoError(t, err)
		require.Equal(t, StatusOffline, u.Status)
		require.Empty(t, u.StatusPreference)
		require.False(t, u.Invisible)

		control, err := svc.GetUser(viewerCtx, busy.String())
		require.NoError(t, err)
		require.Equal(t, StatusDND, control.Status, "control: decoration must actually be running")
	})

	t.Run("GetUserByHandle", func(t *testing.T) {
		u, err := svc.GetUserByHandle(viewerCtx, "inv-ghost")
		require.NoError(t, err)
		require.Equal(t, StatusOffline, u.Status)
		require.Empty(t, u.StatusPreference)
	})

	t.Run("SearchUsers", func(t *testing.T) {
		found, _, err := svc.SearchUsers(viewerCtx, "inv-", 50, nil)
		require.NoError(t, err)
		require.NotEmpty(t, found)
		for _, u := range found {
			if u.ID == ghost {
				require.Equal(t, StatusOffline, u.Status)
				require.Empty(t, u.StatusPreference)
			}
			if u.ID == busy {
				require.Equal(t, StatusDND, u.Status, "control")
			}
		}
	})

	t.Run("ListUsersByIDs", func(t *testing.T) {
		listed, err := svc.ListUsersByIDs(viewerCtx, []string{ghost.String(), busy.String()})
		require.NoError(t, err)
		require.Len(t, listed, 2)
		for _, u := range listed {
			if u.ID == ghost {
				require.Equal(t, StatusOffline, u.Status)
				require.Empty(t, u.StatusPreference)
			}
			if u.ID == busy {
				require.Equal(t, StatusDND, u.Status, "control")
			}
		}
	})

	t.Run("GetProfile", func(t *testing.T) {
		p, err := svc.GetProfile(viewerCtx, ghost.String())
		require.NoError(t, err)
		require.Equal(t, StatusOffline, p.User.Status)
		require.Empty(t, p.User.StatusPreference)
		require.False(t, p.User.Invisible)
		require.False(t, p.Self)
	})

	t.Run("self view keeps the preference", func(t *testing.T) {
		u, err := svc.GetSelf(asUser(ghost))
		require.NoError(t, err)
		require.Equal(t, StatusInvisible, u.StatusPreference, "the owner must see their own choice")
		require.Equal(t, StatusOffline, u.Status, "even to themselves, the effective status is offline")

		p, err := svc.GetProfile(asUser(ghost), "")
		require.NoError(t, err)
		require.Equal(t, StatusInvisible, p.User.StatusPreference)
		require.True(t, p.Self)
	})

	t.Run("UpdatePresence returns the effective status", func(t *testing.T) {
		status, err := svc.UpdatePresence(asUser(ghost), StatusIdle)
		require.NoError(t, err)
		require.Equal(t, StatusOffline, status,
			"the one RPC that could echo the private preference back must not")

		status, err = svc.UpdatePresence(asUser(busy), StatusIdle)
		require.NoError(t, err)
		require.Equal(t, StatusDND, status, "control")
	})
}

// TestUpdatePresenceRejectsAway checks that the disconnect signal stays
// server-derived. A client able to assert "away" could fake its own disconnect --
// invisible mode for anyone who can send one RPC.
func TestUpdatePresenceRejectsAway(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "presence-away"))

	for _, bad := range []string{StatusAway, StatusOffline, StatusDND, StatusInvisible, "", "banana"} {
		_, err := svc.UpdatePresence(ctx, bad)
		require.Error(t, err, "presence %q must be rejected", bad)
	}

	status, err := svc.UpdatePresence(ctx, StatusIdle)
	require.NoError(t, err)
	require.Equal(t, StatusIdle, status)
}

// TestInvisiblePresenceFanOutIsSuppressed is the timing half of the leak. An
// invisible user's effective status never changes, so the *content* of a presence
// broadcast is constant -- but a burst of "offline" events arriving the moment
// somebody opens their laptop reconstructs the activity invisible mode hides.
func TestInvisiblePresenceFanOutIsSuppressed(t *testing.T) {
	svc, pm, pool := newProfileService(t)
	ghost := seedProfileUser(t, pool, "fanout-ghost")
	watcher := seedProfileUser(t, pool, "fanout-watcher")
	befriend(t, pool, ghost, watcher)

	stream := newRecordingStream()
	require.NotNil(t, svc.hub.AddClient(watcher.String(), stream))
	defer svc.hub.RemoveClient(watcher.String())

	// Control: while visible, a presence transition reaches the friend.
	require.NoError(t, pm.SetOnline(context.Background(), ghost))
	require.Eventually(t, func() bool { return stream.count() > 0 }, 5*time.Second, 10*time.Millisecond,
		"a visible user's presence must reach their friends")
	require.Equal(t, StatusOnline, stream.drainLastStatus(t))

	// Going invisible is a preference change and must be announced once, as
	// "offline" -- indistinguishable from a real disconnect.
	_, err := svc.UpdateStatus(asUser(ghost), "invisible")
	require.NoError(t, err)
	require.Eventually(t, func() bool { return stream.count() > 0 }, 5*time.Second, 10*time.Millisecond,
		"the transition into invisible must be announced")
	require.Equal(t, StatusOffline, stream.drainLastStatus(t))

	// Everything after that is silence, whatever the user's client does.
	require.NoError(t, pm.SetIdle(context.Background(), ghost))
	require.NoError(t, pm.SetOnline(context.Background(), ghost))
	require.NoError(t, pm.MarkDisconnected(context.Background(), ghost))
	require.NoError(t, pm.SetOffline(context.Background(), ghost))

	// A negative assertion needs a window to be wrong in; the control above proves
	// delivery takes well under this.
	time.Sleep(250 * time.Millisecond)
	require.Zero(t, stream.count(), "an invisible user's presence transitions must not be broadcast")

	// Coming back must be announced, or watchers would be stuck on the stale
	// "offline" until something unrelated moved it.
	require.NoError(t, pm.SetOnline(context.Background(), ghost))
	_, err = svc.UpdateStatus(asUser(ghost), StatusOnline)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return stream.count() > 0 }, 5*time.Second, 10*time.Millisecond,
		"leaving invisible must be announced")
	require.Equal(t, StatusOnline, stream.drainLastStatus(t))
}

// recordingStream is a minimal StreamService_EventStreamServer that captures
// sends, so a hub broadcast can be observed without a gRPC connection.
type recordingStream struct {
	streamv1.StreamService_EventStreamServer
	ch chan *streamv1.ServerEvent
}

// newRecordingStream returns a buffered recording stream.
func newRecordingStream() *recordingStream {
	return &recordingStream{ch: make(chan *streamv1.ServerEvent, 64)}
}

// Send records one delivered event.
func (r *recordingStream) Send(e *streamv1.ServerEvent) error {
	r.ch <- e
	return nil
}

// Context returns a background context; the hub only uses it for cancellation.
func (r *recordingStream) Context() context.Context { return context.Background() }

// count reports how many events are waiting to be inspected.
func (r *recordingStream) count() int { return len(r.ch) }

// drainLastStatus consumes every buffered event and returns the status carried by
// the last UserStatusChanged among them, failing the test if there was none.
func (r *recordingStream) drainLastStatus(t *testing.T) string {
	t.Helper()
	status := ""
	for {
		select {
		case e := <-r.ch:
			if sc := e.GetUserStatusChanged(); sc != nil {
				status = sc.GetStatus()
			}
		default:
			require.NotEmpty(t, status, "expected a UserStatusChanged event")
			return status
		}
	}
}

// TestStoredPreferenceReassembly covers the split encoding directly, including
// the defence-in-depth case where the literal token somehow reaches the column.
func TestStoredPreferenceReassembly(t *testing.T) {
	require.Equal(t, StatusInvisible, storedPreference(&User{Status: StatusOffline, Invisible: true}))
	require.Equal(t, StatusOffline, storedPreference(&User{Status: StatusOffline}))
	require.Equal(t, StatusDND, storedPreference(&User{Status: StatusDND}))
	require.Equal(t, StatusOnline, storedPreference(&User{Status: "garbage"}))
	require.Equal(t, StatusOffline, storedPreference(nil))

	// A row that somehow holds the literal token must still not escape.
	require.Equal(t, StatusOffline,
		EffectiveStatus(storedPreference(&User{Status: StatusInvisible}), StatusOnline))

	column, invisible := splitStatusPreference(StatusInvisible)
	require.Equal(t, StatusOffline, column)
	require.True(t, invisible)

	column, invisible = splitStatusPreference(StatusDND)
	require.Equal(t, StatusDND, column)
	require.False(t, invisible)
}

// TestActiveCustomStatusExpiryIsPure covers the read-side expiry helper without a
// database, including the cached-row case it exists for: a User struct served
// from the repository cache can outlive its own expiry regardless of what the
// database contains.
func TestActiveCustomStatusExpiryIsPure(t *testing.T) {
	now := time.Now()
	past, future := now.Add(-time.Second), now.Add(time.Hour)

	require.Nil(t, (&User{}).ActiveCustomStatus(now))
	require.Nil(t, (*User)(nil).ActiveCustomStatus(now))
	require.Nil(t, (&User{CustomStatusText: "x", CustomStatusExpiresAt: &past}).ActiveCustomStatus(now))
	require.NotNil(t, (&User{CustomStatusText: "x", CustomStatusExpiresAt: &future}).ActiveCustomStatus(now))
	require.NotNil(t, (&User{CustomStatusEmoji: "🎈"}).ActiveCustomStatus(now))

	// Exactly at the expiry instant the status is already gone: an expiry is a
	// deadline, not a grace period.
	require.Nil(t, (&User{CustomStatusText: "x", CustomStatusExpiresAt: &now}).ActiveCustomStatus(now))
}

// TestBirthdayOfHandlesPartialRows covers the nil-year reconstruction from the
// three columns, which is where a sentinel year would sneak back in.
func TestBirthdayOfHandlesPartialRows(t *testing.T) {
	month, day, year := int16(3), int16(4), int16(1988)

	require.Nil(t, (&User{}).BirthdayOf())
	require.Nil(t, (&User{BirthdayMonth: &month}).BirthdayOf(), "a half-set birthday is no birthday")

	b := (&User{BirthdayMonth: &month, BirthdayDay: &day}).BirthdayOf()
	require.NotNil(t, b)
	require.Equal(t, Birthday{Month: 3, Day: 4}, *b)
	require.False(t, b.HasYear())

	b = (&User{BirthdayMonth: &month, BirthdayDay: &day, BirthdayYear: &year}).BirthdayOf()
	require.Equal(t, 1988, b.Year)
	require.True(t, b.HasYear())
}
