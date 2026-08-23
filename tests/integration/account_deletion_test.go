package integration

import (
	"context"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/auth"
	"github.com/Alexander-D-Karpov/concord/internal/auth/jwt"
	"github.com/Alexander-D-Karpov/concord/internal/common/config"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

const deletionTestPassword = "correct-horse"

// seedPasswordUser inserts a user with a real bcrypt hash, since DeleteAccount and
// LoginPassword both re-verify it.
func seedPasswordUser(t *testing.T, pool *pgxpool.Pool, handle string) uuid.UUID {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(deletionTestPassword), bcrypt.MinCost)
	require.NoError(t, err)

	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO users (handle, display_name, avatar_url, avatar_thumbnail_url, bio, password_hash)
		 VALUES ($1, $1, '', '', '', $2) RETURNING id`, handle, string(hash)).Scan(&id))
	return id
}

// newDeletionServices builds the users and auth services with no cache, so the
// tests exercise the database predicates rather than cache behaviour.
func newDeletionServices(t *testing.T, pool *pgxpool.Pool) (*users.Service, *auth.Service) {
	t.Helper()
	repo := users.NewRepository(pool)
	hub := events.NewHub(zap.NewNop(), pool, nil)
	usersSvc := users.NewService(repo, hub, users.NewPresenceManager(repo, hub), t.TempDir(), "http://local")
	authSvc := auth.NewService(repo, pool, jwt.NewManager("test-secret", "test-voice-secret"), nil, nil,
		config.AuthConfig{JWTExpiration: time.Minute, RefreshExpiration: time.Hour})
	return usersSvc, authSvc
}

// backdatePurgeAfter drags a pending deletion's deadline into the past, which is
// how a 14-day grace period is made testable without waiting.
func backdatePurgeAfter(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`UPDATE users SET purge_after = NOW() - INTERVAL '1 minute' WHERE id = $1`, id)
	require.NoError(t, err)
}

// TestAccountDeletionIsReversibleInsideTheWindow covers the whole point of the
// grace period: deleted_at is stamped immediately (so the account vanishes from
// every read), but a successful login before purge_after brings it back.
func TestAccountDeletionIsReversibleInsideTheWindow(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "refresh_tokens", "users")

	id := seedPasswordUser(t, pool, "vanishing-user")
	usersSvc, authSvc := newDeletionServices(t, pool)
	ctx := authed(id)

	purgeAfter, err := usersSvc.DeleteAccount(ctx, deletionTestPassword)
	require.NoError(t, err)
	require.True(t, purgeAfter.After(time.Now().Add(13*24*time.Hour)),
		"the grace period should be about 14 days")

	t.Run("the account is invisible to every read path", func(t *testing.T) {
		_, err := usersSvc.GetUser(context.Background(), id.String())
		require.Error(t, err)
		_, err = usersSvc.GetUserByHandle(context.Background(), "vanishing-user")
		require.Error(t, err)
		found, _, err := usersSvc.SearchUsers(context.Background(), "vanishing", 10, nil)
		require.NoError(t, err)
		require.Empty(t, found)
	})

	t.Run("the handle stays reserved", func(t *testing.T) {
		_, err := authSvc.Register(context.Background(), "vanishing-user", "another-pass", "Impostor")
		require.Error(t, err, "registration must not hand out a handle inside its grace period")
	})

	t.Run("a wrong password does not cancel the deletion", func(t *testing.T) {
		_, err := authSvc.LoginPassword(context.Background(), "vanishing-user", "wrong")
		require.Error(t, err)

		var deletedAt *time.Time
		require.NoError(t, pool.QueryRow(context.Background(),
			`SELECT deleted_at FROM users WHERE id = $1`, id).Scan(&deletedAt))
		require.NotNil(t, deletedAt, "deletion must still be pending")
	})

	t.Run("logging in cancels the deletion", func(t *testing.T) {
		tokens, err := authSvc.LoginPassword(context.Background(), "vanishing-user", deletionTestPassword)
		require.NoError(t, err)
		require.NotEmpty(t, tokens.AccessToken)

		var deletedAt, purge *time.Time
		require.NoError(t, pool.QueryRow(context.Background(),
			`SELECT deleted_at, purge_after FROM users WHERE id = $1`, id).Scan(&deletedAt, &purge))
		require.Nil(t, deletedAt)
		require.Nil(t, purge)

		// And the account is readable again.
		u, err := usersSvc.GetUser(context.Background(), id.String())
		require.NoError(t, err)
		require.Equal(t, "vanishing-user", u.Handle)
	})
}

// TestAccountDeletionIsIrreversibleAfterThePurger locks the other half: once the
// deadline passes, the purger anonymises the row and no login can bring it back.
func TestAccountDeletionIsIrreversibleAfterThePurger(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "audit_log", "user_avatars", "push_devices", "refresh_tokens", "users")

	id := seedPasswordUser(t, pool, "doomed-user")
	usersSvc, authSvc := newDeletionServices(t, pool)

	_, err := usersSvc.DeleteAccount(authed(id), deletionTestPassword)
	require.NoError(t, err)

	t.Run("the purger ignores an account still inside its grace period", func(t *testing.T) {
		n, err := users.NewPurger(pool, zap.NewNop(), "", "").PurgeOnce(context.Background())
		require.NoError(t, err)
		require.Zero(t, n)
	})

	backdatePurgeAfter(t, pool, id)

	purger := users.NewPurger(pool, zap.NewNop(), "", "")
	n, err := purger.PurgeOnce(context.Background())
	require.NoError(t, err)
	require.Equal(t, int64(1), n)

	t.Run("identifying columns are gone", func(t *testing.T) {
		var handle, displayName string
		var passwordHash, oauthProvider *string
		var purge *time.Time
		require.NoError(t, pool.QueryRow(context.Background(),
			`SELECT handle, display_name, password_hash, oauth_provider, purge_after
			 FROM users WHERE id = $1`, id,
		).Scan(&handle, &displayName, &passwordHash, &oauthProvider, &purge))

		require.Regexp(t, `^deleted_[0-9a-f]{32}$`, handle)
		require.Equal(t, "Deleted User", displayName)
		require.Nil(t, passwordHash)
		require.Nil(t, oauthProvider)
		require.Nil(t, purge, "clearing purge_after is what makes concurrent purgers safe")
	})

	t.Run("login after the purge fails", func(t *testing.T) {
		_, err := authSvc.LoginPassword(context.Background(), "doomed-user", deletionTestPassword)
		require.Error(t, err)
	})

	t.Run("the freed handle can be registered again", func(t *testing.T) {
		_, err := authSvc.Register(context.Background(), "doomed-user", "brand-new-pass", "Newcomer")
		require.NoError(t, err)
	})

	t.Run("a second run purges nothing", func(t *testing.T) {
		n, err := purger.PurgeOnce(context.Background())
		require.NoError(t, err)
		require.Zero(t, n)
	})
}

// TestPurgerScrubsAuditPII checks the claim that survives the loudest: audit_log
// rows deliberately outlive the account (a moderator still needs to know a ban was
// issued), but ip_address and user_agent are personal data and must not.
func TestPurgerScrubsAuditPII(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "audit_log", "refresh_tokens", "users")

	id := seedPasswordUser(t, pool, "audited-user")
	usersSvc, _ := newDeletionServices(t, pool)

	_, err := pool.Exec(context.Background(),
		`INSERT INTO audit_log (id, room_id, actor_id, action, ip_address, user_agent)
		 VALUES ($1, $2, $3, 'guild.ban', '203.0.113.9', 'Concord/1.0')`,
		uuid.New(), uuid.NewString(), id.String())
	require.NoError(t, err)

	_, err = usersSvc.DeleteAccount(authed(id), deletionTestPassword)
	require.NoError(t, err)
	backdatePurgeAfter(t, pool, id)

	_, err = users.NewPurger(pool, zap.NewNop(), "", "").PurgeOnce(context.Background())
	require.NoError(t, err)

	var action string
	var ip, ua *string
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT action, ip_address, user_agent FROM audit_log WHERE actor_id = $1`, id.String(),
	).Scan(&action, &ip, &ua))

	require.Equal(t, "guild.ban", action, "the action itself must survive the purge")
	require.Nil(t, ip)
	require.Nil(t, ua)
}
