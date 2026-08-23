package unfurl

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// ogPage serves a page with OpenGraph tags and reports how many times it was hit,
// which is how the caching assertions tell a cache hit from a second fetch.
func ogPage(t *testing.T, hits *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<html><head>
			<meta property="og:title" content="Example Title">
			<meta property="og:description" content="Example Description">
			<meta property="og:image" content="https://cdn.example.com/img.png">
			<meta property="og:site_name" content="Example Site">
		</head><body>hi</body></html>`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newTestUnfurler builds an Unfurler that may reach loopback, with no hub (the
// broadcast path needs a real message row and a subscriber; the storage path is
// what these tests are about) and no Redis (so the rate limit is a no-op).
func newTestUnfurler(t *testing.T, pool *pgxpool.Pool, workers, queue int) *Unfurler {
	t.Helper()
	return NewUnfurler(newTestService(), NewRepository(pool), nil, nil, zap.NewNop(), workers, queue)
}

// waitFor polls cond until it holds or the deadline passes. The pipeline is
// asynchronous by design, so a test either polls or races.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for condition")
}

func countPreviews(t *testing.T, pool *pgxpool.Pool, messageID int64) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM message_link_previews WHERE message_id = $1`, messageID).Scan(&n); err != nil {
		t.Fatalf("count previews: %v", err)
	}
	return n
}

func TestUnfurlerFetchesAndStoresAsynchronously(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "message_link_previews", "link_preview_cache")

	hits := 0
	srv := ogPage(t, &hits)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	u := newTestUnfurler(t, pool, 2, 8)
	u.Start(ctx)

	const messageID = int64(1001)
	u.Enqueue(Job{MessageID: messageID, Scope: ScopeRoom, ScopeID: uuid.New(), URLs: []string{srv.URL + "/a"}})

	waitFor(t, 5*time.Second, func() bool { return countPreviews(t, pool, messageID) == 1 })

	repo := NewRepository(pool)
	byMessage, err := repo.ListForMessages(context.Background(), ScopeRoom, []int64{messageID})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	rows := byMessage[messageID]
	if len(rows) != 1 {
		t.Fatalf("want 1 preview, got %d", len(rows))
	}
	if rows[0].Title != "Example Title" {
		t.Fatalf("title = %q, want %q", rows[0].Title, "Example Title")
	}
	if rows[0].Description != "Example Description" {
		t.Fatalf("description = %q", rows[0].Description)
	}
	if rows[0].SiteName != "Example Site" {
		t.Fatalf("site name = %q", rows[0].SiteName)
	}
	if rows[0].Status != StatusOK {
		t.Fatalf("status = %q", rows[0].Status)
	}
}

// TestEnqueueNeverBlocks is the core guarantee of the whole design: SendMessage's
// only interaction with this package is Enqueue, so if Enqueue can block, sending
// a message can block on a stranger's web server.
//
// The server here sleeps far longer than the assertion window and there is one
// worker, so every job after the first is either queued or dropped -- and neither
// outcome may cost the caller any time.
func TestEnqueueNeverBlocks(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(3 * time.Second)
	}))
	defer slow.Close()

	pool := testutil.Pool(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	u := newTestUnfurler(t, pool, 1, 2)
	u.Start(ctx)

	start := time.Now()
	for i := 0; i < 50; i++ {
		u.Enqueue(Job{
			MessageID: int64(2000 + i),
			Scope:     ScopeRoom,
			ScopeID:   uuid.New(),
			URLs:      []string{fmt.Sprintf("%s/%d", slow.URL, i)},
		})
	}
	elapsed := time.Since(start)

	if elapsed > 250*time.Millisecond {
		t.Fatalf("50 Enqueue calls took %s; Enqueue must not wait on a worker", elapsed)
	}
	if u.Dropped() == 0 {
		t.Fatal("expected the bounded queue to drop jobs rather than grow")
	}
}

// TestFailedFetchIsNegativelyCachedAndNotAttached proves a dead link neither shows
// up as an empty preview nor gets refetched by the next message that mentions it.
func TestFailedFetchIsNegativelyCachedAndNotAttached(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "message_link_previews", "link_preview_cache")

	hits := 0
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer dead.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	u := newTestUnfurler(t, pool, 1, 8)
	u.Start(ctx)

	repo := NewRepository(pool)
	_, hash, err := NormalizeURL(dead.URL + "/gone")
	if err != nil {
		t.Fatal(err)
	}

	u.Enqueue(Job{MessageID: 3001, Scope: ScopeRoom, ScopeID: uuid.New(), URLs: []string{dead.URL + "/gone"}})

	waitFor(t, 5*time.Second, func() bool {
		row, err := repo.GetCached(context.Background(), hash)
		return err == nil && row.Status == StatusFailed
	})

	if got := countPreviews(t, pool, 3001); got != 0 {
		t.Fatalf("a failed fetch must not attach a preview, got %d rows", got)
	}

	// A second message with the same URL is served from the negative cache.
	u.Enqueue(Job{MessageID: 3002, Scope: ScopeRoom, ScopeID: uuid.New(), URLs: []string{dead.URL + "/gone"}})
	time.Sleep(300 * time.Millisecond)
	if hits != 1 {
		t.Fatalf("dead link was fetched %d times; the negative cache is not being used", hits)
	}
}

