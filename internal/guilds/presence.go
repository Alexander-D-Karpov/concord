package guilds

import (
	"context"

	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
)

// SetPresence installs the live-presence lookup used to render member status.
//
// guild_members joins users.status, which holds the status *preference* and
// which migration 020 defaults to 'online'. Returning it raw reported every
// member as online whether or not they were connected, and a fully disconnected
// member who had chosen "do not disturb" as dnd. With no lookup wired, status
// resolves to offline -- the honest answer when presence is unknown.
func (s *Service) SetPresence(p users.PresenceLookup) { s.presence = p }

// resolveMemberStatus replaces a member's stored preference with their effective
// status. Every guilds read path that surfaces status goes through here, so a new
// one cannot quietly reintroduce the raw column.
func (s *Service) resolveMemberStatus(m *Member) {
	if m == nil {
		return
	}
	m.Status = users.ResolveStatus(s.presence, m.UserID, m.Status)
}

// requireOwnChannel verifies that channelID, when set, belongs to guildID.
//
// Clearing the pointer (nil) is always allowed; only a non-nil value has to be
// checked, and it is checked against the guild rather than merely for existence.
func (s *Service) requireOwnChannel(ctx context.Context, guildID uuid.UUID, channelID *uuid.UUID) error {
	if channelID == nil {
		return nil
	}
	return s.repo.requireChannelInGuild(ctx, guildID, *channelID)
}
