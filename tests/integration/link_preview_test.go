package integration

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/channels"
	"github.com/Alexander-D-Karpov/concord/internal/chat"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	unfurl "github.com/Alexander-D-Karpov/concord/internal/messaging/linkpreview"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// captureEnqueuer stands in for the real Unfurler on the send path.
//
// The chat service's contract with the unfurler is exactly one method that
// returns nothing, so a fake proves the whole thing the send path is responsible
// for: that the right URLs are handed off, and that they are handed off rather
// than fetched. The fetching half is tested in internal/messaging/linkpreview,
// where the SSRF dial policy can be relaxed enough to reach an httptest server.
type captureEnqueuer struct {
	mu   sync.Mutex
	jobs []unfurl.Job
}

func (c *captureEnqueuer) Enqueue(j unfurl.Job) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.jobs = append(c.jobs, j)
}

func (c *captureEnqueuer) drain() []unfurl.Job {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.jobs
	c.jobs = nil
	return out
}

// previewChatRepository builds the chat repository these tests seed through, so
// messages get real snowflakes and a real search_vector.
func previewChatRepository(t *testing.T, pool *pgxpool.Pool) *chat.Repository {
	t.Helper()
	return chat.NewRepository(pool, infra.NewSnowflakeGenerator(1))
}

// previewChatService builds a chat service with the link-preview pipeline wired
// and every optional collaborator omitted, so nothing but the code under test can
// affect the outcome.
func previewChatService(t *testing.T, pool *pgxpool.Pool, enq chat.PreviewEnqueuer) *chat.Service {
	t.Helper()
	hub := events.NewHub(zap.NewNop(), pool, nil)
	svc := chat.NewService(
		previewChatRepository(t, pool),
		channels.NewRepository(pool),
		guilds.NewRepository(pool),
		hub, nil, nil, nil, nil, nil,
	)
	svc.SetPermissionChecker(perms.NewService(pool, nil))
	svc.SetLinkPreviews(enq, unfurl.NewRepository(pool))
	return svc
}

