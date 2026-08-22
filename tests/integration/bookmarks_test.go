package integration

import (
	"context"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/features"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestLoadMessageForBookmarkEnforcesAccess covers the authorization boundary added
// with snapshots. Before this, SaveBookmark trusted the client's message_id and
// room_id outright; once a content snapshot is stored, that would be a read
// primitive for any message id in the database.
func TestLoadMessageForBookmarkEnforcesAccess(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "bookmarks", "messages", "dm_messages", "dm_participants",
		"dm_channels", "guild_members", "channels", "guilds", "users")

	ctx := context.Background()
	repo := features.NewRepository(pool)
	snowflake := infra.NewSnowflakeGenerator(1)

	member := testutil.SeedUser(t, pool, "member")
	outsider := testutil.SeedUser(t, pool, "outsider")
	roomID := testutil.SeedRoom(t, pool, member, 0)
	testutil.SeedMembership(t, pool, roomID, member, "member")

	msgID := snowflake.Generate()
	_, err := pool.Exec(ctx,
		`INSERT INTO messages (id, room_id, author_id, content) VALUES ($1,$2,$3,$4)`,
		msgID, roomID, member, "secret room content")
	require.NoError(t, err)

	t.Run("member can resolve the message", func(t *testing.T) {
		snap, err := repo.LoadMessageForBookmark(ctx, member, msgID)
		require.NoError(t, err)
		require.Equal(t, "secret room content", snap.Content)
		require.NotNil(t, snap.RoomID)
		require.Equal(t, roomID, *snap.RoomID)
		require.Nil(t, snap.ChannelID)
	})

	t.Run("non-member cannot", func(t *testing.T) {
		_, err := repo.LoadMessageForBookmark(ctx, outsider, msgID)
		require.ErrorIs(t, err, pgx.ErrNoRows)
	})

	t.Run("unknown message id cannot", func(t *testing.T) {
		_, err := repo.LoadMessageForBookmark(ctx, member, snowflake.Generate())
		require.ErrorIs(t, err, pgx.ErrNoRows)
	})

	t.Run("dm participant can, non-participant cannot", func(t *testing.T) {
		alice := testutil.SeedUser(t, pool, "dm-alice")
		bob := testutil.SeedUser(t, pool, "dm-bob")
		channelID := testutil.SeedDMChannel(t, pool, alice, bob)

		dmID := snowflake.Generate()
		_, err := pool.Exec(ctx,
			`INSERT INTO dm_messages (id, channel_id, author_id, content) VALUES ($1,$2,$3,$4)`,
			dmID, channelID, alice, "private dm content")
		require.NoError(t, err)

		snap, err := repo.LoadMessageForBookmark(ctx, bob, dmID)
		require.NoError(t, err)
		require.Equal(t, "private dm content", snap.Content)
		require.NotNil(t, snap.ChannelID)
		require.Equal(t, channelID, *snap.ChannelID)
		require.Nil(t, snap.RoomID)

		_, err = repo.LoadMessageForBookmark(ctx, outsider, dmID)
		require.ErrorIs(t, err, pgx.ErrNoRows)
	})
}

// TestBookmarkSnapshotSurvivesSourceDeletion is the reason snapshots are stored at
// save time rather than joined at read time.
func TestBookmarkSnapshotSurvivesSourceDeletion(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "bookmarks", "messages", "guild_members", "channels", "guilds", "users")

	ctx := context.Background()
	repo := features.NewRepository(pool)
	snowflake := infra.NewSnowflakeGenerator(1)

	user := testutil.SeedUser(t, pool, "saver")
	roomID := testutil.SeedRoom(t, pool, user, 0)
	testutil.SeedMembership(t, pool, roomID, user, "member")

	msgID := snowflake.Generate()
	_, err := pool.Exec(ctx,
		`INSERT INTO messages (id, room_id, author_id, content) VALUES ($1,$2,$3,$4)`,
		msgID, roomID, user, "worth keeping")
	require.NoError(t, err)

	snap, err := repo.LoadMessageForBookmark(ctx, user, msgID)
	require.NoError(t, err)
	_, _, err = repo.UpsertBookmark(ctx, user, msgID, snap, "my note", []string{"keep"})
	require.NoError(t, err)

	rows, err := repo.ListBookmarks(ctx, user, features.BookmarkFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.False(t, rows[0].SourceDeleted)
	require.Equal(t, "worth keeping", rows[0].SnapshotContent)

	// Hard-delete the source: bookmarks.message_id carries no FK, by design.
	_, err = pool.Exec(ctx, `DELETE FROM messages WHERE id = $1`, msgID)
	require.NoError(t, err)

	rows, err = repo.ListBookmarks(ctx, user, features.BookmarkFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, rows, 1, "the bookmark must outlive its source message")
	require.True(t, rows[0].SourceDeleted, "source_deleted must flip once the message is gone")
	require.Equal(t, "worth keeping", rows[0].SnapshotContent,
		"the snapshot must still render after the source is deleted")
}

