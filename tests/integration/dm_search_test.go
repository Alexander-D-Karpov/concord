package integration

import (
	"context"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/dm"
	"github.com/Alexander-D-Karpov/concord/internal/infra"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/stretchr/testify/require"
)

// TestDMSearchUsesFullText covers the migration-021 switch from a sequential
// `content ILIKE '%...%'` scan to the GIN-indexed search_vector column.
//
// The substring assertion is the load-bearing one: it is the user-visible
// behaviour change. ILIKE matched fragments inside words, plainto_tsquery matches
// whole lexemes, which is the semantics room search has always had.
func TestDMSearchUsesFullText(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "dm_messages", "dm_participants", "dm_channels", "users")

	ctx := context.Background()
	repo := dm.NewMessageRepository(pool, infra.NewSnowflakeGenerator(1), nil)

	alice := testutil.SeedUser(t, pool, "alice")
	bob := testutil.SeedUser(t, pool, "bob")
	channelID := testutil.SeedDMChannel(t, pool, alice, bob)

	mustCreate := func(content string) *dm.DMMessage {
		msg := &dm.DMMessage{ChannelID: channelID, AuthorID: alice, Content: content}
		require.NoError(t, repo.Create(ctx, msg))
		return msg
	}

	hello := mustCreate("hello world")
	mustCreate("unrelated chatter")
	deleted := mustCreate("hello from a deleted message")
	require.NoError(t, repo.SoftDelete(ctx, deleted.ID))

	t.Run("whole word matches", func(t *testing.T) {
		got, err := repo.Search(ctx, channelID, "hello", 50)
		require.NoError(t, err)
		require.Len(t, got, 1, "only the non-deleted 'hello' message should match")
		require.Equal(t, hello.ID, got[0].ID)
	})

	t.Run("substring no longer matches", func(t *testing.T) {
		got, err := repo.Search(ctx, channelID, "ell", 50)
		require.NoError(t, err)
		require.Empty(t, got, "lexeme matching must not match a fragment inside a word")
	})

	t.Run("soft-deleted messages are excluded", func(t *testing.T) {
		got, err := repo.Search(ctx, channelID, "deleted", 50)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	t.Run("non-matching term returns nothing", func(t *testing.T) {
		got, err := repo.Search(ctx, channelID, "absent", 50)
		require.NoError(t, err)
		require.Empty(t, got)
	})
}

// TestDMSearchVectorIsGenerated pins the schema contract migration 021 relies on:
// search_vector maintains itself, so no trigger or backfill can drift out of sync,
// and the GIN index the query plans against exists.
func TestDMSearchVectorIsGenerated(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()

	var generated string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT is_generated FROM information_schema.columns
		WHERE table_name = 'dm_messages' AND column_name = 'search_vector'`).Scan(&generated))
	require.Equal(t, "ALWAYS", generated, "search_vector must be a generated column")

	var indexCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_indexes
		WHERE tablename = 'dm_messages' AND indexname = 'idx_dm_messages_search_vector'`).Scan(&indexCount))
	require.Equal(t, 1, indexCount, "the GIN index backing DM search must exist")

	// The superseded expression index from 012 must be gone, so there is exactly
	// one full-text index on the table.
	var staleCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_indexes
		WHERE tablename = 'dm_messages' AND indexname = 'idx_dm_messages_fts'`).Scan(&staleCount))
	require.Zero(t, staleCount, "the 012 expression index is superseded and should be dropped")
}
