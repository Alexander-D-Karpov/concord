package chat

import (
	"context"
	"strconv"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ReactionRoleDispatcher self-assigns roles from reactions.
//
// It is an interface declared here rather than a dependency on internal/roles so
// chat stays a leaf of the role system: roles already reaches into chat's
// concepts (channel, message, emoji), and an import in the other direction would
// close a cycle.
type ReactionRoleDispatcher interface {
	// OnReactionAdded grants the role bound to this emoji, if any. The returned
	// stale reactions are sibling reactions a pick-one binding cleared, which the
	// caller should remove so other clients see the switch.
	OnReactionAdded(ctx context.Context, channelID uuid.UUID, messageID int64, userID uuid.UUID, emoji string) (ReactionRoleOutcome, error)
	// OnReactionRemoved revokes the bound role, subject to the binding's mode.
	OnReactionRemoved(ctx context.Context, channelID uuid.UUID, messageID int64, userID uuid.UUID, emoji string) (ReactionRoleOutcome, error)
}

// ReactionRoleOutcome is the subset of a dispatch result chat acts on.
type ReactionRoleOutcome struct {
	// StaleReactions are reactions a pick-one grant cleared. Each must be removed
	// through the normal path so every client observes the switch.
	StaleReactions []StaleReaction
}

// StaleReaction identifies one reaction to remove after a pick-one switch.
type StaleReaction struct {
	ChannelID uuid.UUID
	MessageID int64
	UserID    uuid.UUID
	Emoji     string
}

// SetReactionRoles installs the reaction-role dispatcher. Until it is set,
// reactions are ordinary reactions; nothing else changes.
func (s *Service) SetReactionRoles(d ReactionRoleDispatcher) { s.reactionRoles = d }

// dispatchReactionRole runs the reaction-role hook after a reaction has been
// committed and broadcast.
//
// Errors are logged and swallowed on purpose. The reaction itself already
// succeeded and was announced; failing the RPC afterwards would tell the user
// their reaction did not register when it plainly did. A missed role grant is
// recoverable by re-reacting, an inconsistent client state is not.
func (s *Service) dispatchReactionRole(ctx context.Context, roomID uuid.UUID, messageID int64, userID uuid.UUID, emoji string, added bool) {
	if s.reactionRoles == nil {
		return
	}

	var (
		outcome ReactionRoleOutcome
		err     error
	)
	if added {
		outcome, err = s.reactionRoles.OnReactionAdded(ctx, roomID, messageID, userID, emoji)
	} else {
		outcome, err = s.reactionRoles.OnReactionRemoved(ctx, roomID, messageID, userID, emoji)
	}
	if err != nil {
		s.hub.Logger().Warn("reaction role dispatch failed",
			zap.String("channel_id", roomID.String()), zap.Error(err))
		return
	}

	// A pick-one binding cleared the member's other choices; drop those reactions
	// so the exclusivity is visible rather than only reflected in their roles.
	for _, stale := range outcome.StaleReactions {
		if _, err := s.repo.RemoveReaction(ctx, stale.MessageID, stale.UserID, stale.Emoji); err != nil {
			s.hub.Logger().Debug("failed to clear superseded reaction", zap.Error(err))
			continue
		}
		s.announceReactionRemoved(stale)
	}
}

// announceReactionRemoved broadcasts the removal of a superseded reaction, so
// clients see a pick-one switch rather than two reactions where one is a lie.
func (s *Service) announceReactionRemoved(stale StaleReaction) {
	if s.hub == nil {
		return
	}
	s.hub.BroadcastToRoom(stale.ChannelID.String(), &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_MessageReactionRemoved{
			MessageReactionRemoved: &streamv1.MessageReactionRemoved{
				MessageId: strconv.FormatInt(stale.MessageID, 10),
				RoomId:    stale.ChannelID.String(),
				UserId:    stale.UserID.String(),
			},
		},
	})
}
