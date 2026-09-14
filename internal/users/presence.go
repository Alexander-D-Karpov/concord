package users

import (
	"context"
	"sync"
	"time"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/Alexander-D-Karpov/concord/internal/social/blocks"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	// StatusOnline marks a user as actively connected.
	StatusOnline = "online"
	// StatusAway marks a user whose stream has dropped but whose offline grace has
	// not yet elapsed. Server-derived: no client may assert it, because it is the
	// signal for "we stopped hearing from you" and a client that could claim it
	// could forge its own disconnect.
	StatusAway = "away"
	// StatusIdle marks a connected user who has reported themselves inactive.
	// Client-reported and deliberately distinct from StatusAway: only the client
	// can see input activity, and only the server can see a dropped stream, so
	// neither can be derived from the other.
	StatusIdle = "idle"
	// StatusOffline marks a user as not connected (the default when unknown).
	StatusOffline = "offline"
	// StatusDND ("do not disturb") is a user-chosen preference suppressing notifications.
	StatusDND = "dnd"
	// StatusInvisible is a user-chosen preference, never an effective status. An
	// invisible user stays connected and keeps receiving everything while being
	// rendered StatusOffline to everybody else; EffectiveStatus is what enforces
	// that, and it is the only function permitted to translate this value.
	StatusInvisible = "invisible"
)

// PresenceManager tracks each user's live presence in an in-memory map guarded by
// mu. State is per-process and lost on restart (it is not persisted to Redis);
// transitions broadcast the user's effective status to their friends and shared rooms.
type PresenceManager struct {
	mu             sync.RWMutex
	currentState   map[uuid.UUID]string
	pendingOffline map[uuid.UUID]time.Time
	repo           *Repository
	hub            *events.Hub
	blocks         *blocks.Service
}

// NewPresenceManager returns a PresenceManager with an empty in-memory state map,
// using repo for status-preference/friend lookups and hub for broadcasting changes.
func NewPresenceManager(repo *Repository, hub *events.Hub) *PresenceManager {
	return &PresenceManager{
		currentState:   make(map[uuid.UUID]string),
		pendingOffline: make(map[uuid.UUID]time.Time),
		repo:           repo,
		hub:            hub,
	}
}

// SetBlocks installs the block service consulted before a presence fan-out.
//
// Setter injection rather than a constructor argument, matching SetPusher and
// SetVoiceEvictor elsewhere: users must not import social/friends (friends imports
// users), and the composition root is the only place that can see both.
//
// Until it is set, presence is broadcast to every shared-room subscriber with no
// block filtering -- i.e. today's behaviour. Wiring it is not optional in a real
// deployment; an unwired manager leaks a blocked user's online/offline transitions
// to the person who blocked them.
func (pm *PresenceManager) SetBlocks(b *blocks.Service) { pm.blocks = b }

// markDisconnectedAt records the user as away and schedules a pending offline at
// now. Pure map bookkeeping; the exported MarkDisconnected also broadcasts.
func (pm *PresenceManager) markDisconnectedAt(userID uuid.UUID, now time.Time) {
	pm.currentState[userID] = StatusAway
	pm.pendingOffline[userID] = now
}

// clearPending cancels a scheduled offline (e.g. the user reconnected).
func (pm *PresenceManager) clearPending(userID uuid.UUID) {
	delete(pm.pendingOffline, userID)
}

// expiredGrace returns users whose pending offline is older than grace as of now.
func (pm *PresenceManager) expiredGrace(now time.Time, grace time.Duration) []uuid.UUID {
	var out []uuid.UUID
	for id, at := range pm.pendingOffline {
		if now.Sub(at) >= grace {
			out = append(out, id)
		}
	}
	return out
}

// Heartbeat marks the user online; it is an alias for SetOnline intended for
// periodic keep-alive pings from a connected client.
func (pm *PresenceManager) Heartbeat(ctx context.Context, userID uuid.UUID) error {
	return pm.SetOnline(ctx, userID)
}

// SetOnline records the user as online in the in-memory map and, only if the state
// actually changed, broadcasts the new effective status to friends and shared rooms.
func (pm *PresenceManager) SetOnline(ctx context.Context, userID uuid.UUID) error {
	pm.mu.Lock()
	oldState := pm.currentState[userID]
	pm.currentState[userID] = StatusOnline
	delete(pm.pendingOffline, userID)
	pm.mu.Unlock()

	if oldState != StatusOnline {
		pm.broadcastCurrentStatus(ctx, userID)
	}
	return nil
}

