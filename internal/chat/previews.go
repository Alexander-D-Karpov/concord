package chat

import (
	"context"

	unfurl "github.com/Alexander-D-Karpov/concord/internal/messaging/linkpreview"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// PreviewEnqueuer accepts link-preview work for a message.
//
// It is an interface, and Enqueue returns nothing, precisely so this package
// cannot accidentally start waiting on it. The contract is "hand this off and
// forget it": the implementation drops the job when its queue is full, and a
// dropped preview must never turn into a failed send.
type PreviewEnqueuer interface {
	Enqueue(job unfurl.Job)
}

// PreviewStore reads and clears the previews attached to messages.
type PreviewStore interface {
	// ListForMessages batch-loads previews for a page of messages, already
	// filtered to non-suppressed, successfully fetched ones.
	ListForMessages(ctx context.Context, scope string, ids []int64) (map[int64][]unfurl.CacheRow, error)
	// DeleteForMessage drops a message's preview links so an edit can re-extract.
	DeleteForMessage(ctx context.Context, messageID int64, scope string) error
}

// SetLinkPreviews installs the link-preview pipeline: enq receives extract work
// from the send and edit paths, store serves the read paths.
//
// Both are optional and are wired by the composition root after construction,
// mirroring SetPusher. Until they are set, sending and reading behave exactly as
// they did before previews existed -- the feature degrades to absent, never to
// broken.
func (s *Service) SetLinkPreviews(enq PreviewEnqueuer, store PreviewStore) {
	s.previewQueue = enq
	s.previewStore = store
}

// queuePreviews extracts the links from content and hands them to the unfurler.
//
// It is called after the message row is committed and does no network work of its
// own; the whole cost on the send path is a regexp scan of the content plus a
// non-blocking channel send.
//
// The guild's link_previews_enabled setting is checked here rather than at read
// time alone, so a guild with previews off never causes an outbound request in
// the first place. That flag used to be advisory -- stored and never read by
// anything -- and this is the point at which it starts being enforced.
func (s *Service) queuePreviews(channelID uuid.UUID, messageID int64, content string, enabled bool) {
	if s.previewQueue == nil || !enabled {
		return
	}
	urls := unfurl.ExtractURLs(content)
	if len(urls) == 0 {
		return
	}
	s.previewQueue.Enqueue(unfurl.Job{
		MessageID: messageID,
		Scope:     unfurl.ScopeRoom,
		ScopeID:   channelID,
		URLs:      urls,
	})
}

// requeuePreviewsAfterEdit clears a message's previews and re-extracts from the
// new content.
//
// Clearing first is necessary, not merely tidy: an edit that removes a link must
// remove its preview, and an edit that changes one must not leave the old page's
// title attached to text that no longer mentions it.
//
// A failure to clear is logged and swallowed. The edit itself has already
// committed, and returning an error here would fail an otherwise successful edit
// over a cosmetic attachment.
func (s *Service) requeuePreviewsAfterEdit(ctx context.Context, channelID uuid.UUID, messageID int64, content string, enabled bool) {
	if s.previewStore == nil && s.previewQueue == nil {
		return
	}
	if s.previewStore != nil {
		if err := s.previewStore.DeleteForMessage(ctx, messageID, unfurl.ScopeRoom); err != nil && s.hub != nil {
			s.hub.Logger().Warn("failed to clear link previews on edit",
				zap.Int64("message_id", messageID), zap.Error(err))
		}
	}
	s.queuePreviews(channelID, messageID, content, enabled)
}

// attachPreviews decorates a page of messages with their stored link previews.
//
// It runs after the message cache, never before it: previews land asynchronously
// after a send, so a Message serialized into Redis at send time has none, and
// caching the decorated object would pin that empty state for the cache's whole
// TTL. Decorating the returned value instead means a cache hit still shows
// previews that arrived after the entry was written.
//
// Honoring the guild setting here as well as at write time is what makes flipping
// link_previews_enabled off hide previews that already exist, rather than only
// stopping new ones.
//
// Failures are logged and swallowed for the same reason as everywhere else in
// this file: a message must render without its previews, not fail to render.
func (s *Service) attachPreviews(ctx context.Context, enabled bool, msgs ...*Message) {
	if s.previewStore == nil || !enabled || len(msgs) == 0 {
		return
	}

	ids := make([]int64, 0, len(msgs))
	for _, m := range msgs {
		if m != nil {
			ids = append(ids, m.ID)
		}
	}
	if len(ids) == 0 {
		return
	}

	byMessage, err := s.previewStore.ListForMessages(ctx, unfurl.ScopeRoom, ids)
	if err != nil {
		if s.hub != nil {
			s.hub.Logger().Warn("failed to load link previews", zap.Error(err))
		}
		return
	}
	for _, m := range msgs {
		if m != nil {
			m.LinkPreviews = byMessage[m.ID]
		}
	}
}

// previewsEnabledFor reports whether the guild owning channelID has link previews
// turned on. A lookup failure reports false: showing nothing is the safer answer
// than ignoring a setting an operator deliberately turned off.
func (s *Service) previewsEnabledFor(ctx context.Context, channelID uuid.UUID) bool {
	if s.previewStore == nil {
		return false
	}
	_, settings, err := s.guildSettingsForChannel(ctx, channelID)
	if err != nil {
		return false
	}
	return settings.LinkPreviewsEnabled
}
