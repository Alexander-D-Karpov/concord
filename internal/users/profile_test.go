package users

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// seedProfileUser inserts a user whose nullable text columns are empty strings
// rather than NULL.
//
// testutil.SeedUser leaves avatar_url NULL (migration 001 declares it plain TEXT
// with no default) and this package scans that column into a non-pointer string,
// so every read of such a row fails on the scan. A test asserting only "an error
// came back" could not tell that apart from the check it meant to make.
func seedProfileUser(t *testing.T, pool *pgxpool.Pool, handle string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(),
		`INSERT INTO users (handle, display_name, avatar_url, avatar_thumbnail_url, bio)
		 VALUES ($1, $1, '', '', '') RETURNING id`, handle).Scan(&id))
	return id
}

// newProfileService builds a users Service against the isolated test database
// with a real presence manager and a real (client-less) hub, and no cache: the
// repository cache would serve stale profile rows across the write/read pairs
// these tests make, which is a property worth testing separately rather than a
// property to test everything else through.
func newProfileService(t *testing.T) (*Service, *PresenceManager, *pgxpool.Pool) {
	t.Helper()
	pool := testutil.Pool(t)
	repo := NewRepository(pool)
	hub := events.NewHub(zap.NewNop(), pool, nil)
	pm := NewPresenceManager(repo, hub)
	return NewService(repo, hub, pm, t.TempDir(), "http://files.test"), pm, pool
}

// asUser returns a context authenticated as the given user, matching what the
// auth interceptor installs in production.
func asUser(id uuid.UUID) context.Context {
	return interceptor.ContextWithAuth(context.Background(), id.String(), "u-"+id.String()[:8], nil)
}

// befriend writes the raw friendship edge, respecting the user_id1 < user_id2
// ordering the table's CHECK constraint enforces.
func befriend(t *testing.T, pool *pgxpool.Pool, a, b uuid.UUID) {
	t.Helper()
	first, second := a, b
	if first.String() > second.String() {
		first, second = second, first
	}
	_, err := pool.Exec(context.Background(),
		`INSERT INTO friendships (user_id1, user_id2) VALUES ($1, $2) ON CONFLICT DO NOTHING`, first, second)
	require.NoError(t, err)
}

