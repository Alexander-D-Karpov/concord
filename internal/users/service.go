package users

import (
	"context"
	"fmt"
	"time"

	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Service holds user business logic: profile/status updates, avatar processing and
// storage, and friend-scoped event broadcasting. storagePath is the local dir for
// avatar files and storageURL is the public base used to build their URLs.
type Service struct {
	repo        *Repository
	hub         *events.Hub
	presence    *PresenceManager
	storagePath string
	storageURL  string
	audit       AuditLogger
}

// AuditLogger is the narrow sink this package needs for account-lifecycle events.
// Declaring it here rather than importing a concrete type keeps it optional and
// keeps this package ignorant of how the record is stored. *audit.Logger satisfies it.
type AuditLogger interface {
	Log(ctx context.Context, e audit.Event) error
}

// The production implementation. Asserted here so a change to either side breaks
// this package's build rather than the composition root's.
var _ AuditLogger = (*audit.Logger)(nil)

// SetAuditLogger installs the audit sink for account deletion and cancellation.
//
// Not optional in a real deployment: "who asked to delete this account, and when"
// is the only record that survives the purge, since the purge itself removes the
// account. Until it is called, deletion still works and leaves no trail.
func (s *Service) SetAuditLogger(l AuditLogger) { s.audit = l }

// AuditAccountDeleteRequested and friends name the account-lifecycle audit actions.
// They are constants so the purger, the deletion RPC and the login-cancel path
// cannot drift on a string literal.
const (
	// AuditAccountDeleteRequested records a user asking to delete their own account.
	AuditAccountDeleteRequested = "user.delete_requested"
	// AuditAccountDeleteCancelled records a login inside the grace period undoing it.
	AuditAccountDeleteCancelled = "user.delete_cancelled"
	// AuditAccountPurged records the purger anonymising an account for good.
	AuditAccountPurged = "user.purged"
)

// writeAudit records an account-lifecycle event, tolerating an unwired sink and
// never failing the operation it describes: losing the trail is bad, rolling back a
// deletion the user asked for because the trail could not be written is worse.
func (s *Service) writeAudit(ctx context.Context, userID uuid.UUID, action string) {
	if s.audit == nil {
		return
	}
	if err := s.audit.Log(ctx, audit.Event{
		UserID:       userID.String(),
		Action:       action,
		ResourceID:   userID.String(),
		ResourceType: "user",
	}); err != nil && s.hub != nil {
		s.hub.Logger().Warn("failed to write account audit event",
			zap.String("user_id", userID.String()), zap.String("action", action), zap.Error(err))
	}
}

// NewService constructs a Service from its repository, event hub, presence
// manager, and avatar storage path/URL.
func NewService(repo *Repository, hub *events.Hub, presence *PresenceManager, storagePath, storageURL string) *Service {
	return &Service{
		repo:        repo,
		hub:         hub,
		presence:    presence,
		storagePath: storagePath,
		storageURL:  storageURL,
	}
}

// NormalizeStatusPreference collapses a raw status string to a valid preference:
// StatusDND, StatusInvisible, StatusOffline, or StatusOnline as the default.
//
// It no longer folds "invisible" into "offline". That fold is what made invisible
// mode fake -- the value was destroyed at the boundary, so nothing downstream
// could ever tell the two apart, and an "invisible" user was simply an offline
// one. Invisible now survives normalisation and is collapsed later, by
// EffectiveStatus, which is the only place that collapse is safe because it is
// the only place that knows it is producing a value for somebody else.
//
// Unknown input becomes StatusOnline rather than an error: this is called on
// values already in the database as well as on client input, and a strict version
// would turn one bad row into a permanently unreadable profile.
func NormalizeStatusPreference(status string) string {
	switch status {
	case StatusDND:
		return StatusDND
	case StatusInvisible:
		return StatusInvisible
	case StatusOffline:
		return StatusOffline
	default:
		return StatusOnline
	}
}

// EffectiveStatus combines a user's chosen preference with their live presence to
// produce the status others should see: offline and invisible preferences always
// show offline, DND shows dnd unless actually offline, and otherwise the raw
// presence (online/idle/away) is surfaced, defaulting to offline.
//
// This function is the single chokepoint for invisibility. Every path that shows
// one user's status to another must route through it; a path that returns
// users.status raw is a leak by construction, which is why the column is written
// as an already-safe value (see Repository.UpdateStatus) rather than relying on
// every caller to remember.
func EffectiveStatus(statusPreference string, presence string) string {
	statusPreference = NormalizeStatusPreference(statusPreference)

	if statusPreference == StatusOffline || statusPreference == StatusInvisible {
		return StatusOffline
	}

	if statusPreference == StatusDND {
		if presence == StatusOffline {
			return StatusOffline
		}
		return StatusDND
	}

	switch presence {
	case StatusAway:
		return StatusAway
	case StatusIdle:
		return StatusIdle
	case StatusOnline:
		return StatusOnline
	default:
		return StatusOffline
	}
}

// storedPreference reassembles a user's status preference from the two columns it
// is split across, returning StatusInvisible when the invisible flag is set.
//
// The split is deliberate (see migration 041): users.status holds a value that is
// safe for a naive raw reader to render, and the invisible bit lives beside it.
// This is the inverse operation, and the only one in this package.
func storedPreference(user *User) string {
	if user == nil {
		return StatusOffline
	}
	if user.Invisible {
		return StatusInvisible
	}
	return NormalizeStatusPreference(user.Status)
}

// splitStatusPreference maps a status preference onto the (column value,
// invisible flag) pair actually stored. Invisible is written as an offline status
// plus the flag so that the several packages selecting users.status without going
// through EffectiveStatus render "offline" -- the correct answer -- instead of
// publishing the literal token "invisible" to an entire guild.
func splitStatusPreference(preference string) (string, bool) {
	if preference == StatusInvisible {
		return StatusOffline, true
	}
	return preference, false
}

// currentPresence returns the user's live presence from the manager, or
// StatusOffline when no presence manager is configured.
func (s *Service) currentPresence(userID uuid.UUID) string {
	if s.presence == nil {
		return StatusOffline
	}
	return s.presence.GetStatus(userID)
}

// decorateSelfUserStatus fills in a user shown to themselves: it sets
// StatusPreference to the stored preference and Status to the effective status.
func (s *Service) decorateSelfUserStatus(user *User) {
	if user == nil {
		return
	}

	preference := storedPreference(user)
	user.StatusPreference = preference
	user.Status = EffectiveStatus(preference, s.currentPresence(user.ID))
}

// decoratePublicUserStatus fills in a user shown to others: it sets Status to the
// effective status and clears StatusPreference so the raw preference is not leaked.
//
// It also clears the Invisible flag. Nothing currently serialises that field, but
// it is now the one bit on the struct that distinguishes an invisible user from an
// offline one, and a struct handed to another user's response should not carry it
// at all -- the next person to add a field to the proto mapping should find
// nothing to leak.
func (s *Service) decoratePublicUserStatus(user *User) {
	if user == nil {
		return
	}

	user.Status = EffectiveStatus(storedPreference(user), s.currentPresence(user.ID))
	user.StatusPreference = ""
	user.Invisible = false
}

// decoratePublicUsersStatus applies decoratePublicUserStatus to each user in the slice.
func (s *Service) decoratePublicUsersStatus(users []*User) {
	for _, user := range users {
		s.decoratePublicUserStatus(user)
	}
}

// GetSelf returns the authenticated caller's user (self-decorated). Returns
// Unauthorized if no user is in the context or BadRequest for a malformed ID.
func (s *Service) GetSelf(ctx context.Context) (*User, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}

	id, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	s.decorateSelfUserStatus(user)
	return user, nil
}

