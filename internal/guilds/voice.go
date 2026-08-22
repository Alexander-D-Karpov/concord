package guilds

import (
	"context"

	"github.com/google/uuid"
)

// VoiceEvictor isolates a user from every live voice call in a guild.
//
// It is declared here as a one-method interface, and injected, because the work
// spans two packages this one must not depend on: resolving a guild's voice
// channels belongs to internal/channels, and clearing a session and rotating a
// key belongs to internal/voiceassign. The adapter lives in the composition root.
//
// The contract is best-effort and returns nothing. Losing a key rotation must
// never roll back the kick or ban that prompted it: a moderation action that
// half-applies because a voice server was unreachable is worse than one that
// applies fully while voice catches up on the next rotation.
//
// Eviction clears the user's session placement and then rotates the channel key,
// after which the remaining members re-key and the evicted user -- still holding
// the old key -- can neither decrypt their media nor be decrypted by them. It
// does not force-close their UDP socket; that would require a voice-server
// control RPC that does not exist.
type VoiceEvictor interface {
	EvictFromGuildVoice(ctx context.Context, guildID, userID uuid.UUID)
}

// SetVoiceEvictor installs the evictor used when a member leaves, is kicked, or is
// banned. Until it is set, membership changes do not touch live voice, which means
// a banned user keeps receiving media until the call ends -- so wiring this is not
// optional in a real deployment.
func (s *Service) SetVoiceEvictor(v VoiceEvictor) { s.voice = v }

// evictFromVoice is the single call site for voice isolation, so leave, kick, and
// ban can never drift on it. A nil evictor is a no-op.
func (s *Service) evictFromVoice(ctx context.Context, guildID, userID uuid.UUID) {
	if s.voice == nil {
		return
	}
	s.voice.EvictFromGuildVoice(ctx, guildID, userID)
}