// TestBirthdayWithoutYearRoundTrips is the central birthday case: a user shares
// the day they celebrate without disclosing their age, and that has to survive a
// write and a read as "no year" rather than as some year.
func TestBirthdayWithoutYearRoundTrips(t *testing.T) {
	svc, _, pool := newProfileService(t)
	alice := seedProfileUser(t, pool, "bday-alice")
	ctx := asUser(alice)

	visibility := BirthdayPublic
	_, err := svc.UpdateUserProfile(ctx, ProfileUpdate{
		Birthday:           &Birthday{Month: 2, Day: 29},
		BirthdayVisibility: &visibility,
	})
	require.NoError(t, err)

	profile, err := svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.NotNil(t, profile.Birthday)
	require.Equal(t, 2, profile.Birthday.Month)
	require.Equal(t, 29, profile.Birthday.Day, "29 February must be storable")
	require.Zero(t, profile.Birthday.Year, "a withheld year must not come back as a sentinel")
	require.False(t, profile.Birthday.HasYear())

	// The column itself must be NULL, not zero: a 0 would satisfy the assertion
	// above while still being a value somebody could later compute an age from.
	var year *int16
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT birthday_year FROM users WHERE id = $1`, alice).Scan(&year))
	require.Nil(t, year)

	// Adding a year later must work, and removing it again must go back to NULL
	// rather than sticking.
	_, err = svc.UpdateUserProfile(ctx, ProfileUpdate{Birthday: &Birthday{Month: 2, Day: 29, Year: 1996}})
	require.NoError(t, err)
	profile, err = svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Equal(t, 1996, profile.Birthday.Year)

	_, err = svc.UpdateUserProfile(ctx, ProfileUpdate{Birthday: &Birthday{Month: 2, Day: 29}})
	require.NoError(t, err)
	profile, err = svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Zero(t, profile.Birthday.Year, "re-submitting without a year must withdraw the year")
}

// TestBirthdayRejectsImpossibleDates checks the service-level validation mirrors
// the column constraint, so a bad value is a 400 and not a 500.
func TestBirthdayRejectsImpossibleDates(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "bday-bad"))

	for _, b := range []Birthday{
		{Month: 2, Day: 30},
		{Month: 13, Day: 1},
		{Month: 4, Day: 31},
		{Month: 1, Day: 0},
		{Month: 1, Day: 1, Year: 1800},
	} {
		_, err := svc.UpdateUserProfile(ctx, ProfileUpdate{Birthday: &b})
		require.Error(t, err, "%+v must be rejected", b)
		require.True(t, errors.IsBadRequest(err), "%+v must be a 400, got %v", b, err)
	}
}

// TestBirthdayVisibility covers each level from the viewpoint of a stranger, a
// friend and the owner. A hidden birthday must be absent rather than blanked, so
// a viewer cannot tell "not set" from "not for you".
func TestBirthdayVisibility(t *testing.T) {
	svc, _, pool := newProfileService(t)
	owner := seedProfileUser(t, pool, "vis-owner")
	friend := seedProfileUser(t, pool, "vis-friend")
	stranger := seedProfileUser(t, pool, "vis-stranger")
	befriend(t, pool, owner, friend)

	set := func(level string) {
		t.Helper()
		_, err := svc.UpdateUserProfile(asUser(owner), ProfileUpdate{
			Birthday:           &Birthday{Month: 7, Day: 14, Year: 1990},
			BirthdayVisibility: &level,
		})
		require.NoError(t, err)
	}
	birthdayFor := func(viewer uuid.UUID) *Birthday {
		t.Helper()
		p, err := svc.GetProfile(asUser(viewer), owner.String())
		require.NoError(t, err)
		return p.Birthday
	}

	set(BirthdayPrivate)
	require.Nil(t, birthdayFor(stranger))
	require.Nil(t, birthdayFor(friend), "private means private, friendship does not override it")
	require.NotNil(t, birthdayFor(owner))

	set(BirthdayFriends)
	require.Nil(t, birthdayFor(stranger))
	require.NotNil(t, birthdayFor(friend))

	set(BirthdayPublic)
	require.NotNil(t, birthdayFor(stranger))

	// The visibility setting is itself self-only: it says something about the
	// owner's intent that a viewer has no business reading.
	p, err := svc.GetProfile(asUser(stranger), owner.String())
	require.NoError(t, err)
	require.Empty(t, p.BirthdayVisibility)
	require.False(t, p.Self)

	// An unknown level must fail closed rather than defaulting to visible.
	weird := "everyone-lol"
	_, err = svc.UpdateUserProfile(asUser(owner), ProfileUpdate{BirthdayVisibility: &weird})
	require.NoError(t, err)
	require.Nil(t, birthdayFor(stranger), "an unrecognised visibility must hide, not reveal")
}

// TestConnectionVisibilityIsHonoured checks that a hidden connection is dropped
// from other users' views entirely while remaining visible to its owner.
func TestConnectionVisibilityIsHonoured(t *testing.T) {
	svc, _, pool := newProfileService(t)
	owner := seedProfileUser(t, pool, "conn-owner")
	viewer := seedProfileUser(t, pool, "conn-viewer")
	ownerCtx := asUser(owner)

	shown, err := svc.AddConnection(ownerCtx, &Connection{
		Provider: "github", ExternalID: "1234", DisplayName: "octocat",
		ProfileURL: "https://github.com/octocat", Visible: true,
	})
	require.NoError(t, err)
	require.False(t, shown.Verified, "a self-asserted connection must not claim verification")

	hidden, err := svc.AddConnection(ownerCtx, &Connection{
		Provider: "spotify", ExternalID: "abcd", DisplayName: "private tunes", Visible: false,
	})
	require.NoError(t, err)

	ownerView, err := svc.ListConnections(ownerCtx, "")
	require.NoError(t, err)
	require.Len(t, ownerView, 2)

	viewerView, err := svc.ListConnections(asUser(viewer), owner.String())
	require.NoError(t, err)
	require.Len(t, viewerView, 1)
	require.Equal(t, "github", viewerView[0].Provider)

	// ...and the same filter must hold on the profile surface, which is a second
	// read path onto the same rows.
	profile, err := svc.GetProfile(asUser(viewer), owner.String())
	require.NoError(t, err)
	require.Len(t, profile.Connections, 1)
	require.Equal(t, "github", profile.Connections[0].Provider)

	// Flipping the flag must take effect on the next read.
	visible := true
	_, err = svc.UpdateConnection(ownerCtx, hidden.ID.String(), &visible, nil, nil)
	require.NoError(t, err)
	viewerView, err = svc.ListConnections(asUser(viewer), owner.String())
	require.NoError(t, err)
	require.Len(t, viewerView, 2)

	// A stranger must not be able to edit or delete somebody else's connection,
	// and must not learn that it exists.
	_, err = svc.UpdateConnection(asUser(viewer), hidden.ID.String(), &visible, nil, nil)
	require.True(t, errors.IsNotFound(err), "expected NotFound, got %v", err)
	require.True(t, errors.IsNotFound(svc.DeleteConnection(asUser(viewer), hidden.ID.String())))
}

// TestConnectionRejectsUnsafeProfileURL guards the stored-XSS case: a profile URL
// is rendered as a link by every client, so a javascript: scheme accepted here is
// delivered by the server to everyone who views the profile.
func TestConnectionRejectsUnsafeProfileURL(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "conn-xss"))

	_, err := svc.AddConnection(ctx, &Connection{
		Provider: "github", ExternalID: "1", ProfileURL: "javascript:alert(1)",
	})
	require.True(t, errors.IsBadRequest(err), "expected BadRequest, got %v", err)

	_, err = svc.AddConnection(ctx, &Connection{
		Provider: "Git Hub", ExternalID: "1",
	})
	require.True(t, errors.IsBadRequest(err), "provider must be a lowercase identifier, got %v", err)
}

// TestConnectionRelinkIsIdempotent checks that re-submitting a pair the user has
// already linked updates it rather than erroring, which is what a client retrying
// a failed OAuth round trip does.
func TestConnectionRelinkIsIdempotent(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "conn-relink"))

	first, err := svc.AddConnection(ctx, &Connection{
		Provider: "steam", ExternalID: "76561", DisplayName: "old", Visible: true,
	})
	require.NoError(t, err)

	second, err := svc.AddConnection(ctx, &Connection{
		Provider: "steam", ExternalID: "76561", DisplayName: "new", Visible: false,
	})
	require.NoError(t, err)
	require.Equal(t, first.ID, second.ID)
	require.Equal(t, "new", second.DisplayName)
	require.False(t, second.Visible)

	all, err := svc.ListConnections(ctx, "")
	require.NoError(t, err)
	require.Len(t, all, 1)
}

// TestCustomStatusExpiry covers the lazy-expiry decision: nothing sweeps expired
// rows, so an expired status must stop being returned on the read path itself.
func TestCustomStatusExpiry(t *testing.T) {
	svc, _, pool := newProfileService(t)
	alice := seedProfileUser(t, pool, "cs-alice")
	ctx := asUser(alice)

	future := time.Now().Add(time.Hour)
	stored, err := svc.SetCustomStatus(ctx, "shipping it", "🚀", &future)
	require.NoError(t, err)
	require.Equal(t, "shipping it", stored.Text)

	profile, err := svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.NotNil(t, profile.CustomStatus)
	require.Equal(t, "🚀", profile.CustomStatus.Emoji)

	// Rewind the expiry past now. Written through the repository rather than the
	// service because the service (correctly) refuses to set a past expiry, and
	// what is under test is the read path, not the write validation.
	past := time.Now().Add(-time.Minute)
	require.NoError(t, svc.repo.SetCustomStatus(context.Background(), alice, "shipping it", "🚀", &past))

	profile, err = svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Nil(t, profile.CustomStatus, "an expired custom status must not be returned")

	// The row is deliberately left behind; that is the whole point of expiring on
	// read, and a future change that starts sweeping should have to update this.
	var text string
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT custom_status_text FROM users WHERE id = $1`, alice).Scan(&text))
	require.Equal(t, "shipping it", text)

	// A status with no expiry persists.
	_, err = svc.SetCustomStatus(ctx, "always here", "", nil)
	require.NoError(t, err)
	profile, err = svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.NotNil(t, profile.CustomStatus)
	require.Nil(t, profile.CustomStatus.ExpiresAt)

	require.NoError(t, svc.ClearCustomStatus(ctx))
	profile, err = svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Nil(t, profile.CustomStatus)
}

