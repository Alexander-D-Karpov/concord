package push

import (
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
)

// fakePresence reports a fixed presence per user, and offline for anyone absent.
type fakePresence map[uuid.UUID]string

func (f fakePresence) GetStatus(id uuid.UUID) string {
	if s, ok := f[id]; ok {
		return s
	}
	return users.StatusOffline
}

// TestHereRequiresLivePresence pins the fix for @here behaving like @everyone.
//
// users.status holds the status PREFERENCE, and migration 020 defaults it to
// 'online'. Reading that column as "is online" meant every member who had simply
// never changed their setting counted as present, so @here reached the entire
// channel. Online must come from live presence instead.
func TestHereRequiresLivePresence(t *testing.T) {
	connected := uuid.New()
	disconnected := uuid.New()
	invisible := uuid.New()

	n := &Notifier{presence: fakePresence{
		connected: users.StatusOnline,
		// disconnected is absent from the map: no live session.
		invisible: users.StatusOnline,
	}}

	cases := []struct {
		name string
		c    Candidate
		want bool
	}{
		{
			name: "connected member with the default preference is online",
			c:    Candidate{UserID: connected, StatusPreference: users.StatusOnline},
			want: true,
		},
		{
			name: "default preference but no live session is NOT online",
			c:    Candidate{UserID: disconnected, StatusPreference: users.StatusOnline},
			want: false,
		},
		{
			name: "connected but invisible is not online to others",
			c:    Candidate{UserID: invisible, StatusPreference: users.StatusInvisible},
			want: false,
		},
		{
			name: "connected but dnd is not counted as online for @here",
			c:    Candidate{UserID: connected, StatusPreference: users.StatusDND},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := n.isOnline(tc.c); got != tc.want {
				t.Errorf("isOnline = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHereWithoutPresenceReachesNobody checks the unwired case fails safe.
//
// An unwired lookup means presence is unknown. Resolving that to "online" would
// restore the bug wholesale on any deployment that forgot the wiring, so the
// honest answer is offline.
func TestHereWithoutPresenceReachesNobody(t *testing.T) {
	n := &Notifier{}
	c := Candidate{UserID: uuid.New(), StatusPreference: users.StatusOnline}
	if n.isOnline(c) {
		t.Error("with no presence lookup wired, nobody should count as online for @here")
	}
}