// SetAway records the user as away in the in-memory map and, only if the state
// actually changed, broadcasts the new effective status to friends and shared rooms.
func (pm *PresenceManager) SetAway(ctx context.Context, userID uuid.UUID) error {
	pm.mu.Lock()
	oldState := pm.currentState[userID]
	pm.currentState[userID] = StatusAway
	pm.mu.Unlock()

	if oldState != StatusAway {
		pm.broadcastCurrentStatus(ctx, userID)
	}
	return nil
}

// SetIdle records the user as idle in the in-memory map and, only if the state
// actually changed, broadcasts the new effective status to friends and shared
// rooms. Called when a client reports its own inactivity; see StatusIdle for why
// this is not the same as SetAway.
func (pm *PresenceManager) SetIdle(ctx context.Context, userID uuid.UUID) error {
	pm.mu.Lock()
	oldState := pm.currentState[userID]
	pm.currentState[userID] = StatusIdle
	// An idle report is also proof of life, so it cancels a pending offline the
	// same way a heartbeat would. Without this, a client that reconnects and
	// immediately reports idle would still be reaped to offline.
	delete(pm.pendingOffline, userID)
	pm.mu.Unlock()

	if oldState != StatusIdle {
		pm.broadcastCurrentStatus(ctx, userID)
	}
	return nil
}

// SetOffline records the user as offline in the in-memory map and, only if the
// state actually changed, broadcasts the new effective status to friends and shared rooms.
func (pm *PresenceManager) SetOffline(ctx context.Context, userID uuid.UUID) error {
	pm.mu.Lock()
	oldState := pm.currentState[userID]
	pm.currentState[userID] = StatusOffline
	pm.mu.Unlock()

	if oldState != StatusOffline {
		pm.broadcastCurrentStatus(ctx, userID)
	}
	return nil
}

// MarkDisconnected marks the user away and schedules them to go offline after the
// grace period (see ReapOfflineGrace), broadcasting the away transition. Called when
// a client's stream drops, so a backgrounded phone does not flap straight to offline.
func (pm *PresenceManager) MarkDisconnected(ctx context.Context, userID uuid.UUID) error {
	pm.mu.Lock()
	pm.markDisconnectedAt(userID, time.Now())
	pm.mu.Unlock()
	pm.broadcastCurrentStatus(ctx, userID)
	return nil
}

// ReapOfflineGrace transitions to offline every user whose disconnect grace has
// elapsed, returning how many were reaped. Intended to be called periodically.
func (pm *PresenceManager) ReapOfflineGrace(ctx context.Context, grace time.Duration) int {
	pm.mu.Lock()
	expired := pm.expiredGrace(time.Now(), grace)
	for _, id := range expired {
		delete(pm.pendingOffline, id)
	}
	pm.mu.Unlock()
	for _, id := range expired {
		_ = pm.SetOffline(ctx, id)
	}
	return len(expired)
}

// Stop is a no-op; it exists to satisfy a lifecycle interface since presence is
// held in-memory with no background goroutines to shut down.
func (pm *PresenceManager) Stop() {}

// GetStatus returns the user's current in-memory presence, or StatusOffline if the
// user has no recorded state.
func (pm *PresenceManager) GetStatus(userID uuid.UUID) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()

	if s, ok := pm.currentState[userID]; ok {
		return s
	}
	return StatusOffline
}

// broadcastCurrentStatus announces a presence-driven transition (connect,
// idle, disconnect, reap). It is suppressed entirely for invisible users; see
// broadcastStatus.
func (pm *PresenceManager) broadcastCurrentStatus(ctx context.Context, userID uuid.UUID) {
	pm.broadcastStatus(ctx, userID, false)
}

