package unfurl

import (
	stderrors "errors"
	"time"

	"context"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Scope names which message table a message_link_previews row belongs to.
//
// message_link_previews.message_id is polymorphic -- it is either messages.id or
// dm_messages.id -- so it carries no foreign key and the scope column is what
// keeps the two id spaces apart.
const (
	// ScopeRoom marks a preview attached to a channel (room) message.
	ScopeRoom = "room"
	// ScopeDM marks a preview attached to a direct-message message.
	ScopeDM = "dm"
)

const (
	// StatusOK marks a cache row holding a successfully fetched preview.
	StatusOK = "ok"
	// StatusFailed marks a negative cache entry: the URL was fetched and the fetch
	// failed. It is stored rather than discarded so a dead link mentioned in a
	// hundred messages costs one request, not a hundred.
	StatusFailed = "failed"
)

// CacheTTL is how long a successfully fetched preview stays fresh.
const CacheTTL = 24 * time.Hour

// FailureTTL is how long a failed fetch is remembered.
//
// It is far shorter than CacheTTL on purpose: a failure is usually transient
// (a timeout, a 502) and caching it for a day would make one bad minute look like
// a permanently broken link.
const FailureTTL = 15 * time.Minute

// CacheRow is one row of link_preview_cache: the metadata extracted from a URL,
// keyed by the SHA-256 of its normalized form. A row with Status StatusFailed
// carries Error and no metadata.
type CacheRow struct {
	URLHash     string
	URL         string
	Title       string
	Description string
	ImageURL    string
	SiteName    string
	FaviconURL  string
	VideoURL    string
	Status      string
	Error       string
	FetchedAt   time.Time
	ExpiresAt   time.Time
}

// Fresh reports whether the row may be served without refetching.
func (r CacheRow) Fresh(now time.Time) bool { return now.Before(r.ExpiresAt) }

// MessageEnvelope is the minimum of a message row needed to broadcast a
// MessageEdited event for it.
//
// It exists so this package can announce that previews landed without importing
// the chat or dm packages, which both import this one. Only the fields a client
// needs to re-render the message are loaded.
type MessageEnvelope struct {
	ID        int64
	ScopeID   uuid.UUID // room_id for ScopeRoom, channel_id for ScopeDM
	AuthorID  uuid.UUID
	Content   string
	CreatedAt time.Time
	EditedAt  *time.Time
}

// Repository is the persistence layer for link previews: the URL-keyed metadata
// cache and the many-to-many rows tying cached URLs to messages.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository builds a link-preview Repository over pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// cacheColumns is the shared SELECT list for link_preview_cache. The metadata
// columns are nullable in the 013 schema, so every one is coalesced -- a NULL
// title is the same thing as an absent one to every caller.
const cacheColumns = `
	url_hash,
	url,
	COALESCE(title, ''),
	COALESCE(description, ''),
	COALESCE(image_url, ''),
	COALESCE(site_name, ''),
	COALESCE(favicon_url, ''),
	COALESCE(video_url, ''),
	status,
	error,
	COALESCE(fetched_at, NOW()),
	expires_at`

// scanCache scans one cacheColumns row.
func scanCache(sc interface{ Scan(...any) error }, row *CacheRow) error {
	return sc.Scan(
		&row.URLHash, &row.URL, &row.Title, &row.Description, &row.ImageURL,
		&row.SiteName, &row.FaviconURL, &row.VideoURL, &row.Status, &row.Error,
		&row.FetchedAt, &row.ExpiresAt,
	)
}

// GetCached returns the cache row for urlHash, or NotFound when the URL has never
// been fetched. Freshness is the caller's decision: a stale row is still returned
// so a refetch failure can fall back to it.
func (r *Repository) GetCached(ctx context.Context, urlHash string) (*CacheRow, error) {
	var row CacheRow
	err := scanCache(r.pool.QueryRow(ctx,
		`SELECT `+cacheColumns+` FROM link_preview_cache WHERE url_hash = $1`, urlHash), &row)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("link preview not cached")
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// UpsertCache writes or refreshes the cache row for row.URLHash.
//
// The upsert is unconditional rather than "only if newer": two workers that raced
// on the same URL fetched it at nearly the same moment, so either result is
// equally good and the loser overwriting the winner costs nothing.
func (r *Repository) UpsertCache(ctx context.Context, row CacheRow) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO link_preview_cache
			(url_hash, url, title, description, image_url, site_name, favicon_url,
			 video_url, status, error, fetched_at, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NOW(),$11)
		ON CONFLICT (url_hash) DO UPDATE SET
			url         = EXCLUDED.url,
			title       = EXCLUDED.title,
			description = EXCLUDED.description,
			image_url   = EXCLUDED.image_url,
			site_name   = EXCLUDED.site_name,
			favicon_url = EXCLUDED.favicon_url,
			video_url   = EXCLUDED.video_url,
			status      = EXCLUDED.status,
			error       = EXCLUDED.error,
			fetched_at  = EXCLUDED.fetched_at,
			expires_at  = EXCLUDED.expires_at
	`, row.URLHash, row.URL, row.Title, row.Description, row.ImageURL, row.SiteName,
		row.FaviconURL, row.VideoURL, row.Status, row.Error, row.ExpiresAt)
	return err
}

// AttachToMessage links a message to already-cached URLs, in the order given, and
// returns without error for an empty list.
//
// ON CONFLICT DO NOTHING is what makes the whole pipeline safely retryable: a
// worker that crashes after UpsertCache and is re-enqueued re-runs this and
// changes nothing. Critically it also preserves `suppressed` -- re-attaching a
// preview the author suppressed must not un-suppress it.
func (r *Repository) AttachToMessage(ctx context.Context, messageID int64, scope string, hashes []string) error {
	if len(hashes) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for i, h := range hashes {
		batch.Queue(`
			INSERT INTO message_link_previews (message_id, url_hash, position, scope)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (message_id, url_hash) DO NOTHING`, messageID, h, i, scope)
	}
	br := r.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()
	for range hashes {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

// DeleteForMessage removes every preview link for one message, so an edit can
// re-extract from scratch.
//
// This does drop the suppressed flag along with the row. That is the right
// trade: after an edit the content is different, so a suppression aimed at the
// old text carries no information about the new one, and the author can suppress
// again. Keeping tombstones for URLs that may no longer be in the message would
// leak the old content's shape into the new message forever.
func (r *Repository) DeleteForMessage(ctx context.Context, messageID int64, scope string) error {
	_, err := r.pool.Exec(ctx,
		`DELETE FROM message_link_previews WHERE message_id = $1 AND scope = $2`, messageID, scope)
	return err
}

// ListForMessages returns the previews attached to each of ids, keyed by message
// id and ordered by position within each message. Suppressed links and failed
// fetches are excluded, so a caller can render everything it gets back.
//
// It is a batch call because the alternative is a query per message on every page
// of message history.
func (r *Repository) ListForMessages(ctx context.Context, scope string, ids []int64) (map[int64][]CacheRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT mlp.message_id, `+cacheColumns+`
		FROM message_link_previews mlp
		JOIN link_preview_cache USING (url_hash)
		WHERE mlp.message_id = ANY($1)
		  AND mlp.scope = $2
		  AND NOT COALESCE(mlp.suppressed, false)
		  AND status = '`+StatusOK+`'
		ORDER BY mlp.message_id, mlp.position
	`, ids, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[int64][]CacheRow, len(ids))
	for rows.Next() {
		var msgID int64
		var row CacheRow
		if err := rows.Scan(
			&msgID, &row.URLHash, &row.URL, &row.Title, &row.Description, &row.ImageURL,
			&row.SiteName, &row.FaviconURL, &row.VideoURL, &row.Status, &row.Error,
			&row.FetchedAt, &row.ExpiresAt,
		); err != nil {
			return nil, err
		}
		out[msgID] = append(out[msgID], row)
	}
	return out, rows.Err()
}

// LoadMessageEnvelope loads the fields needed to broadcast an edit event for one
// message. It returns NotFound for a missing or soft-deleted message, which is
// how a worker learns the message was deleted while its fetch was in flight.
//
// The table is chosen from scope rather than interpolated from a caller-supplied
// string; an unknown scope is a BadRequest, never SQL.
func (r *Repository) LoadMessageEnvelope(ctx context.Context, scope string, messageID int64) (*MessageEnvelope, error) {
	var table, scopeCol string
	switch scope {
	case ScopeRoom:
		table, scopeCol = "messages", "room_id"
	case ScopeDM:
		table, scopeCol = "dm_messages", "channel_id"
	default:
		return nil, errors.BadRequest("unknown link-preview scope")
	}

	var env MessageEnvelope
	err := r.pool.QueryRow(ctx,
		`SELECT id, `+scopeCol+`, author_id, content, created_at, edited_at
		 FROM `+table+` WHERE id = $1 AND deleted_at IS NULL`, messageID,
	).Scan(&env.ID, &env.ScopeID, &env.AuthorID, &env.Content, &env.CreatedAt, &env.EditedAt)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("message not found")
	}
	if err != nil {
		return nil, err
	}
	return &env, nil
}
