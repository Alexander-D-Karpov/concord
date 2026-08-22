package chat

import (
	"context"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/channels"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
)

// newPolicyTestService builds a minimal chat.Service (no hub/slowmode/mentions) for
// exercising SendMessage's content policy against a live database.
//
// A real perms.Service is wired in rather than a fake: SendMessage now refuses to
// run without a checker, and the point of these tests is the content policy that
// sits *after* the permission gate, so the gate has to actually pass. A nil cache
// is a supported configuration — every call resolves straight from Postgres.
func newPolicyTestService(t *testing.T) (*Service, *guilds.Repository) {
	t.Helper()
	pool := testutil.Pool(t)
	repo := NewRepository(pool, infra.NewSnowflakeGenerator(1))
	channelsRepo := channels.NewRepository(pool)
	guildsRepo := guilds.NewRepository(pool)
	svc := NewService(repo, channelsRepo, guildsRepo, nil, nil, nil, nil, nil, nil)
	svc.SetPermissionChecker(perms.NewService(pool, nil))
	return svc, guildsRepo
}

// guildOf resolves the guild owning a channel, since settings are guild-scoped
// while the tests below seed and address channels.
func guildOf(t *testing.T, channelID uuid.UUID) uuid.UUID {
	t.Helper()
	pool := testutil.Pool(t)
	var guildID uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`SELECT guild_id FROM channels WHERE id = $1`, channelID).Scan(&guildID); err != nil {
		t.Fatalf("resolve guild for channel %s: %v", channelID, err)
	}
	return guildID
}

// TestSendMessageWordFilterCensor verifies filtered words are masked (whole-word,
// case-insensitive) in the stored message content, while substrings are untouched.
func TestSendMessageWordFilterCensor(t *testing.T) {
	svc, guildsRepo := newPolicyTestService(t)
	pool := testutil.Pool(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	room := testutil.SeedRoom(t, pool, owner, 0)
	// The guild owner resolves to every permission, so no role grant is needed for
	// SendMessages; the membership row still is, since a non-member resolves to
	// nothing at all.
	testutil.SeedMembership(t, pool, room, owner, "member")

	guildID := guildOf(t, room)
	s, _ := guildsRepo.GetSettings(ctx, guildID)
	s.WordFilters = []string{"badword"}
	if err := guildsRepo.UpdateSettings(ctx, guildID, s); err != nil {
		t.Fatal(err)
	}

	ownerCtx := interceptor.ContextWithAuth(ctx, owner.String(), "owner", nil)
	msg, err := svc.SendMessage(ownerCtx, SendMessageParams{
		RoomID:  room.String(),
		Content: "this BadWord and badword but not badwordy",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	// Both whole-word occurrences masked (case-insensitive); the substring "badwordy" is left alone.
	want := "this *** and *** but not badwordy"
	if msg.Content != want {
		t.Errorf("expected censored content %q, got %q", want, msg.Content)
	}

	// Editing must also censor — otherwise the filter is trivially bypassed.
	edited, err := svc.EditMessage(ownerCtx, room.String(), msg.ID, "sneaky badword edit")
	if err != nil {
		t.Fatalf("EditMessage: %v", err)
	}
	if edited.Content != "sneaky *** edit" {
		t.Errorf("expected edit to be censored, got %q", edited.Content)
	}
}

// TestCensorWordsUnicode covers non-ASCII (Cyrillic) whole-word filtering, since the
// deployment's default region is Russian-speaking.
func TestCensorWordsUnicode(t *testing.T) {
	got := censorWords("это плохое слово и плохоеы", []string{"плохое"})
	want := "это *** слово и плохоеы"
	if got != want {
		t.Errorf("censorWords unicode: got %q, want %q", got, want)
	}
	// Adjacent filtered words separated by a single space are both masked.
	got2 := censorWords("bad bad ok", []string{"bad"})
	if got2 != "*** *** ok" {
		t.Errorf("censorWords adjacent: got %q, want %q", got2, "*** *** ok")
	}
}