// broadcastStatus invalidates the user's cached record, computes their effective
// status by combining the stored preference with live presence, and emits a
// UserStatusChanged event to each friend and each shared room. A no-op if no hub
// is configured; a failed preference lookup falls back to StatusOnline.
//
// force distinguishes the two reasons this runs, and the distinction is a privacy
// boundary rather than an optimisation. An invisible user's effective status is
// StatusOffline at every point in their session, so the *content* of a
// presence-driven broadcast never varies -- but its *timing* does, and a burst of
// redundant "offline" events arriving the instant somebody opens their laptop
// reconstructs exactly the activity invisible mode was chosen to hide. So
// presence-driven broadcasts (force=false) are dropped for an invisible user.
//
// Preference changes (force=true) must still go out: the transition into
// invisible is what tells watchers the user "went offline", and the transition
// back out is what tells them the user returned. Both are indistinguishable from
// a real disconnect and reconnect, which is the point.
//
// Blocked users are excluded from both fan-outs. The friend list is already
// implicitly safe (blocking deletes the friendship), but the shared-room fan-out is
// not: blocking does not remove either party from a guild, so without the exclusion
// set a blocked user's every online/away/offline transition is delivered to the
// person who blocked them. The relation is loaded exactly once, before the room
// loop, so this is one extra cache read for the whole broadcast rather than one
// query per recipient.
func (pm *PresenceManager) broadcastStatus(ctx context.Context, userID uuid.UUID, force bool) {
	if pm.hub == nil {
		return
	}

	_ = pm.repo.InvalidateCache(ctx, userID)

	statusPreference, err := pm.repo.GetStatusPreference(ctx, userID)
	if err != nil {
		statusPreference = StatusOnline
	}

	if statusPreference == StatusInvisible && !force {
		return
	}

	effective := EffectiveStatus(statusPreference, pm.GetStatus(userID))

	event := &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_UserStatusChanged{
			UserStatusChanged: &streamv1.UserStatusChanged{
				UserId: userID.String(),
				Status: effective,
			},
		},
	}

	// One load for the whole fan-out. A lookup failure must not silently widen the
	// audience, so an error is treated as "block everyone we know about" only to the
	// extent the (empty) relation allows -- there is nothing safer available without
	// dropping the broadcast entirely, which would break presence on a cache blip.
	var rel *blocks.Relation
	if pm.blocks != nil {
		if r, err := pm.blocks.RelationFor(ctx, userID); err == nil {
			rel = r
		}
	}

	friends, _ := pm.getFriendsList(ctx, userID)
	for _, friendID := range friends {
		if rel.Blocks(friendID) {
			continue
		}
		pm.hub.BroadcastToUser(friendID.String(), event)
	}

	excluded := rel.ExcludedIDs()

	query := `SELECT room_id FROM channel_members WHERE user_id = $1`
	rows, err := pm.repo.pool.Query(ctx, query, userID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var roomID uuid.UUID
			if err := rows.Scan(&roomID); err == nil {
				pm.hub.BroadcastToRoomExcept(roomID.String(), excluded, event)
			}
		}
	}
}

// getFriendsList returns the user IDs of the user's friends, resolving each
// friendship's ordered pair to the other participant.
func (pm *PresenceManager) getFriendsList(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	query := `
		SELECT CASE WHEN user_id1 = $1 THEN user_id2 ELSE user_id1 END
		FROM friendships WHERE user_id1 = $1 OR user_id2 = $1
	`
	rows, err := pm.repo.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var friends []uuid.UUID
	for rows.Next() {
		var fid uuid.UUID
		if err := rows.Scan(&fid); err != nil {
			return nil, err
		}
		friends = append(friends, fid)
	}
	return friends, rows.Err()
}

// Refresh re-broadcasts the user's current effective status without changing the
// stored state, e.g. after a status-preference update.
//
// This is the forced variant: it is called when the *preference* changed, and
// that transition must reach watchers even for an invisible user -- otherwise
// switching to invisible would leave everyone seeing the stale "online" until
// something else happened to move it.
func (pm *PresenceManager) Refresh(ctx context.Context, userID uuid.UUID) {
	pm.broadcastStatus(ctx, userID, true)
}

// PresenceLookup reports a user's live in-memory presence.
//
// It exists so packages that join users.status in their own SQL can finish the
// job correctly. That column holds the status *preference*, not the effective
// status, and migration 020 defaults it to 'online' -- so a package that returns
// it raw reports every member as online whether or not they are connected.
// Combine it with this lookup through EffectiveStatus.
//
// *PresenceManager satisfies it.
type PresenceLookup interface {
	// GetStatus returns the user's live presence, or StatusOffline when unknown.
	GetStatus(userID uuid.UUID) string
}

// ResolveStatus combines a stored status preference with live presence.
//
// It is a nil-safe convenience over EffectiveStatus for callers that hold an
// optional PresenceLookup: with no lookup wired, presence is unknown, and the
// honest answer is offline rather than the preference.
func ResolveStatus(lookup PresenceLookup, userID uuid.UUID, preference string) string {
	presence := StatusOffline
	if lookup != nil {
		presence = lookup.GetStatus(userID)
	}
	return EffectiveStatus(preference, presence)
}
