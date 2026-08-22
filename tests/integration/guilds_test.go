package integration_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/channels"
	"github.com/Alexander-D-Karpov/concord/internal/common/logging"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/Alexander-D-Karpov/concord/tests/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGuildCreationAndMembership exercises the membership lifecycle against a live
// database. Membership is guild-scoped now, but it is READ back through the
// channel_members view, which is the seam every membership query goes through.
func TestGuildCreationAndMembership(t *testing.T) {
	database := testutil.GetDB(t)
	aside := testutil.GetAside(t)

	logger, _ := logging.Init("info", "json", "stdout", false, "")
	eventsHub := events.NewHub(logger, database.Pool, aside)

	usersRepo := users.NewRepository(database.Pool)
	guildsRepo := guilds.NewRepository(database.Pool)
	channelsRepo := channels.NewRepository(database.Pool)
	ctx := context.Background()

	user := &users.User{
		ID:          uuid.New(),
		Handle:      uniqueHandle("guildtestuser"),
		DisplayName: "Guild Test User",
	}
	require.NoError(t, usersRepo.Create(ctx, user))

	guild := &guilds.Guild{Name: "Test Guild", OwnerID: user.ID}
	require.NoError(t, guildsRepo.Create(ctx, guild))
	assert.NotEqual(t, uuid.Nil, guild.ID)

	// Creating a guild makes the owner an admin member in the same transaction.
	owner, err := guildsRepo.GetMember(ctx, guild.ID, user.ID)
	require.NoError(t, err)
	assert.Equal(t, "admin", owner.Role)

	channel := &channels.Channel{GuildID: guild.ID, Name: "general", Type: channels.TypeText, CreatedBy: user.ID}
	require.NoError(t, channelsRepo.Create(ctx, channel))
	assert.NotEqual(t, uuid.Nil, channel.ID)

	if eventsHub != nil {
		eventsHub.NotifyRoomJoin(user.ID.String(), channel.ID.String())
	}

	// The view resolves guild membership down to each channel.
	isMember, err := channelsRepo.IsMember(ctx, channel.ID, user.ID)
	require.NoError(t, err)
	assert.True(t, isMember, "a guild member must be a member of the guild's channels")

	members, err := channelsRepo.ListMembers(ctx, channel.ID)
	require.NoError(t, err)
	assert.Len(t, members, 1)

	changed, err := guildsRepo.SetMemberRole(ctx, guild.ID, user.ID, "member")
	require.NoError(t, err)
	assert.True(t, changed)

	reloaded, err := guildsRepo.GetMember(ctx, guild.ID, user.ID)
	require.NoError(t, err)
	assert.Equal(t, "member", reloaded.Role)

	require.NoError(t, guildsRepo.RemoveMember(ctx, guild.ID, user.ID))
	if eventsHub != nil {
		eventsHub.NotifyRoomLeave(user.ID.String(), channel.ID.String())
	}

	_, err = guildsRepo.GetMember(ctx, guild.ID, user.ID)
	assert.Error(t, err)

	// Leaving the guild must also revoke channel access, since that is what the
	// view derives.
	isMember, err = channelsRepo.IsMember(ctx, channel.ID, user.ID)
	require.NoError(t, err)
	assert.False(t, isMember, "leaving a guild must revoke access to its channels")
}

// TestGuildsList checks a user's guild list, and that channels created under those
// guilds are reachable via ListForUser.
func TestGuildsList(t *testing.T) {
	database := testutil.GetDB(t)

	usersRepo := users.NewRepository(database.Pool)
	guildsRepo := guilds.NewRepository(database.Pool)
	channelsRepo := channels.NewRepository(database.Pool)
	ctx := context.Background()

	user := &users.User{
		ID:          uuid.New(),
		Handle:      uniqueHandle("listguildsuser"),
		DisplayName: "List Guilds User",
	}
	require.NoError(t, usersRepo.Create(ctx, user))

	for i := 0; i < 3; i++ {
		guild := &guilds.Guild{Name: fmt.Sprintf("Test Guild %d", i), OwnerID: user.ID}
		require.NoError(t, guildsRepo.Create(ctx, guild))

		channel := &channels.Channel{
			GuildID: guild.ID, Name: fmt.Sprintf("general-%d", i),
			Type: channels.TypeText, CreatedBy: user.ID,
		}
		require.NoError(t, channelsRepo.Create(ctx, channel))
	}

	userGuilds, err := guildsRepo.ListForUser(ctx, user.ID)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(userGuilds), 3)

	userChannels, err := channelsRepo.ListForUser(ctx, user.ID)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(userChannels), 3, "each guild's channels must be reachable")
}
