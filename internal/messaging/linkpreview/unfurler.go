package unfurl

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Job is one message's worth of unfurling work: the URLs already extracted from
// its content, plus enough identity to store the result and announce it.
type Job struct {
	// MessageID is the snowflake of the message the previews attach to.
	MessageID int64
	// Scope is ScopeRoom or ScopeDM; it selects which message table MessageID
	// refers to.
	Scope string
	// ScopeID is the channel the message was posted in. It scopes the fetch rate
	// limit and addresses the broadcast.
	ScopeID uuid.UUID
	// URLs are normalized (see NormalizeURL), deduplicated, and already capped at
	// MaxURLsPerMessage by ExtractURLs.
	URLs []string
}

const (
	// DefaultWorkers is the worker count used when a non-positive one is passed.
	DefaultWorkers = 4
	// DefaultQueueSize bounds the backlog of pending jobs.
	//
	// The queue is deliberately small. Its job is to absorb a burst, not to be a
	// durable work log: a link preview is a nicety, and a queue deep enough to
	// hold a spam flood is a queue deep enough to spend minutes fetching URLs
	// from messages nobody is looking at any more.
	DefaultQueueSize = 256

	// jobTimeout bounds one job end to end, across all of its URLs.
	jobTimeout = 30 * time.Second

	// fetchesPerMinute caps how many URLs one channel may cause to be fetched per
	// minute. Without it a single user pasting links in a loop turns the server
	// into an open HTTP proxy aimed at whatever they choose.
	fetchesPerMinute = 30
)

// Unfurler fetches link previews off the request path.
//
// It exists so SendMessage never blocks on the network. The send path's only
// interaction with it is Enqueue, which is a non-blocking channel send: a full
// queue drops the job rather than making a user wait on an unrelated third-party
// web server, or -- worse -- letting the size of that backlog be chosen by
// whoever is sending the messages.
//
// Rejected: a goroutine per message. Unbounded fan-out lets one spam burst open
// thousands of outbound sockets from the server's own network position, which is
// the same failure mode as the SSRF the fetcher is hardened against, just at the
// level of volume rather than destination.
type Unfurler struct {
	svc   *Service
	repo  *Repository
	hub   *events.Hub
	cache *cache.Cache
	log   *zap.Logger

	jobs    chan Job
	workers int

	dropped atomic.Uint64

	startOnce sync.Once
	wg        sync.WaitGroup
}

// NewUnfurler builds an Unfurler. workers and queueSize fall back to
// DefaultWorkers / DefaultQueueSize when non-positive. hub may be nil (nothing is
// broadcast), and c may be nil, which disables the per-channel fetch rate limit --
// acceptable only because a nil cache already means this instance has no Redis.
func NewUnfurler(svc *Service, repo *Repository, hub *events.Hub, c *cache.Cache, log *zap.Logger, workers, queueSize int) *Unfurler {
	if workers <= 0 {
		workers = DefaultWorkers
	}
	if queueSize <= 0 {
		queueSize = DefaultQueueSize
	}
	if log == nil {
		log = zap.NewNop()
	}
	return &Unfurler{
		svc:     svc,
		repo:    repo,
		hub:     hub,
		cache:   c,
		log:     log,
		jobs:    make(chan Job, queueSize),
		workers: workers,
	}
}

// Start spawns the worker goroutines. It is idempotent; a second call is a no-op.
// Workers exit when ctx is cancelled.
func (u *Unfurler) Start(ctx context.Context) {
	u.startOnce.Do(func() {
		for i := 0; i < u.workers; i++ {
			u.wg.Add(1)
			go u.worker(ctx)
		}
		u.log.Info("link preview unfurler started",
			zap.Int("workers", u.workers), zap.Int("queue", cap(u.jobs)))
	})
}

// Wait blocks until every worker has exited. It is for shutdown and tests; it
// does not itself stop anything -- cancel the context passed to Start.
func (u *Unfurler) Wait() { u.wg.Wait() }

// Dropped returns how many jobs Enqueue has discarded because the queue was full.
// It is a counter, not a gauge: a non-zero and growing value means the worker pool
// is undersized for the instance's traffic.
func (u *Unfurler) Dropped() uint64 { return u.dropped.Load() }

