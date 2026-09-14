package channels

import "github.com/Alexander-D-Karpov/concord/internal/users"

// SetPresence installs the live-presence lookup used to render member status.
//
// The channel_members view joins users.status, which holds the status
// preference. Rendering it raw reports a member as online purely because they
// never changed the default; with no lookup wired, status resolves to offline,
// which is the honest answer when presence is unknown.
func (s *Service) SetPresence(p users.PresenceLookup) { s.presence = p }

// resolveMemberStatus replaces a member's stored preference with their effective
// status.
func (s *Service) resolveMemberStatus(m *Member) {
	if m == nil {
		return
	}
	m.Status = users.ResolveStatus(s.presence, m.UserID, m.Status)
}
