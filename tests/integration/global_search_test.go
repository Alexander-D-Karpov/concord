package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/chat"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// searchTables is the truncation set for these tests, ordered so foreign keys are
// satisfied.
var searchTables = []string{
	"message_link_previews", "link_preview_cache", "message_attachments", "messages",
	"channel_overwrites", "role_members", "guild_roles",
	"guild_settings", "guild_members", "channels", "guilds", "users",
}

// denyViewChannel writes a role overwrite that removes VIEW_CHANNEL in one
// channel. This is the case a "every channel in my guilds" scope gets wrong: the
// caller is a full member of the guild and still must not see this channel.
func denyViewChannel(t *testing.T, pool *pgxpool.Pool, channelID, roleID uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO channel_overwrites (channel_id, target_id, target_type, allow, deny)
		VALUES ($1, $2, 'role', 0, $3)
	`, channelID, roleID, int64(permissions.ViewChannel))
	require.NoError(t, err)
}

// everyoneRole returns a guild's @everyone role id.
func everyoneRole(t *testing.T, pool *pgxpool.Pool, guildID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT id FROM guild_roles WHERE guild_id = $1 AND is_default`, guildID).Scan(&id))
	return id
}

// seedMessage inserts one message through the repository, so the search_vector
// trigger and attachment rows behave exactly as they do in production.
func seedMessage(t *testing.T, repo *chat.Repository, channelID, author uuid.UUID, content string, attach bool) *chat.Message {
	t.Helper()
	msg := &chat.Message{RoomID: channelID, AuthorID: author, Content: content, ReplyMentionAuthor: true}
	if attach {
		msg.Attachments = []chat.Attachment{{
			URL: "https://files.example/x.png", Filename: "x.png",
			ContentType: "image/png", Size: 12,
		}}
	}
	require.NoError(t, repo.Create(context.Background(), msg))
	return msg
}

func ids(msgs []*chat.Message) []int64 {
	out := make([]int64, len(msgs))
	for i, m := range msgs {
		out[i] = m.ID
	}
	return out
}

// TestGlobalSearchScopeRespectsChannelPermissions is the security case: search
// must be scoped by what the caller can see, not by what guilds they belong to.
func TestGlobalSearchScopeRespectsChannelPermissions(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, searchTables...)

	repo := previewChatRepository(t, pool)
	svc := previewChatService(t, pool, &captureEnqueuer{})

	owner := testutil.SeedUser(t, pool, "search-owner")
	alice := testutil.SeedUser(t, pool, "search-alice")

	// A guild alice belongs to, with a visible channel and a hidden one.
	guildA := testutil.SeedGuild(t, pool, owner)
	visible := testutil.SeedChannel(t, pool, guildA, owner, 0)
	hidden := testutil.SeedChannel(t, pool, guildA, owner, 0)
	testutil.SeedGuildMembership(t, pool, guildA, alice, "member")
	denyViewChannel(t, pool, hidden, everyoneRole(t, pool, guildA))

	// A second guild alice belongs to, to prove the search really is cross-guild.
	guildB := testutil.SeedGuild(t, pool, owner)
	otherGuild := testutil.SeedChannel(t, pool, guildB, owner, 0)
	testutil.SeedGuildMembership(t, pool, guildB, alice, "member")

	// A guild alice has nothing to do with.
	guildD := testutil.SeedGuild(t, pool, owner)
	foreign := testutil.SeedChannel(t, pool, guildD, owner, 0)

	wantVisible := seedMessage(t, repo, visible, owner, "needle in the visible channel", false)
	wantOther := seedMessage(t, repo, otherGuild, owner, "needle in another guild", false)
	hiddenMsg := seedMessage(t, repo, hidden, owner, "needle in the hidden channel", false)
	foreignMsg := seedMessage(t, repo, foreign, owner, "needle in a foreign guild", false)

	ctx := authed(alice)

	t.Run("results span guilds but exclude denied and non-member channels", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{Query: "needle"})
		require.NoError(t, err)

		got := ids(res.Messages)
		require.Contains(t, got, wantVisible.ID)
		require.Contains(t, got, wantOther.ID)
		require.NotContains(t, got, hiddenMsg.ID,
			"a VIEW_CHANNEL deny overwrite must remove the channel from search scope")
		require.NotContains(t, got, foreignMsg.ID,
			"a guild the caller is not a member of must never appear")
		require.Len(t, got, 2)
	})

	t.Run("asking for a denied channel by id returns empty, not an error", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			RoomID: hidden.String(), Query: "needle",
		})
		require.NoError(t, err, "search must not confirm a channel exists by erroring")
		require.Empty(t, res.Messages)
	})

	t.Run("asking for a non-member channel by id returns empty", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			RoomID: foreign.String(), Query: "needle",
		})
		require.NoError(t, err)
		require.Empty(t, res.Messages)
	})

	t.Run("asking for a channel that does not exist returns empty", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			RoomID: uuid.NewString(), Query: "needle",
		})
		require.NoError(t, err)
		require.Empty(t, res.Messages)
	})

	t.Run("scoping to one visible channel narrows correctly", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			RoomID: visible.String(), Query: "needle",
		})
		require.NoError(t, err)
		require.Equal(t, []int64{wantVisible.ID}, ids(res.Messages))
	})

	t.Run("the owner sees their own guild without a membership row", func(t *testing.T) {
		res, err := svc.SearchMessages(authed(owner), chat.SearchParams{Query: "needle"})
		require.NoError(t, err)
		require.Len(t, ids(res.Messages), 4, "the guild owner outranks every overwrite")
	})
}

