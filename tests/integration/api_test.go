package integration_test

import (
	"context"
	"testing"
	"time"

	authv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/auth/v1"
	guildsv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/guilds/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/auth/jwt"
	"github.com/Alexander-D-Karpov/concord/internal/common/config"
	"github.com/Alexander-D-Karpov/concord/internal/common/logging"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/guilds"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/Alexander-D-Karpov/concord/tests/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func uniqueHandle(base string) string {
	return base + "_" + uuid.New().String()[:8]
}

func TestAuthAPI(t *testing.T) {
	database := testutil.GetDB(t)

	usersRepo := users.NewRepository(database.Pool)
	jwtManager := jwt.NewManager("test-secret", "test-voice-secret")
	authCfg := config.AuthConfig{
		JWTExpiration:     15 * time.Minute,
		RefreshExpiration: 7 * 24 * time.Hour,
	}

	service := auth.NewService(usersRepo, database.Pool, jwtManager, nil, nil, authCfg)
	handler := auth.NewHandler(service)
	ctx := context.Background()

	t.Run("Register", func(t *testing.T) {
		req := &authv1.RegisterRequest{
			Handle:      uniqueHandle("apitest"),
			Password:    "password123",
			DisplayName: "API Test User",
		}
		token, err := handler.Register(ctx, req)
		require.NoError(t, err)
		assert.NotEmpty(t, token.AccessToken)
		assert.NotEmpty(t, token.RefreshToken)
	})

	t.Run("Login", func(t *testing.T) {
		testHandle := uniqueHandle("apilogin")
		_, err := handler.Register(ctx, &authv1.RegisterRequest{
			Handle:      testHandle,
			Password:    "password123",
			DisplayName: "API Login User",
		})
		require.NoError(t, err)

		token, err := handler.LoginPassword(ctx, &authv1.LoginPasswordRequest{
			Handle:   testHandle,
			Password: "password123",
		})
		require.NoError(t, err)
		assert.NotEmpty(t, token.AccessToken)
	})
}

func TestGuildsAPI(t *testing.T) {
	database := testutil.GetDB(t)
	aside := testutil.GetAside(t)

	logger, _ := logging.Init("info", "json", "stdout", false, "")
	eventsHub := events.NewHub(logger, database.Pool, aside)

	usersRepo := users.NewRepository(database.Pool)
	guildsRepo := guilds.NewRepository(database.Pool)

	user := &users.User{
		ID:          uuid.New(),
		Handle:      uniqueHandle("guildapitest"),
		DisplayName: "Guild API Test",
	}
	require.NoError(t, usersRepo.Create(context.Background(), user))

	guildsService := guilds.NewService(guildsRepo, eventsHub, aside)
	handler := guilds.NewHandler(guildsService)

	ctx := interceptor.ContextWithAuth(context.Background(), user.ID.String(), user.Handle, nil)

	t.Run("CreateGuild", func(t *testing.T) {
		resp, err := handler.CreateGuild(ctx, &guildsv1.CreateGuildRequest{Name: "API Test Guild"})
		require.NoError(t, err)
		require.NotNil(t, resp.Guild)
		assert.NotEmpty(t, resp.Guild.Id)
		assert.Equal(t, "API Test Guild", resp.Guild.Name)
		assert.Equal(t, user.ID.String(), resp.Guild.OwnerId)
	})

	t.Run("ListMyGuilds", func(t *testing.T) {
		_, err := handler.CreateGuild(ctx, &guildsv1.CreateGuildRequest{Name: "List Test Guild"})
		require.NoError(t, err)

		resp, err := handler.ListMyGuilds(ctx, &guildsv1.ListMyGuildsRequest{})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(resp.Guilds), 1)
	})
}