// GetUser returns a public-decorated view of the user with the given ID; returns
// BadRequest for a malformed ID.
func (s *Service) GetUser(ctx context.Context, userID string) (*User, error) {
	id, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	s.decoratePublicUserStatus(user)
	return user, nil
}

// GetUserByHandle returns a public-decorated view of the user with the given handle.
func (s *Service) GetUserByHandle(ctx context.Context, handle string) (*User, error) {
	user, err := s.repo.GetByHandle(ctx, handle)
	if err != nil {
		return nil, err
	}

	s.decoratePublicUserStatus(user)
	return user, nil
}

// UpdateProfile updates the caller's non-empty display name, avatar URL, and bio,
// then re-reads and returns the self-decorated user. On success it broadcasts a
// ProfileUpdated event (with a public-decorated payload) to the caller's friends.
func (s *Service) UpdateProfile(ctx context.Context, displayName, avatarURL, bio string) (*User, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}

	id, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	if displayName != "" {
		user.DisplayName = displayName
	}
	if avatarURL != "" {
		user.AvatarURL = avatarURL
	}
	if bio != "" {
		user.Bio = bio
	}

	if err := s.repo.Update(ctx, user); err != nil {
		return nil, err
	}

	user, err = s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	s.decorateSelfUserStatus(user)
	s.broadcastProfileUpdated(ctx, id, user)

	return user, nil
}

