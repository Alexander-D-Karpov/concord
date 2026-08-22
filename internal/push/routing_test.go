package push

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// TestDispatcherRoutesByPlatform covers the fan-out rule that makes partial provider
// configuration usable: each device goes to its own platform's Sender, and a device
// on a platform with no configured Sender is skipped rather than misrouted.
func TestDispatcherRoutesByPlatform(t *testing.T) {
	pool := testutil.Pool(t)
	repo := NewRepository(pool)
	ctx := context.Background()
	user := testutil.SeedUser(t, pool, "pr-"+uuid.NewString()[:8])

	_ = repo.Upsert(ctx, Device{UserID: user, DeviceID: "a", Platform: PlatformAndroid, Token: "android-tok"})
	_ = repo.Upsert(ctx, Device{UserID: user, DeviceID: "i", Platform: PlatformIOS, Token: "ios-tok"})
	_ = repo.Upsert(ctx, Device{UserID: user, DeviceID: "w", Platform: PlatformWeb, Token: "web-tok"})

	android := &fakeSender{}
	ios := &fakeSender{}
	// No sender registered for web.
	d := NewDispatcher(repo, map[string]Sender{
		PlatformAndroid: android,
		PlatformIOS:     ios,
	}, zap.NewNop())

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	d.Start(runCtx)
	d.DispatchChat(user, "conv-1", "msg-1", "sender-1")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (android.count() == 0 || ios.count() == 0) {
		time.Sleep(10 * time.Millisecond)
	}

	if android.count() != 1 {
		t.Fatalf("android sender should receive exactly its own device, got %d", android.count())
	}
	if ios.count() != 1 {
		t.Fatalf("ios sender should receive exactly its own device, got %d", ios.count())
	}

	android.mu.Lock()
	androidToken := android.sent[0].Token
	android.mu.Unlock()
	if androidToken != "android-tok" {
		t.Errorf("android sender got the wrong token: %q", androidToken)
	}

	ios.mu.Lock()
	iosToken := ios.sent[0].Token
	ios.mu.Unlock()
	if iosToken != "ios-tok" {
		t.Errorf("ios sender got the wrong token: %q", iosToken)
	}

	// The web device must still exist: having no sender is not a delivery failure,
	// so it must not be mistaken for an invalid token and pruned.
	list, err := repo.ListByUser(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 {
		t.Errorf("a platform with no configured sender must not have its device pruned, got %d devices", len(list))
	}
}

// TestIsUnregisteredOnlyPrunesTokenFaults guards the distinction between "this token
// is dead" and "we built a bad request". Treating our own malformed payload as an
// invalid token would silently delete working devices.
func TestIsUnregisteredOnlyPrunesTokenFaults(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{
			name:    "explicit UNREGISTERED code",
			payload: `{"error":{"code":404,"status":"NOT_FOUND","details":[{"errorCode":"UNREGISTERED"}]}}`,
			want:    true,
		},
		{
			name:    "invalid argument naming the token field",
			payload: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Invalid value at 'message.token'"}}`,
			want:    true,
		},
		{
			name:    "invalid argument about our own payload",
			payload: `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Invalid value at 'message.android.ttl'"}}`,
			want:    false,
		},
		{
			name:    "unparseable body",
			payload: `not json at all`,
			want:    false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isUnregistered([]byte(tc.payload)); got != tc.want {
				t.Errorf("isUnregistered(%s) = %v, want %v", tc.payload, got, tc.want)
			}
		})
	}
}

// TestAPNsPayloadShape pins the two push shapes: a silent background push for chat
// (content-available, no alert) and a visible alert push for a call ring.
func TestAPNsPayloadShape(t *testing.T) {
	chat, err := apnsPayload(Message{
		Priority: priorityNormal,
		Data:     map[string]string{"type": "message", "message_id": "42"},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := string(chat)
	if !strings.Contains(got, `"content-available":1`) {
		t.Errorf("a chat push must be a silent background push, got %s", got)
	}
	if strings.Contains(got, `"alert"`) {
		t.Errorf("a chat push must not carry an alert (content stays off Apple's servers), got %s", got)
	}
	if !strings.Contains(got, `"message_id":"42"`) {
		t.Errorf("custom data must ride alongside aps, got %s", got)
	}

	call, err := apnsPayload(Message{Priority: priorityHigh, Data: map[string]string{"type": "call_invite"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(call), `"alert"`) {
		t.Errorf("a call ring must be an alert push, got %s", string(call))
	}
}

// TestBackoffDelayHonoursRetryAfter checks the provider's own pacing wins, and that
// our fallback stays bounded and jittered.
func TestBackoffDelayHonoursRetryAfter(t *testing.T) {
	if got := backoffDelay(1, 7*time.Second); got != 7*time.Second {
		t.Errorf("a provider Retry-After must win outright, got %v", got)
	}
	for attempt := 1; attempt <= 6; attempt++ {
		got := backoffDelay(attempt, 0)
		if got <= 0 || got > 8*time.Second {
			t.Errorf("attempt %d: backoff %v is out of bounds", attempt, got)
		}
	}
}