// TestCustomStatusRejectsBadExpiry checks the write-side validation that keeps a
// nonsense timestamp out of the column.
func TestCustomStatusRejectsBadExpiry(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "cs-bad"))

	past := time.Now().Add(-time.Second)
	_, err := svc.SetCustomStatus(ctx, "nope", "", &past)
	require.True(t, errors.IsBadRequest(err), "expected BadRequest, got %v", err)

	tooFar := time.Now().Add(MaxCustomStatusTTL + time.Hour)
	_, err = svc.SetCustomStatus(ctx, "nope", "", &tooFar)
	require.True(t, errors.IsBadRequest(err), "expected BadRequest, got %v", err)

	_, err = svc.SetCustomStatus(ctx, "", "", nil)
	require.True(t, errors.IsBadRequest(err), "an empty status must be cleared, not set")
}

// TestProfileFieldsRoundTrip covers the plain profile additions and, in
// particular, that a present-but-empty patch field clears a value -- the reason
// UpdateUserProfile uses field presence instead of the older RPC's "empty means
// unchanged".
func TestProfileFieldsRoundTrip(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "fields-alice"))

	pronouns, bio := "they/them", "writes migrations"
	_, err := svc.UpdateUserProfile(ctx, ProfileUpdate{Pronouns: &pronouns, Bio: &bio})
	require.NoError(t, err)

	profile, err := svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Equal(t, "they/them", profile.User.Pronouns)
	require.Equal(t, "writes migrations", profile.User.Bio)

	empty := ""
	_, err = svc.UpdateUserProfile(ctx, ProfileUpdate{Pronouns: &empty})
	require.NoError(t, err)
	profile, err = svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Empty(t, profile.User.Pronouns, "a present-but-empty field must clear the value")
	require.Equal(t, "writes migrations", profile.User.Bio, "an absent field must be left alone")

	_, err = svc.UpdateUserProfile(ctx, ProfileUpdate{DisplayName: &empty})
	require.True(t, errors.IsBadRequest(err), "a display name is the one field that cannot be emptied")
}