// broadcastProfileUpdated announces a profile change to the user's friends.
//
// The payload is built from a *copy* run through decoratePublicUserStatus, never
// from the self-decorated struct the caller is about to return. The self view
// carries StatusPreference and the invisible flag; the difference between the two
// decorations is the whole reason an invisible user's profile edit does not out
// them to every friend on their list.
func (s *Service) broadcastProfileUpdated(ctx context.Context, id uuid.UUID, user *User) {
	if s.hub == nil || user == nil {
		return
	}
	friends, err := s.getFriendsList(ctx, id)
	if err != nil {
		return
	}

	publicUser := *user
	s.decoratePublicUserStatus(&publicUser)

	profileEvent := &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload: &streamv1.ServerEvent_ProfileUpdated{
			ProfileUpdated: &streamv1.ProfileUpdated{
				UserId:      id.String(),
				DisplayName: publicUser.DisplayName,
				AvatarUrl:   publicUser.AvatarURL,
				Status:      publicUser.Status,
				Bio:         publicUser.Bio,
			},
		},
	}

	for _, friendID := range friends {
		s.hub.BroadcastToUser(friendID.String(), profileEvent)
	}
}

// UploadAvatar processes the image, writes the avatar files, records a history
// entry, and sets it as the user's current avatar. When history exceeds
// MaxAvatarHistory the oldest entry and its files are pruned first. On success it
// broadcasts a ProfileUpdated event to the caller's friends and returns the
// self-decorated user plus the new history entry.
func (s *Service) UploadAvatar(ctx context.Context, imageData []byte, filename string) (*User, *UserAvatar, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, nil, errors.Unauthorized("user not authenticated")
	}

	id, err := uuid.Parse(userID)
	if err != nil {
		return nil, nil, errors.BadRequest("invalid user id")
	}

	processed, err := ProcessAvatarImage(imageData)
	if err != nil {
		return nil, nil, errors.BadRequest(fmt.Sprintf("invalid image: %v", err))
	}

	fullRel, thumbRel, err := SaveAvatarFiles(s.storagePath, userID, processed.FullData, processed.ThumbData)
	if err != nil {
		return nil, nil, errors.Internal("failed to save avatar files", err)
	}

	fullURL := s.storageURL + "/" + fullRel
	thumbURL := s.storageURL + "/" + thumbRel

	count, err := s.repo.CountUserAvatars(ctx, id)
	if err != nil {
		return nil, nil, errors.Internal("failed to count avatars", err)
	}
	if count >= MaxAvatarHistory {
		oldest, err := s.repo.GetOldestUserAvatar(ctx, id)
		if err == nil && oldest != nil {
			DeleteAvatarFiles(s.storagePath, oldest.FullURL, oldest.ThumbnailURL)
			_ = s.repo.DeleteUserAvatar(ctx, oldest.ID)
		}
	}

	av := &UserAvatar{
		UserID:           id,
		FullURL:          fullURL,
		ThumbnailURL:     thumbURL,
		OriginalFilename: filename,
		SizeBytes:        int64(len(imageData)),
	}
	if err := s.repo.CreateUserAvatar(ctx, av); err != nil {
		return nil, nil, errors.Internal("failed to save avatar record", err)
	}

	if err := s.repo.UpdateAvatar(ctx, id, fullURL, thumbURL); err != nil {
		return nil, nil, errors.Internal("failed to update user avatar", err)
	}

	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, nil, err
	}

	s.decorateSelfUserStatus(user)
	s.broadcastProfileUpdated(ctx, id, user)

	return user, av, nil
}