// TestSuppressedPreviewStaysSuppressed covers the read filter and, crucially, the
// re-attach path: a worker retried after suppression must not resurrect the
// preview.
func TestSuppressedPreviewStaysSuppressed(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "message_link_previews", "link_preview_cache")
	ctx := context.Background()

	repo := NewRepository(pool)
	_, hash, err := NormalizeURL("https://example.com/suppressed")
	if err != nil {
		t.Fatal(err)
	}

	if err := repo.UpsertCache(ctx, CacheRow{
		URLHash: hash, URL: "https://example.com/suppressed", Title: "Suppress me",
		Status: StatusOK, ExpiresAt: time.Now().Add(CacheTTL),
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	const messageID = int64(4001)
	if err := repo.AttachToMessage(ctx, messageID, ScopeRoom, []string{hash}); err != nil {
		t.Fatalf("attach: %v", err)
	}

	byMessage, err := repo.ListForMessages(ctx, ScopeRoom, []int64{messageID})
	if err != nil {
		t.Fatal(err)
	}
	if len(byMessage[messageID]) != 1 {
		t.Fatalf("setup: want 1 preview, got %d", len(byMessage[messageID]))
	}

	if _, err := pool.Exec(ctx,
		`UPDATE message_link_previews SET suppressed = true WHERE message_id = $1 AND url_hash = $2`,
		messageID, hash); err != nil {
		t.Fatalf("suppress: %v", err)
	}

	byMessage, err = repo.ListForMessages(ctx, ScopeRoom, []int64{messageID})
	if err != nil {
		t.Fatal(err)
	}
	if len(byMessage[messageID]) != 0 {
		t.Fatalf("suppressed preview is still returned: %+v", byMessage[messageID])
	}

	// Re-attaching (a retried job, an idempotent replay) must not clear the flag.
	if err := repo.AttachToMessage(ctx, messageID, ScopeRoom, []string{hash}); err != nil {
		t.Fatalf("re-attach: %v", err)
	}
	byMessage, err = repo.ListForMessages(ctx, ScopeRoom, []int64{messageID})
	if err != nil {
		t.Fatal(err)
	}
	if len(byMessage[messageID]) != 0 {
		t.Fatal("re-attaching un-suppressed a suppressed preview")
	}
}

// TestScopeSeparatesIdenticalMessageIDs pins why the scope column exists: room and
// DM snowflakes are separate id spaces and can collide.
func TestScopeSeparatesIdenticalMessageIDs(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "message_link_previews", "link_preview_cache")
	ctx := context.Background()

	repo := NewRepository(pool)
	_, hash, err := NormalizeURL("https://example.com/scoped")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertCache(ctx, CacheRow{
		URLHash: hash, URL: "https://example.com/scoped", Title: "Scoped",
		Status: StatusOK, ExpiresAt: time.Now().Add(CacheTTL),
	}); err != nil {
		t.Fatal(err)
	}

	const id = int64(5001)
	if err := repo.AttachToMessage(ctx, id, ScopeDM, []string{hash}); err != nil {
		t.Fatal(err)
	}

	roomSide, err := repo.ListForMessages(ctx, ScopeRoom, []int64{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(roomSide[id]) != 0 {
		t.Fatal("a DM preview leaked into the room scope")
	}

	dmSide, err := repo.ListForMessages(ctx, ScopeDM, []int64{id})
	if err != nil {
		t.Fatal(err)
	}
	if len(dmSide[id]) != 1 {
		t.Fatalf("want the DM preview, got %d", len(dmSide[id]))
	}
}

// TestDeleteForMessageClearsOneScope backs the edit path, which drops previews
// before re-extracting.
func TestDeleteForMessageClearsOneScope(t *testing.T) {
	pool := testutil.Pool(t)
	testutil.Truncate(t, pool, "message_link_previews", "link_preview_cache")
	ctx := context.Background()

	repo := NewRepository(pool)
	_, hash, err := NormalizeURL("https://example.com/edited")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertCache(ctx, CacheRow{
		URLHash: hash, URL: "https://example.com/edited", Title: "Edited",
		Status: StatusOK, ExpiresAt: time.Now().Add(CacheTTL),
	}); err != nil {
		t.Fatal(err)
	}

	const id = int64(6001)
	if err := repo.AttachToMessage(ctx, id, ScopeRoom, []string{hash}); err != nil {
		t.Fatal(err)
	}
	if err := repo.DeleteForMessage(ctx, id, ScopeRoom); err != nil {
		t.Fatal(err)
	}
	if got := countPreviews(t, pool, id); got != 0 {
		t.Fatalf("want 0 rows after delete, got %d", got)
	}
}