// TestClearBirthdayWins checks the documented precedence for a contradictory
// request: erasing is the reading that cannot surprise a user by publishing a
// date they meant to remove.
func TestClearBirthdayWins(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "bday-clear"))

	_, err := svc.UpdateUserProfile(ctx, ProfileUpdate{Birthday: &Birthday{Month: 5, Day: 5}})
	require.NoError(t, err)

	_, err = svc.UpdateUserProfile(ctx, ProfileUpdate{
		Birthday:      &Birthday{Month: 6, Day: 6},
		ClearBirthday: true,
	})
	require.NoError(t, err)

	profile, err := svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Nil(t, profile.Birthday)
}

// TestBannerUploadReplacesAndUnlinks checks the banner lifecycle, including that
// replacing one leaves no file behind and produces a new URL (a stable URL would
// be served stale by every cache the old image reached).
func TestBannerUploadReplacesAndUnlinks(t *testing.T) {
	svc, _, pool := newProfileService(t)
	ctx := asUser(seedProfileUser(t, pool, "banner-alice"))

	first, err := svc.UploadBanner(ctx, testJPEG(t), "a.jpg")
	require.NoError(t, err)
	require.Contains(t, first, "/banners/")
	requireStoredFile(t, svc, first, true)

	second, err := svc.UploadBanner(ctx, testJPEG(t), "b.jpg")
	require.NoError(t, err)
	require.NotEqual(t, first, second, "a replaced banner must get a fresh URL")
	requireStoredFile(t, svc, first, false)
	requireStoredFile(t, svc, second, true)

	profile, err := svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Equal(t, second, profile.User.BannerURL)

	require.NoError(t, svc.DeleteBanner(ctx))
	requireStoredFile(t, svc, second, false)
	profile, err = svc.GetProfile(ctx, "")
	require.NoError(t, err)
	require.Empty(t, profile.User.BannerURL)

	_, err = svc.UploadBanner(ctx, []byte("not an image"), "x.jpg")
	require.True(t, errors.IsBadRequest(err), "expected BadRequest, got %v", err)
}

// testJPEG returns a small valid JPEG, which the upload path needs because it
// sniffs the magic bytes and then actually decodes the image.
func testJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 32, 16))
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, img, nil))
	return buf.Bytes()
}

// requireStoredFile asserts whether the blob behind a public media URL exists on
// disk, resolving the URL back through the configured storage base.
func requireStoredFile(t *testing.T, svc *Service, publicURL string, wantExists bool) {
	t.Helper()
	rel, ok := relativeStoragePath(svc.storageURL, publicURL)
	require.True(t, ok, "url %q should sit under the storage base", publicURL)
	_, err := os.Stat(filepath.Join(svc.storagePath, rel))
	if wantExists {
		require.NoError(t, err, "expected %q to exist", publicURL)
		return
	}
	require.True(t, os.IsNotExist(err), "expected %q to be gone, got %v", publicURL, err)
}