// DeleteAvatar removes one of the caller's avatar history entries and its files
// after verifying ownership (Forbidden otherwise). If the deleted avatar was the
// user's current one, it falls back to the latest remaining avatar, or clears the
// avatar if none remain.
func (s *Service) DeleteAvatar(ctx context.Context, avatarID string) error {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return errors.Unauthorized("user not authenticated")
	}
	uid, err := uuid.Parse(userID)
	if err != nil {
		return errors.BadRequest("invalid user id")
	}
	avID, err := uuid.Parse(avatarID)
	if err != nil {
		return errors.BadRequest("invalid avatar id")
	}

	av, err := s.repo.GetUserAvatar(ctx, avID)
	if err != nil {
		return err
	}
	if av.UserID != uid {
		return errors.Forbidden("not your avatar")
	}

	DeleteAvatarFiles(s.storagePath, av.FullURL, av.ThumbnailURL)

	if err := s.repo.DeleteUserAvatar(ctx, avID); err != nil {
		return err
	}

	user, _ := s.repo.GetByID(ctx, uid)
	if user != nil && (user.AvatarURL == av.FullURL) {
		latest, _ := s.repo.GetLatestUserAvatar(ctx, uid)
		if latest != nil {
			_ = s.repo.UpdateAvatar(ctx, uid, latest.FullURL, latest.ThumbnailURL)
		} else {
			_ = s.repo.UpdateAvatar(ctx, uid, "", "")
		}
	}

	return nil
}

// GetAvatarHistory returns up to MaxAvatarHistory of the given user's avatars,
// newest-first; returns BadRequest for a malformed ID.
func (s *Service) GetAvatarHistory(ctx context.Context, userID string) ([]*UserAvatar, error) {
	id, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}
	return s.repo.ListUserAvatars(ctx, id, MaxAvatarHistory)
}

// UpdateStatus normalizes and persists the caller's status preference, then
// re-broadcasts their effective presence to friends and shared rooms, returning
// the self-decorated user.
func (s *Service) UpdateStatus(ctx context.Context, status string) (*User, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return nil, errors.Unauthorized("user not authenticated")
	}

	id, err := uuid.Parse(userID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	preference := NormalizeStatusPreference(status)
	column, invisible := splitStatusPreference(preference)

	if err := s.repo.UpdateStatus(ctx, id, column, invisible); err != nil {
		return nil, err
	}

	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	s.decorateSelfUserStatus(user)

	// Forced: a preference change must reach watchers even when the new
	// preference is invisible, because "went invisible" is precisely the
	// transition they need to see rendered as "went offline". Presence-driven
	// broadcasts after this point are suppressed instead. See broadcastStatus.
	if s.presence != nil {
		s.presence.Refresh(ctx, id)
	}

	return user, nil
}

// UpdatePresence records a client-reported liveness change and returns the
// caller's resulting effective status.
//
// Only StatusOnline and StatusIdle are accepted. StatusAway is rejected on
// purpose: it means "the server stopped hearing from this client", is derived
// from a dropped stream, and a client able to assert it could fake its own
// disconnect -- appearing away to everyone while still receiving every event.
// That is invisible mode without the audit trail, granted to anybody who can send
// one RPC.
//
// The returned status is the effective one, so an invisible caller sees "offline"
// here exactly as everybody else does. Returning their private preference would
// make this RPC the one place the distinction is observable, and a client that
// echoed it into a shared UI would leak it.
func (s *Service) UpdatePresence(ctx context.Context, presence string) (string, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return "", errors.Unauthorized("user not authenticated")
	}
	id, err := uuid.Parse(userID)
	if err != nil {
		return "", errors.BadRequest("invalid user id")
	}
	if s.presence == nil {
		return "", errors.Internal("presence is not configured", nil)
	}

	switch presence {
	case StatusOnline:
		err = s.presence.SetOnline(ctx, id)
	case StatusIdle:
		err = s.presence.SetIdle(ctx, id)
	default:
		return "", errors.BadRequest(`presence must be "online" or "idle"`)
	}
	if err != nil {
		return "", err
	}

	preference, err := s.repo.GetStatusPreference(ctx, id)
	if err != nil {
		preference = StatusOnline
	}
	return EffectiveStatus(preference, s.presence.GetStatus(id)), nil
}

