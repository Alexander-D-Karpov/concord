package features

import (
	"context"
	"testing"
	"time"

	featuresv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/features/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/mentions"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// newSchedulerTestService builds a features Service wired the way the scheduled
// path needs: a real permission checker (the gate is what these tests are about)
// and a real mention parser, with no hub, cache or GIF provider.
//
// No ScheduledSender is installed, so delivery takes the degraded in-package
// path. That is deliberate: it is the path that must still refuse an
// unauthorized delivery, because it is what runs before the composition root
// wires the adapter.
func newSchedulerTestService(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	pool := testutil.Pool(t)
	svc := NewService(NewRepository(pool), nil, infra.NewSnowflakeGenerator(7), zap.NewNop(), nil)
	svc.SetPermissionChecker(perms.NewService(pool, nil))
	svc.SetMentionParser(mentions.NewParser(pool))
	return svc, pool
}

// scheduledStatus reads a scheduled message's status and last error.
func scheduledStatus(t *testing.T, pool *pgxpool.Pool, id int64) (status string, lastErr *string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(),
		`SELECT status, last_error FROM scheduled_messages WHERE id = $1`, id).Scan(&status, &lastErr); err != nil {
		t.Fatalf("read scheduled message %d: %v", id, err)
	}
	return status, lastErr
}