// Enqueue submits a job. It never blocks and never fails: when the queue is full
// the job is dropped and counted.
//
// Dropping is the correct behavior, not a shortcut. This is called from
// SendMessage, and the alternatives are both worse: blocking couples message
// latency to a stranger's web server, and growing the queue without bound lets a
// sender decide how much memory the server spends on a cosmetic feature.
func (u *Unfurler) Enqueue(j Job) {
	if len(j.URLs) == 0 {
		return
	}
	select {
	case u.jobs <- j:
	default:
		n := u.dropped.Add(1)
		// Logged at Warn, not Error: dropping is designed behavior under load. The
		// count is what matters, so only the first drop of each power-of-ten logs.
		if n&(n-1) == 0 {
			u.log.Warn("link preview queue full, dropping job",
				zap.Int64("message_id", j.MessageID),
				zap.Uint64("dropped_total", n))
		}
	}
}

// worker consumes jobs until ctx is cancelled.
func (u *Unfurler) worker(ctx context.Context) {
	defer u.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-u.jobs:
			u.process(ctx, j)
		}
	}
}

// process resolves every URL in a job, persists the results, and broadcasts the
// updated message.
//
// A failure on one URL never aborts the job: the other links in the same message
// are independent, and a message with two links of which one is dead should show
// one preview, not none.
func (u *Unfurler) process(parent context.Context, j Job) {
	ctx, cancel := context.WithTimeout(parent, jobTimeout)
	defer cancel()

	var attached []string
	for _, raw := range j.URLs {
		hash, ok := u.resolve(ctx, j, raw)
		if ok {
			attached = append(attached, hash)
		}
		if ctx.Err() != nil {
			break
		}
	}
	if len(attached) == 0 {
		return
	}

	if err := u.repo.AttachToMessage(ctx, j.MessageID, j.Scope, attached); err != nil {
		u.log.Warn("failed to attach link previews",
			zap.Int64("message_id", j.MessageID), zap.Error(err))
		return
	}

	u.broadcast(ctx, j)
}

// resolve returns the cache hash for one URL, fetching it if there is no fresh
// cache row, and reports whether a preview is available to attach.
//
// Both outcomes are written to link_preview_cache: a success as StatusOK and a
// failure as StatusFailed. Storing the failure is what stops a dead link from
// being refetched by every message that mentions it. The cache row must exist
// either way, because message_link_previews.url_hash has a foreign key onto it.
func (u *Unfurler) resolve(ctx context.Context, j Job, raw string) (string, bool) {
	normalized, hash, err := NormalizeURL(raw)
	if err != nil {
		return "", false
	}

	if row, err := u.repo.GetCached(ctx, hash); err == nil && row.Fresh(time.Now()) {
		return hash, row.Status == StatusOK
	} else if err != nil && !errors.IsNotFound(err) {
		u.log.Warn("link preview cache read failed", zap.Error(err))
		// Fall through and fetch: a cache that cannot be read is not a reason to
		// show the user nothing.
	}

	// The rate limit is charged only for an actual fetch, so a channel full of
	// links to the same handful of pages is never throttled.
	if !u.allowFetch(ctx, j.ScopeID) {
		u.log.Info("link preview fetch rate limited",
			zap.String("channel_id", j.ScopeID.String()))
		return "", false
	}

	preview, fetchErr := u.svc.Unfurl(ctx, normalized)
	row := CacheRow{URLHash: hash, URL: normalized}
	if fetchErr != nil {
		row.Status = StatusFailed
		row.Error = truncate(fetchErr.Error(), 500)
		row.ExpiresAt = time.Now().Add(FailureTTL)
	} else {
		row.Status = StatusOK
		row.Title = preview.Title
		row.Description = preview.Description
		row.ImageURL = preview.Image
		row.SiteName = preview.SiteName
		row.FaviconURL = preview.Favicon
		row.ExpiresAt = time.Now().Add(CacheTTL)
	}

	if err := u.repo.UpsertCache(ctx, row); err != nil {
		u.log.Warn("failed to store link preview", zap.String("url", normalized), zap.Error(err))
		return "", false
	}
	return hash, fetchErr == nil
}

