package chat

import (
	"context"
	"encoding/base64"
	"strconv"
	"strings"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
)

// MaxSearchScopeChannels bounds how many channels one search will consider.
//
// This is the cost ceiling of global search, and it is worth being explicit about
// where the cost actually is. Resolving the scope is not one query per channel:
// candidate channels come back in a single query that also reports whether each
// one carries any permission overwrite. Channels with none inherit their guild's
// permissions exactly, so they are answered by one guild-level resolution per
// GUILD, cached in Redis by internal/perms. Only channels that actually carry an
// overwrite need a per-channel resolution.
//
// So the worst case is bounded by the number of overwrite-bearing channels the
// caller can reach, not by their total channel count, and the realistic case is
// O(number of guilds) permission lookups, nearly all of them cache hits.
//
// The ceiling exists for the pathological tail: a user in hundreds of guilds each
// with hundreds of overwrite-bearing channels would otherwise turn one search into
// tens of thousands of resolutions. At the limit the search silently narrows to
// the first MaxSearchScopeChannels candidates in (guild, channel) order rather
// than failing -- a truncated search is a worse search, but an unbounded one is an
// outage.
const MaxSearchScopeChannels = 2000

// CandidateChannel is a channel the caller might be able to search, together with
// the one fact that decides how expensive it is to find out.
type CandidateChannel struct {
	ID      uuid.UUID
	GuildID uuid.UUID
	// HasOverwrites reports whether the channel carries any permission overwrite.
	// When false, the caller's permissions there are exactly their guild-wide
	// permissions, so no per-channel resolution is needed.
	HasOverwrites bool
}

// resolveSearchScope returns the channels the caller may search, resolved once per
// search rather than once per result row.
//
// Doing this in Go rather than as a SQL join is what keeps the query independent
// of the permission model: "which channels can this user see" is a question only
// internal/perms can answer correctly, because it involves role hierarchy,
// per-channel allow/deny overwrites and guild ownership, none of which is one
// EXISTS clause. A naive "every channel in my guilds" scope would leak the
// contents of channels the caller holds a VIEW_CHANNEL deny on.
//
// See MaxSearchScopeChannels for the cost analysis.
func (s *Service) resolveSearchScope(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	pc, err := s.checker()
	if err != nil {
		return nil, err
	}

	candidates, err := s.repo.ListCandidateChannels(ctx, userID, MaxSearchScopeChannels)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	// One resolution per guild, reused by every overwrite-free channel in it.
	guildVisible := make(map[uuid.UUID]bool, 8)
	allowed := make([]uuid.UUID, 0, len(candidates))

	for _, c := range candidates {
		if !c.HasOverwrites {
			visible, known := guildVisible[c.GuildID]
			if !known {
				bits, err := pc.Guild(ctx, c.GuildID, userID)
				if err != nil {
					// A guild that cannot be resolved contributes nothing. Failing the
					// whole search because one guild was deleted mid-query would make
					// search flaky for reasons the user cannot see or fix.
					guildVisible[c.GuildID] = false
					continue
				}
				visible = bits.Has(permissions.ViewChannel)
				guildVisible[c.GuildID] = visible
			}
			if visible {
				allowed = append(allowed, c.ID)
			}
			continue
		}

		bits, err := pc.Channel(ctx, c.ID, userID)
		if err != nil {
			continue
		}
		if bits.Has(permissions.ViewChannel) {
			allowed = append(allowed, c.ID)
		}
	}

	return allowed, nil
}

// searchCursorPrefix versions the cursor encoding. It is a prefix rather than an
// implicit format so a future change to what the cursor carries can be detected
// and rejected instead of being misparsed as a snowflake.
const searchCursorPrefix = "v1:"

// encodeSearchCursor renders a keyset position as an opaque page token.
//
// The token is base64 of a version-tagged snowflake rather than the bare id. It
// is opaque so a client cannot construct one, which keeps the pagination contract
// -- "pass back exactly what you were given" -- enforceable rather than advisory.
func encodeSearchCursor(id int64) string {
	return base64.RawURLEncoding.EncodeToString(
		[]byte(searchCursorPrefix + strconv.FormatInt(id, 10)))
}

// decodeSearchCursor parses a page token back into its keyset position, returning
// BadRequest for anything this package did not produce.
func decodeSearchCursor(cursor string) (int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, errors.BadRequest("invalid cursor")
	}
	s, ok := strings.CutPrefix(string(raw), searchCursorPrefix)
	if !ok {
		return 0, errors.BadRequest("invalid cursor")
	}
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, errors.BadRequest("invalid cursor")
	}
	return id, nil
}
