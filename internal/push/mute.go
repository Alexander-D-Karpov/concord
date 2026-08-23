package push

import (
	"context"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/features"
	"github.com/Alexander-D-Karpov/concord/internal/push/notify"
	"github.com/google/uuid"
)

// MuteChecker reports whether a user has muted a room or channel for notifications.
//
// Deprecated: it can only answer the "nothing" level and a live mute window,
// because a single recipient's rows say nothing about what the message did to
// them. The full precedence chain (channel -> guild -> user default -> guild
// default) plus the "mentions" level, suppress_everyone and blocking are
// evaluated by internal/push/notify.Decide over the candidate set built by
// NotifyRepository. This type stays only so a composition root can be migrated
// to NewFanoutNotifier without a flag day.
type MuteChecker interface {
	IsMuted(ctx context.Context, userID uuid.UUID, roomID, channelID *uuid.UUID) (bool, error)
}

// featuresMuteChecker implements MuteChecker over the features notification-override store.
type featuresMuteChecker struct{ repo *features.Repository }

// NewMuteChecker builds a MuteChecker backed by the features repository.
//
// Deprecated: see MuteChecker. It issues one query per recipient per message.
func NewMuteChecker(repo *features.Repository) MuteChecker { return &featuresMuteChecker{repo: repo} }

func (m *featuresMuteChecker) IsMuted(ctx context.Context, userID uuid.UUID, roomID, channelID *uuid.UUID) (bool, error) {
	overrides, err := m.repo.ListNotificationOverrides(ctx, userID)
	if err != nil {
		return false, err
	}
	now := time.Now()
	for _, o := range overrides {
		match := (roomID != nil && o.RoomID != nil && *o.RoomID == *roomID) ||
			(channelID != nil && o.ChannelID != nil && *o.ChannelID == *channelID)
		if !match {
			continue
		}
		if o.MuteUntil != nil && o.MuteUntil.After(now) {
			return true, nil
		}
		if isMutedLevel(o.OverrideLevel) {
			return true, nil
		}
	}
	return false, nil
}

// isMutedLevel reports whether an override level means "do not notify".
//
// Only "nothing" qualifies. "mentions" cannot be answered here at all: deciding
// it requires knowing whether *this* message mentions *this* recipient, which is
// a property of the (message, recipient) pair and is not visible from an
// override row. That is why the real predicate lives in
// internal/push/notify.Decide, which takes a notify.Signal describing exactly
// that, and why this function is only reachable from the deprecated
// per-recipient fallback path.
func isMutedLevel(level string) bool {
	return level == string(notify.LevelNothing)
}