// TestGlobalSearchCursorPagination is the regression proof for the ignored
// `before` parameter: every page of a paginated search used to return page one.
func TestGlobalSearchCursorPagination(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, searchTables...)

	repo := previewChatRepository(t, pool)
	svc := previewChatService(t, pool, &captureEnqueuer{})

	owner := testutil.SeedUser(t, pool, "cursor-owner")
	guildID := testutil.SeedGuild(t, pool, owner)
	channelID := testutil.SeedChannel(t, pool, guildID, owner, 0)
	testutil.SeedGuildMembership(t, pool, guildID, owner, "member")

	const total = 10
	want := make([]int64, 0, total)
	for i := 0; i < total; i++ {
		m := seedMessage(t, repo, channelID, owner, fmt.Sprintf("haystack needle %d", i), false)
		want = append(want, m.ID)
	}
	// Newest first, matching the query's ORDER BY id DESC.
	for i, j := 0, len(want)-1; i < j; i, j = i+1, j-1 {
		want[i], want[j] = want[j], want[i]
	}

	ctx := authed(owner)

	var got []int64
	seen := make(map[int64]struct{})
	cursor := ""
	for page := 0; page < total+2; page++ {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			Query: "needle", Limit: 3, Cursor: cursor,
		})
		require.NoError(t, err)

		for _, m := range res.Messages {
			_, dup := seen[m.ID]
			require.False(t, dup, "message %d returned on two pages", m.ID)
			seen[m.ID] = struct{}{}
			got = append(got, m.ID)
		}

		if !res.HasMore {
			require.Empty(t, res.NextCursor, "next_cursor must be empty on the last page")
			break
		}
		require.NotEmpty(t, res.NextCursor)
		cursor = res.NextCursor
	}

	require.Equal(t, want, got, "paging must return every row exactly once, in id order")

	t.Run("a malformed cursor is rejected rather than ignored", func(t *testing.T) {
		_, err := svc.SearchMessages(ctx, chat.SearchParams{Query: "needle", Cursor: "not-a-cursor"})
		require.Error(t, err)
	})
}

func TestGlobalSearchFilters(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, searchTables...)

	repo := previewChatRepository(t, pool)
	svc := previewChatService(t, pool, &captureEnqueuer{})

	owner := testutil.SeedUser(t, pool, "filter-owner")
	other := testutil.SeedUser(t, pool, "filter-other")
	guildID := testutil.SeedGuild(t, pool, owner)
	channelID := testutil.SeedChannel(t, pool, guildID, owner, 0)
	testutil.SeedGuildMembership(t, pool, guildID, owner, "member")
	testutil.SeedGuildMembership(t, pool, guildID, other, "member")

	mine := seedMessage(t, repo, channelID, owner, "needle from owner", false)
	theirs := seedMessage(t, repo, channelID, other, "needle from other", false)
	withFile := seedMessage(t, repo, channelID, owner, "needle with a file", true)

	ctx := authed(owner)

	t.Run("author_id narrows to one writer", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			Query: "needle", AuthorID: other.String(),
		})
		require.NoError(t, err)
		require.Equal(t, []int64{theirs.ID}, ids(res.Messages))
	})

	t.Run("has_attachment narrows to messages with files", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			Query: "needle", HasAttachment: true,
		})
		require.NoError(t, err)
		require.Equal(t, []int64{withFile.ID}, ids(res.Messages))
	})

	t.Run("date range bounds are applied", func(t *testing.T) {
		past := time.Now().Add(-time.Hour)
		future := time.Now().Add(time.Hour)

		res, err := svc.SearchMessages(ctx, chat.SearchParams{Query: "needle", SentAfter: &past})
		require.NoError(t, err)
		require.Len(t, res.Messages, 3)

		res, err = svc.SearchMessages(ctx, chat.SearchParams{Query: "needle", SentAfter: &future})
		require.NoError(t, err)
		require.Empty(t, res.Messages)

		res, err = svc.SearchMessages(ctx, chat.SearchParams{Query: "needle", SentBefore: &past})
		require.NoError(t, err)
		require.Empty(t, res.Messages)

		res, err = svc.SearchMessages(ctx, chat.SearchParams{Query: "needle", SentBefore: &future})
		require.NoError(t, err)
		require.Len(t, res.Messages, 3)
	})

	t.Run("full text matches lexemes, not substrings", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{Query: "needl"})
		require.NoError(t, err)
		require.Empty(t, res.Messages)
	})

	t.Run("filters compose with the keyset cursor", func(t *testing.T) {
		res, err := svc.SearchMessages(ctx, chat.SearchParams{
			Query: "needle", AuthorID: owner.String(), Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, res.Messages, 1)
		require.True(t, res.HasMore)

		next, err := svc.SearchMessages(ctx, chat.SearchParams{
			Query: "needle", AuthorID: owner.String(), Limit: 1, Cursor: res.NextCursor,
		})
		require.NoError(t, err)
		require.Len(t, next.Messages, 1)
		require.NotEqual(t, res.Messages[0].ID, next.Messages[0].ID)
		require.Contains(t, []int64{mine.ID, withFile.ID}, next.Messages[0].ID)
	})
}