// TestBookmarkSearchAndKeysetPaging covers the two request fields that were
// previously accepted and ignored.
func TestBookmarkSearchAndKeysetPaging(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "bookmarks", "messages", "guild_members", "channels", "guilds", "users")

	ctx := context.Background()
	repo := features.NewRepository(pool)
	snowflake := infra.NewSnowflakeGenerator(1)

	user := testutil.SeedUser(t, pool, "pager")
	roomID := testutil.SeedRoom(t, pool, user, 0)
	testutil.SeedMembership(t, pool, roomID, user, "member")

	save := func(content, note string, tags []string) {
		msgID := snowflake.Generate()
		_, err := pool.Exec(ctx,
			`INSERT INTO messages (id, room_id, author_id, content) VALUES ($1,$2,$3,$4)`,
			msgID, roomID, user, content)
		require.NoError(t, err)
		snap, err := repo.LoadMessageForBookmark(ctx, user, msgID)
		require.NoError(t, err)
		_, _, err = repo.UpsertBookmark(ctx, user, msgID, snap, note, tags)
		require.NoError(t, err)
	}

	t.Run("search matches snapshot content and note text", func(t *testing.T) {
		save("deployment runbook", "", nil)
		save("unrelated", "remember this pineapple", nil)
		save("nothing relevant here", "", nil)

		got, err := repo.ListBookmarks(ctx, user, features.BookmarkFilter{Query: "runbook", Limit: 50})
		require.NoError(t, err)
		require.Len(t, got, 1, "search must match the message snapshot")
		require.Equal(t, "deployment runbook", got[0].SnapshotContent)

		got, err = repo.ListBookmarks(ctx, user, features.BookmarkFilter{Query: "pineapple", Limit: 50})
		require.NoError(t, err)
		require.Len(t, got, 1, "search must also match the user's note")
		require.Equal(t, "remember this pineapple", got[0].Note)
	})

	t.Run("tag filter", func(t *testing.T) {
		save("tagged item", "", []string{"alpha"})
		got, err := repo.ListBookmarks(ctx, user, features.BookmarkFilter{Tags: []string{"alpha"}, Limit: 50})
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, "tagged item", got[0].SnapshotContent)
	})

	t.Run("keyset paging yields every row exactly once", func(t *testing.T) {
		testutil.Truncate(t, pool, "bookmarks")
		for i := 0; i < 25; i++ {
			save("paged message", "", nil)
		}

		seen := map[uuid.UUID]bool{}
		var cursorTS *time.Time
		var cursorID *uuid.UUID
		pages := 0

		for {
			const pageSize = 10
			rows, err := repo.ListBookmarks(ctx, user, features.BookmarkFilter{
				CursorTS: cursorTS, CursorID: cursorID, Limit: pageSize + 1,
			})
			require.NoError(t, err)

			hasMore := len(rows) > pageSize
			if hasMore {
				rows = rows[:pageSize]
			}
			for _, row := range rows {
				require.False(t, seen[row.ID], "keyset paging returned a duplicate row")
				seen[row.ID] = true
			}
			pages++
			require.LessOrEqual(t, pages, 10, "paging failed to terminate")

			if !hasMore {
				break
			}
			last := rows[len(rows)-1]
			ts, id := last.CreatedAt, last.ID
			cursorTS, cursorID = &ts, &id
		}

		require.Len(t, seen, 25, "every bookmark must be returned exactly once across pages")
	})
}