// allowFetch charges one token against the channel's per-minute fetch budget.
//
// It is a fixed window rather than a sliding one: the failure mode of a fixed
// window is that a channel can burst to twice the budget across a window
// boundary, which for a cosmetic feature is entirely acceptable and costs one
// Redis round trip instead of a sorted-set dance. Any Redis error allows the
// fetch -- a broken cache must not silently disable the feature.
func (u *Unfurler) allowFetch(ctx context.Context, channelID uuid.UUID) bool {
	if u.cache == nil {
		return true
	}
	key := fmt.Sprintf("unfurl:rl:%s:%d", channelID, time.Now().Unix()/60)
	n, err := u.cache.Incr(ctx, key)
	if err != nil {
		return true
	}
	if n == 1 {
		// Two minutes, not one: the window key is already minute-scoped, and the
		// slack keeps a key from expiring mid-window under clock skew.
		_ = u.cache.Expire(ctx, key, 2*time.Minute)
	}
	return n <= fetchesPerMinute
}

// broadcast tells subscribers the message now has previews.
//
// It reuses MessageEdited rather than introducing a MessageLinkPreviewsAdded
// event: MessageEdited already carries a whole Message, and any client that
// re-renders on edit needs no new case to handle this. The message row is
// re-read so the event carries current content -- a stale copy captured at send
// time would undo an edit that landed while the fetch was in flight.
//
// DM scope stores previews but does not broadcast: the DM stream uses its own
// event type, and internal/dm has not adopted this pipeline yet. Silently
// skipping is correct rather than lossy -- the previews are persisted, so the
// next read of the message includes them.
func (u *Unfurler) broadcast(ctx context.Context, j Job) {
	if u.hub == nil || j.Scope != ScopeRoom {
		return
	}

	env, err := u.repo.LoadMessageEnvelope(ctx, j.Scope, j.MessageID)
	if err != nil {
		// NotFound means the message was deleted while the fetch was in flight.
		if !errors.IsNotFound(err) {
			u.log.Warn("failed to load message for preview broadcast",
				zap.Int64("message_id", j.MessageID), zap.Error(err))
		}
		return
	}

	byMessage, err := u.repo.ListForMessages(ctx, j.Scope, []int64{j.MessageID})
	if err != nil {
		u.log.Warn("failed to load link previews for broadcast",
			zap.Int64("message_id", j.MessageID), zap.Error(err))
		return
	}
	previews := byMessage[j.MessageID]
	if len(previews) == 0 {
		return
	}

	msg := &commonv1.Message{
		Id:           strconv.FormatInt(env.ID, 10),
		RoomId:       env.ScopeID.String(),
		AuthorId:     env.AuthorID.String(),
		Content:      env.Content,
		CreatedAt:    timestamppb.New(env.CreatedAt),
		LinkPreviews: ProtoPreviews(previews),
	}
	if env.EditedAt != nil {
		msg.EditedAt = timestamppb.New(*env.EditedAt)
	}

	u.hub.BroadcastToRoom(env.ScopeID.String(), &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_MessageEdited{
			MessageEdited: &streamv1.MessageEdited{Message: msg},
		},
	})
}

// ProtoPreviews converts cache rows to their wire form, preserving order. It
// lives here so the send-side broadcast and every read path produce identical
// wire objects.
func ProtoPreviews(rows []CacheRow) []*commonv1.LinkPreview {
	if len(rows) == 0 {
		return nil
	}
	out := make([]*commonv1.LinkPreview, len(rows))
	for i, r := range rows {
		out[i] = &commonv1.LinkPreview{
			UrlHash:     r.URLHash,
			Url:         r.URL,
			Title:       r.Title,
			Description: r.Description,
			ImageUrl:    r.ImageURL,
			SiteName:    r.SiteName,
			FaviconUrl:  r.FaviconURL,
			VideoUrl:    r.VideoURL,
		}
	}
	return out
}
