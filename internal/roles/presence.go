package roles

import "github.com/Alexander-D-Karpov/concord/internal/users"

// SetPresence installs the live-presence lookup used to render member status.
//
// See guilds.Service.SetPresence: users.status is the status preference, not the
// effective status, so without this a member reads as online whenever they have
// simply never changed the default.
func (s *Service) SetPresence(p users.PresenceLookup) { s.presence = p }