// setLinkPreviewsEnabled writes the guild setting directly. GuildSettings has no
// row until something writes one, and the defaults treat "absent" as enabled.
func setLinkPreviewsEnabled(t *testing.T, pool *pgxpool.Pool, guildID uuid.UUID, enabled bool) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO guild_settings (guild_id, link_previews_enabled)
		VALUES ($1, $2)
		ON CONFLICT (guild_id) DO UPDATE SET link_previews_enabled = EXCLUDED.link_previews_enabled
	`, guildID, enabled)
	require.NoError(t, err)
}

// seedPreview writes a cache row and attaches it to a message, standing in for a
// worker that has already run.
func seedPreview(t *testing.T, pool *pgxpool.Pool, messageID int64, rawURL, title string) string {
	t.Helper()
	ctx := context.Background()
	repo := unfurl.NewRepository(pool)

	normalized, hash, err := unfurl.NormalizeURL(rawURL)
	require.NoError(t, err)
	require.NoError(t, repo.UpsertCache(ctx, unfurl.CacheRow{
		URLHash: hash, URL: normalized, Title: title,
		Status: unfurl.StatusOK, ExpiresAt: time.Now().Add(unfurl.CacheTTL),
	}))
	require.NoError(t, repo.AttachToMessage(ctx, messageID, unfurl.ScopeRoom, []string{hash}))
	return hash
}

func TestSendMessageHandsOffLinkPreviewsWithoutFetching(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool,
		"message_link_previews", "link_preview_cache", "messages",
		"channel_overwrites", "role_members", "guild_roles",
		"guild_settings", "guild_members", "channels", "guilds", "users")

	author := testutil.SeedUser(t, pool, "preview-author")
	guildID := testutil.SeedGuild(t, pool, author)
	channelID := testutil.SeedChannel(t, pool, guildID, author, 0)
	testutil.SeedGuildMembership(t, pool, guildID, author, "member")

	enq := &captureEnqueuer{}
	svc := previewChatService(t, pool, enq)
	ctx := authed(author)

	t.Run("urls are extracted and enqueued", func(t *testing.T) {
		msg, err := svc.SendMessage(ctx, chat.SendMessageParams{
			RoomID:  channelID.String(),
			Content: "read https://example.com/a?utm_source=x and <https://example.com/quiet>",
		})
		require.NoError(t, err)

		jobs := enq.drain()
		require.Len(t, jobs, 1)
		require.Equal(t, msg.ID, jobs[0].MessageID)
		require.Equal(t, unfurl.ScopeRoom, jobs[0].Scope)
		require.Equal(t, channelID, jobs[0].ScopeID)
		// Normalized (tracking parameter stripped) and the suppressed one absent.
		require.Equal(t, []string{"https://example.com/a"}, jobs[0].URLs)
	})

	t.Run("a message with no links enqueues nothing", func(t *testing.T) {
		_, err := svc.SendMessage(ctx, chat.SendMessageParams{
			RoomID:  channelID.String(),
			Content: "no links here at all",
		})
		require.NoError(t, err)
		require.Empty(t, enq.drain())
	})

	t.Run("editing re-extracts", func(t *testing.T) {
		msg, err := svc.SendMessage(ctx, chat.SendMessageParams{
			RoomID:  channelID.String(),
			Content: "https://example.com/before",
		})
		require.NoError(t, err)
		enq.drain()

		seedPreview(t, pool, msg.ID, "https://example.com/before", "Before")

		_, err = svc.EditMessage(ctx, channelID.String(), msg.ID, "https://example.com/after")
		require.NoError(t, err)

		jobs := enq.drain()
		require.Len(t, jobs, 1)
		require.Equal(t, []string{"https://example.com/after"}, jobs[0].URLs)

		// The stale preview is gone rather than left attached to text that no
		// longer mentions it.
		var n int
		require.NoError(t, pool.QueryRow(context.Background(),
			`SELECT count(*) FROM message_link_previews WHERE message_id = $1`, msg.ID).Scan(&n))
		require.Zero(t, n)
	})

	t.Run("the guild setting is enforced, not advisory", func(t *testing.T) {
		setLinkPreviewsEnabled(t, pool, guildID, false)

		_, err := svc.SendMessage(ctx, chat.SendMessageParams{
			RoomID:  channelID.String(),
			Content: "https://example.com/disabled",
		})
		require.NoError(t, err)
		require.Empty(t, enq.drain(), "link_previews_enabled=false must not cause an outbound fetch")

		setLinkPreviewsEnabled(t, pool, guildID, true)
	})
}

func TestReadPathAttachesLinkPreviews(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool,
		"message_link_previews", "link_preview_cache", "messages",
		"channel_overwrites", "role_members", "guild_roles",
		"guild_settings", "guild_members", "channels", "guilds", "users")

	author := testutil.SeedUser(t, pool, "preview-reader")
	guildID := testutil.SeedGuild(t, pool, author)
	channelID := testutil.SeedChannel(t, pool, guildID, author, 0)
	testutil.SeedGuildMembership(t, pool, guildID, author, "member")

	svc := previewChatService(t, pool, &captureEnqueuer{})
	ctx := authed(author)

	msg, err := svc.SendMessage(ctx, chat.SendMessageParams{
		RoomID:  channelID.String(),
		Content: "https://example.com/read",
	})
	require.NoError(t, err)

	hash := seedPreview(t, pool, msg.ID, "https://example.com/read", "Readable")

	t.Run("GetMessage carries the preview", func(t *testing.T) {
		got, err := svc.GetMessage(ctx, channelID.String(), msg.ID)
		require.NoError(t, err)
		require.Len(t, got.LinkPreviews, 1)
		require.Equal(t, "Readable", got.LinkPreviews[0].Title)
	})

	t.Run("ListMessages carries the preview", func(t *testing.T) {
		msgs, _, err := svc.ListMessages(ctx, channelID.String(), nil, nil, 50)
		require.NoError(t, err)
		require.NotEmpty(t, msgs)
		var found bool
		for _, m := range msgs {
			if m.ID == msg.ID {
				found = true
				require.Len(t, m.LinkPreviews, 1)
			}
		}
		require.True(t, found)
	})

	t.Run("a suppressed preview disappears from the read path", func(t *testing.T) {
		_, err := pool.Exec(context.Background(),
			`UPDATE message_link_previews SET suppressed = true
			 WHERE message_id = $1 AND url_hash = $2`, msg.ID, hash)
		require.NoError(t, err)

		got, err := svc.GetMessage(ctx, channelID.String(), msg.ID)
		require.NoError(t, err)
		require.Empty(t, got.LinkPreviews)

		_, err = pool.Exec(context.Background(),
			`UPDATE message_link_previews SET suppressed = false
			 WHERE message_id = $1 AND url_hash = $2`, msg.ID, hash)
		require.NoError(t, err)
	})

	t.Run("turning the guild setting off hides previews that already exist", func(t *testing.T) {
		setLinkPreviewsEnabled(t, pool, guildID, false)

		got, err := svc.GetMessage(ctx, channelID.String(), msg.ID)
		require.NoError(t, err)
		require.Empty(t, got.LinkPreviews)

		setLinkPreviewsEnabled(t, pool, guildID, true)

		got, err = svc.GetMessage(ctx, channelID.String(), msg.ID)
		require.NoError(t, err)
		require.Len(t, got.LinkPreviews, 1)
	})
}