// countMessages returns how many messages exist in a channel.
func countMessages(t *testing.T, pool *pgxpool.Pool, roomID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM messages WHERE room_id = $1`, roomID).Scan(&n); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	return n
}

// TestScheduledDeliveryRefusesAuthorWhoLostAccess is the regression proof for the
// hazard this work exists to close: delivery used to insert straight into
// `messages` with no authorization at all, so a message scheduled while the
// author could post landed in the channel even after they lost SEND_MESSAGES.
func TestScheduledDeliveryRefusesAuthorWhoLostAccess(t *testing.T) {
	svc, pool := newSchedulerTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	author := testutil.SeedUser(t, pool, "author-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	room := testutil.SeedChannel(t, pool, guild, owner, 0)
	testutil.SeedGuildMembership(t, pool, guild, author, "member")

	// Due immediately: the row is written straight through the repository so the
	// test controls the scheduled time without waiting 30 seconds.
	id, _, err := svc.repo.InsertScheduledMessage(ctx, ScheduledMessageInput{
		RoomID: &room, AuthorID: author, Content: "posted after the fact",
		ScheduledFor: time.Now().Add(-time.Second),
	})
	if err != nil {
		t.Fatalf("InsertScheduledMessage: %v", err)
	}

	// Revoke the right to post between scheduling and delivery.
	testutil.SeedEveryoneRole(t, pool, guild, int64(permissions.DefaultEveryone&^permissions.SendMessages))

	svc.processScheduledMessages(ctx)

	if n := countMessages(t, pool, room); n != 0 {
		t.Fatalf("delivered %d messages into a channel the author may not post in, want 0", n)
	}
	status, lastErr := scheduledStatus(t, pool, id)
	if status != "failed" {
		t.Fatalf("status = %q, want %q (a revoked permission is permanent, not retryable)", status, "failed")
	}
	if lastErr == nil || *lastErr == "" {
		t.Fatalf("last_error not recorded")
	}
}

// TestScheduledDeliveryRefusesFormerMember covers the other half of losing
// access: still holding the permission on paper, but no longer being in the
// guild at all.
func TestScheduledDeliveryRefusesFormerMember(t *testing.T) {
	svc, pool := newSchedulerTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	author := testutil.SeedUser(t, pool, "author-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	room := testutil.SeedChannel(t, pool, guild, owner, 0)
	testutil.SeedGuildMembership(t, pool, guild, author, "member")

	id, _, err := svc.repo.InsertScheduledMessage(ctx, ScheduledMessageInput{
		RoomID: &room, AuthorID: author, Content: "still here?",
		ScheduledFor: time.Now().Add(-time.Second),
	})
	if err != nil {
		t.Fatalf("InsertScheduledMessage: %v", err)
	}

	if _, err := pool.Exec(ctx,
		`DELETE FROM guild_members WHERE guild_id = $1 AND user_id = $2`, guild, author); err != nil {
		t.Fatalf("remove member: %v", err)
	}

	svc.processScheduledMessages(ctx)

	if n := countMessages(t, pool, room); n != 0 {
		t.Fatalf("delivered %d messages for a non-member, want 0", n)
	}
	if status, _ := scheduledStatus(t, pool, id); status != "failed" {
		t.Fatalf("status = %q, want %q", status, "failed")
	}
}

// TestScheduledDeliveryDeliversAndParsesMentions is the positive case: an
// authorized author's message lands, carries its attachments, and has its
// mentions resolved the way a live send would.
func TestScheduledDeliveryDeliversAndParsesMentions(t *testing.T) {
	svc, pool := newSchedulerTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	// No hyphen: the mention scanner's handle class is [a-zA-Z0-9_], so a handle
	// containing '-' would only ever be matched up to the hyphen.
	target := testutil.SeedUser(t, pool, "target"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	room := testutil.SeedChannel(t, pool, guild, owner, 0)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")
	testutil.SeedGuildMembership(t, pool, guild, target, "member")

	var handle string
	if err := pool.QueryRow(ctx, `SELECT handle FROM users WHERE id = $1`, target).Scan(&handle); err != nil {
		t.Fatalf("read target handle: %v", err)
	}

	id, _, err := svc.repo.InsertScheduledMessage(ctx, ScheduledMessageInput{
		RoomID: &room, AuthorID: owner, Content: "morning @" + handle,
		ScheduledFor: time.Now().Add(-time.Second),
		Attachments: []SendAttachment{{
			URL: "http://example.invalid/a.png", Filename: "a.png",
			ContentType: "image/png", Size: 3, Width: 1, Height: 1,
		}},
	})
	if err != nil {
		t.Fatalf("InsertScheduledMessage: %v", err)
	}

	svc.processScheduledMessages(ctx)

	if status, lastErr := scheduledStatus(t, pool, id); status != "sent" {
		t.Fatalf("status = %q (last_error %v), want %q", status, lastErr, "sent")
	}
	if n := countMessages(t, pool, room); n != 1 {
		t.Fatalf("delivered %d messages, want 1", n)
	}

	var sentID int64
	if err := pool.QueryRow(ctx, `SELECT sent_message_id FROM scheduled_messages WHERE id = $1`, id).Scan(&sentID); err != nil {
		t.Fatalf("read sent_message_id: %v", err)
	}

	var mentions int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM message_mentions WHERE message_id = $1 AND user_id = $2`,
		sentID, target).Scan(&mentions); err != nil {
		t.Fatalf("count mentions: %v", err)
	}
	if mentions != 1 {
		t.Fatalf("message_mentions rows = %d, want 1 (scheduled sends must parse mentions)", mentions)
	}

	var attachments int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM message_attachments WHERE message_id = $1`, sentID).Scan(&attachments); err != nil {
		t.Fatalf("count attachments: %v", err)
	}
	if attachments != 1 {
		t.Fatalf("message_attachments rows = %d, want 1 (attachments_json must be replayed)", attachments)
	}
}

// TestScheduledDeliveryIsIdempotent asserts the reserved-snowflake scheme still
// holds after the rework: re-delivering the same row must not post twice.
func TestScheduledDeliveryIsIdempotent(t *testing.T) {
	svc, pool := newSchedulerTestService(t)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	room := testutil.SeedChannel(t, pool, guild, owner, 0)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")

	id, _, err := svc.repo.InsertScheduledMessage(ctx, ScheduledMessageInput{
		RoomID: &room, AuthorID: owner, Content: "once",
		ScheduledFor: time.Now().Add(-time.Second),
	})
	if err != nil {
		t.Fatalf("InsertScheduledMessage: %v", err)
	}

	svc.processScheduledMessages(ctx)

	// Simulate a crash between insert and MarkScheduledSent: the row goes back to
	// pending with its reserved id already assigned.
	if _, err := pool.Exec(ctx,
		`UPDATE scheduled_messages SET status = 'pending' WHERE id = $1`, id); err != nil {
		t.Fatalf("reset status: %v", err)
	}
	svc.processScheduledMessages(ctx)

	if n := countMessages(t, pool, room); n != 1 {
		t.Fatalf("delivered %d messages after a replay, want 1", n)
	}
}

// TestScheduleMessageRejectsUnpostableDestination asserts the schedule-time
// check, so a caller finds out immediately rather than hours later.
func TestScheduleMessageRejectsUnpostableDestination(t *testing.T) {
	svc, pool := newSchedulerTestService(t)

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	stranger := testutil.SeedUser(t, pool, "stranger-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	room := testutil.SeedChannel(t, pool, guild, owner, 0)

	ctx := interceptor.ContextWithAuth(context.Background(), stranger.String(), "stranger", nil)
	_, err := svc.ScheduleMessage(ctx, &featuresv1.ScheduleMessageRequest{
		RoomId:       room.String(),
		Content:      "let me in",
		ScheduledFor: timestamppb.New(time.Now().Add(time.Hour)),
	})
	if err == nil {
		t.Fatal("ScheduleMessage into a channel the caller cannot post in succeeded, want an error")
	}
}

// TestScheduledDeliveryFailsClosedWithoutChecker asserts the delivery loop
// refuses rather than falls back to the old unauthorized insert when the
// composition root forgot to install a permission checker.
func TestScheduledDeliveryFailsClosedWithoutChecker(t *testing.T) {
	pool := testutil.Pool(t)
	svc := NewService(NewRepository(pool), nil, infra.NewSnowflakeGenerator(8), zap.NewNop(), nil)
	ctx := context.Background()

	owner := testutil.SeedUser(t, pool, "owner-"+uuid.NewString()[:8])
	guild := testutil.SeedGuild(t, pool, owner)
	room := testutil.SeedChannel(t, pool, guild, owner, 0)
	testutil.SeedGuildMembership(t, pool, guild, owner, "member")

	if _, _, err := svc.repo.InsertScheduledMessage(ctx, ScheduledMessageInput{
		RoomID: &room, AuthorID: owner, Content: "should not land",
		ScheduledFor: time.Now().Add(-time.Second),
	}); err != nil {
		t.Fatalf("InsertScheduledMessage: %v", err)
	}

	svc.processScheduledMessages(ctx)

	if n := countMessages(t, pool, room); n != 0 {
		t.Fatalf("delivered %d messages with no permission checker wired, want 0", n)
	}
}