// DeleteAccount schedules the caller's own account for deletion and returns the
// instant after which it stops being recoverable.
//
// Deletion is reversible by design. deleted_at is stamped now, so the account
// disappears immediately from every read path in the system for free -- no new
// filter anywhere -- while purge_after, GracePeriod later, is the irreversibility
// line. Logging in before that deadline cancels the whole thing, which is why there
// is no CancelDeletion RPC and no new public method on the auth interceptor.
//
// Order matters. The password is re-verified first: an unauthenticated-in-practice
// delete (a borrowed unlocked laptop, a stolen access token) is the exact attack
// this guards against, and a stolen token alone must not be enough. OAuth-only
// accounts have no password to check and skip it -- their provider session is the
// re-auth. Sessions are then killed and the live stream client dropped, so the
// caller's own tokens stop working immediately rather than at their TTL.
func (s *Service) DeleteAccount(ctx context.Context, password string) (time.Time, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return time.Time{}, errors.Unauthorized("user not authenticated")
	}
	id, err := uuid.Parse(userID)
	if err != nil {
		return time.Time{}, errors.BadRequest("invalid user id")
	}

	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return time.Time{}, err
	}

	if user.PasswordHash != nil && *user.PasswordHash != "" {
		if bcrypt.CompareHashAndPassword([]byte(*user.PasswordHash), []byte(password)) != nil {
			return time.Time{}, errors.Unauthorized("invalid credentials")
		}
	}

	purgeAfter, err := s.repo.MarkDeleted(ctx, id, GracePeriod)
	if err != nil {
		return time.Time{}, err
	}

	// The handle is captured from the pre-delete read above, because
	// InvalidateCache cannot look it up any more: its GetByID now filters the row
	// out. See InvalidateCacheFor.
	_ = s.repo.InvalidateCacheFor(ctx, id, user.Handle)

	// Best-effort teardown. Neither failure is worth undoing a deletion the user
	// asked for and the database has already committed.
	if err := s.repo.DeleteRefreshTokens(ctx, id); err != nil && s.hub != nil {
		s.hub.Logger().Warn("failed to revoke refresh tokens on account deletion",
			zap.String("user_id", userID), zap.Error(err))
	}
	if s.hub != nil {
		s.hub.RemoveClient(userID)
	}

	s.writeAudit(ctx, id, AuditAccountDeleteRequested)
	return purgeAfter, nil
}

// getFriendsList returns the IDs of the user's friends, resolving each
// friendship's ordered pair to the other participant.
func (s *Service) getFriendsList(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error) {
	query := `
		SELECT CASE WHEN user_id1 = $1 THEN user_id2 ELSE user_id1 END as friend_id
		FROM friendships WHERE user_id1 = $1 OR user_id2 = $1
	`
	rows, err := s.repo.pool.Query(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var friends []uuid.UUID
	for rows.Next() {
		var friendID uuid.UUID
		if err := rows.Scan(&friendID); err != nil {
			return nil, err
		}
		friends = append(friends, friendID)
	}
	return friends, rows.Err()
}

// SearchUsers returns public-decorated users matching query with offset-based
// pagination encoded in the opaque cursor (limit clamped to 1..100, default 50).
// It over-fetches by one to compute the next cursor, which is nil on the last page.
func (s *Service) SearchUsers(ctx context.Context, query string, limit int, cursor *string) ([]*User, *string, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}

	var offset int
	if cursor != nil && *cursor != "" {
		if _, err := fmt.Sscanf(*cursor, "%d", &offset); err != nil {
			return nil, nil, errors.BadRequest("invalid cursor")
		}
	}

	users, err := s.repo.Search(ctx, query, limit+1)
	if err != nil {
		return nil, nil, err
	}

	var nextCursor *string
	if len(users) > limit {
		users = users[:limit]
		next := fmt.Sprintf("%d", offset+limit)
		nextCursor = &next
	}

	s.decoratePublicUsersStatus(users)
	return users, nextCursor, nil
}

// ListUsersByIDs returns public-decorated users for the given string IDs,
// silently skipping any that fail to parse as UUIDs.
func (s *Service) ListUsersByIDs(ctx context.Context, userIDs []string) ([]*User, error) {
	ids := make([]uuid.UUID, 0, len(userIDs))
	for _, idStr := range userIDs {
		id, err := uuid.Parse(idStr)
		if err != nil {
			continue
		}
		ids = append(ids, id)
	}

	users, err := s.repo.ListByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	s.decoratePublicUsersStatus(users)
	return users, nil
}
