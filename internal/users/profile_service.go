package users

// Profile business logic: the banner/pronouns/birthday surface, custom status,
// and connected accounts. Kept beside service.go rather than inside it because
// the visibility rules here (who may see a birthday, whose connections are
// hidden) are the part of this package most likely to be read by somebody
// checking whether it leaks, and they should be findable in one file.

import (
	"context"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
)

// MaxDisplayNameLength caps a display name set through UpdateUserProfile.
const MaxDisplayNameLength = 100

// ProfileUpdate is a partial patch of the caller's profile. A nil field is left
// unchanged; a non-nil one is applied, including when it is empty.
//
// Pointers rather than "empty means unchanged" because the older UpdateProfile
// RPC uses that convention and it makes clearing a field impossible -- there is
// no way to erase a bio you regret. Presence is the only encoding that can
// express "set this to nothing".
type ProfileUpdate struct {
	DisplayName        *string
	Bio                *string
	Pronouns           *string
	Birthday           *Birthday
	ClearBirthday      bool
	BirthdayVisibility *string
}

// callerID returns the authenticated caller's parsed user ID.
func callerID(ctx context.Context) (uuid.UUID, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return uuid.Nil, errors.Unauthorized("user not authenticated")
	}
	id, err := uuid.Parse(userID)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid user id")
	}
	return id, nil
}

// GetProfile returns the profile of the given user as the caller is allowed to
// see it. An empty or "me" userID means the caller's own profile.
//
// The viewer's identity decides three things, and all three are resolved here
// rather than by the handler: whether the status preference is included, whether
// the birthday is included, and whether hidden connections are included. Hiding
// is done by omission -- a birthday the viewer may not see is nil, exactly like a
// birthday that was never set -- so a viewer cannot infer the existence of a
// value from its absence.
func (s *Service) GetProfile(ctx context.Context, userID string) (*Profile, error) {
	viewer, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	target := viewer
	if userID != "" && userID != "me" {
		target, err = uuid.Parse(userID)
		if err != nil {
			return nil, errors.BadRequest("invalid user id")
		}
	}

	user, err := s.repo.GetByID(ctx, target)
	if err != nil {
		return nil, err
	}

	self := target == viewer
	if self {
		s.decorateSelfUserStatus(user)
	} else {
		s.decoratePublicUserStatus(user)
	}

	profile := &Profile{
		User:         user,
		CustomStatus: user.ActiveCustomStatus(time.Now()),
		Self:         self,
	}

	visibility := NormalizeBirthdayVisibility(user.BirthdayVisibility)
	if self {
		profile.BirthdayVisibility = visibility
	}

	visible, err := s.birthdayVisibleTo(ctx, viewer, target, visibility, self)
	if err != nil {
		return nil, err
	}
	if visible {
		profile.Birthday = user.BirthdayOf()
	}

	connections, err := s.repo.ListConnections(ctx, target, !self)
	if err != nil {
		return nil, err
	}
	profile.Connections = connections

	return profile, nil
}

// birthdayVisibleTo resolves whether viewer may see target's birthday under the
// given visibility level.
//
// The friends level costs one extra query and is only run when it is actually the
// configured level, so the common private/public cases stay free.
func (s *Service) birthdayVisibleTo(ctx context.Context, viewer, target uuid.UUID, visibility string, self bool) (bool, error) {
	if self {
		return true, nil
	}
	switch visibility {
	case BirthdayPublic:
		return true, nil
	case BirthdayFriends:
		return s.repo.AreFriends(ctx, viewer, target)
	default:
		return false, nil
	}
}

// UpdateUserProfile applies a partial patch to the caller's profile and returns
// the resulting self-view. On success it announces the change to the caller's
// friends, matching UpdateProfile.
func (s *Service) UpdateUserProfile(ctx context.Context, in ProfileUpdate) (*Profile, error) {
	id, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	user, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}

	if in.DisplayName != nil {
		name := strings.TrimSpace(*in.DisplayName)
		if name == "" {
			return nil, errors.BadRequest("display_name cannot be empty")
		}
		if len([]rune(name)) > MaxDisplayNameLength {
			return nil, errors.BadRequest("display_name is too long")
		}
		user.DisplayName = name
	}
	if in.Bio != nil {
		bio, err := validateProfileText("bio", *in.Bio, MaxBioLength)
		if err != nil {
			return nil, err
		}
		user.Bio = bio
	}
	if in.Pronouns != nil {
		pronouns, err := validateProfileText("pronouns", *in.Pronouns, MaxPronounsLength)
		if err != nil {
			return nil, err
		}
		user.Pronouns = pronouns
	}
	if in.BirthdayVisibility != nil {
		user.BirthdayVisibility = NormalizeBirthdayVisibility(*in.BirthdayVisibility)
	}

	// ClearBirthday wins over Birthday: a request carrying both is contradictory,
	// and erasing is the interpretation that cannot surprise the user by
	// publishing a date they meant to remove.
	switch {
	case in.ClearBirthday:
		user.BirthdayMonth, user.BirthdayDay, user.BirthdayYear = nil, nil, nil
	case in.Birthday != nil:
		if err := in.Birthday.Validate(); err != nil {
			return nil, err
		}
		month, day := int16(in.Birthday.Month), int16(in.Birthday.Day)
		user.BirthdayMonth, user.BirthdayDay = &month, &day
		user.BirthdayYear = nil
		if in.Birthday.HasYear() {
			year := int16(in.Birthday.Year)
			user.BirthdayYear = &year
		}
	}

	if err := s.repo.UpdateProfileDetails(ctx, user); err != nil {
		return nil, err
	}

	fresh, err := s.repo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	s.decorateSelfUserStatus(fresh)
	s.broadcastProfileUpdated(ctx, id, fresh)

	return s.selfProfile(ctx, fresh)
}

// selfProfile assembles the owner's own view of an already-decorated user,
// including every field the owner is allowed to see.
func (s *Service) selfProfile(ctx context.Context, user *User) (*Profile, error) {
	connections, err := s.repo.ListConnections(ctx, user.ID, false)
	if err != nil {
		return nil, err
	}
	return &Profile{
		User:               user,
		Birthday:           user.BirthdayOf(),
		CustomStatus:       user.ActiveCustomStatus(time.Now()),
		Connections:        connections,
		Self:               true,
		BirthdayVisibility: NormalizeBirthdayVisibility(user.BirthdayVisibility),
	}, nil
}

// UploadBanner processes and stores a new profile banner for the caller,
// returning its public URL. The previously stored banner file is unlinked.
//
// The database write happens before the old file is removed, and the old URL
// comes back from that write rather than from a preceding read (see
// Repository.UpdateBanner). If the unlink then fails, the result is an orphaned
// file, which is recoverable; the reverse order risks deleting the file a
// concurrent request just made current, which is not.
func (s *Service) UploadBanner(ctx context.Context, imageData []byte, filename string) (string, error) {
	id, err := callerID(ctx)
	if err != nil {
		return "", err
	}
	if len(imageData) == 0 {
		return "", errors.BadRequest("image_data is required")
	}

	processed, err := ProcessBannerImage(imageData)
	if err != nil {
		return "", errors.BadRequest("invalid image: " + err.Error())
	}

	rel, err := SaveBannerFile(s.storagePath, id.String(), processed)
	if err != nil {
		return "", errors.Internal("failed to save banner file", err)
	}
	bannerURL := s.storageURL + "/" + rel

	previous, err := s.repo.UpdateBanner(ctx, id, bannerURL)
	if err != nil {
		// The row was not updated, so nothing references the file just written.
		DeleteBannerFile(s.storagePath, rel)
		return "", err
	}
	s.unlinkBanner(previous)

	return bannerURL, nil
}

// DeleteBanner clears the caller's banner and unlinks its file.
func (s *Service) DeleteBanner(ctx context.Context) error {
	id, err := callerID(ctx)
	if err != nil {
		return err
	}
	previous, err := s.repo.UpdateBanner(ctx, id, "")
	if err != nil {
		return err
	}
	s.unlinkBanner(previous)
	return nil
}

// unlinkBanner best-effort removes a stored banner given its public URL, skipping
// URLs that do not sit under the configured storage base (a foreign URL would
// otherwise be turned into a plausible-looking local path that removes nothing
// and reports nothing).
func (s *Service) unlinkBanner(bannerURL string) {
	if bannerURL == "" || s.storagePath == "" {
		return
	}
	if rel, ok := relativeStoragePath(s.storageURL, bannerURL); ok {
		DeleteBannerFile(s.storagePath, rel)
	}
}

// SetCustomStatus sets the caller's custom status line, returning the stored
// value. expiresAt is optional and must be in the future when supplied.
//
// Nothing sweeps expired statuses; they simply stop being returned. See
// User.ActiveCustomStatus for why that is the right trade here rather than a
// background ticker.
func (s *Service) SetCustomStatus(ctx context.Context, text, emoji string, expiresAt *time.Time) (*CustomStatus, error) {
	id, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	text, err = validateProfileText("text", text, MaxCustomStatusLength)
	if err != nil {
		return nil, err
	}
	emoji, err = validateProfileText("emoji", emoji, MaxCustomStatusEmojiLength)
	if err != nil {
		return nil, err
	}
	if text == "" && emoji == "" {
		return nil, errors.BadRequest("custom status requires text or an emoji; use ClearCustomStatus to remove it")
	}

	now := time.Now()
	if expiresAt != nil {
		if !expiresAt.After(now) {
			return nil, errors.BadRequest("expires_at must be in the future")
		}
		if expiresAt.After(now.Add(MaxCustomStatusTTL)) {
			return nil, errors.BadRequest("expires_at is too far in the future")
		}
	}

	if err := s.repo.SetCustomStatus(ctx, id, text, emoji, expiresAt); err != nil {
		return nil, err
	}
	return &CustomStatus{Text: text, Emoji: emoji, ExpiresAt: expiresAt}, nil
}

// ClearCustomStatus removes the caller's custom status.
func (s *Service) ClearCustomStatus(ctx context.Context) error {
	id, err := callerID(ctx)
	if err != nil {
		return err
	}
	return s.repo.SetCustomStatus(ctx, id, "", "", nil)
}

// ListConnections returns a user's linked external accounts. Hidden connections
// are included only when the caller is the owner; for anybody else the filter is
// applied by the query, not here.
func (s *Service) ListConnections(ctx context.Context, userID string) ([]*Connection, error) {
	viewer, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	target := viewer
	if userID != "" && userID != "me" {
		target, err = uuid.Parse(userID)
		if err != nil {
			return nil, errors.BadRequest("invalid user id")
		}
	}
	return s.repo.ListConnections(ctx, target, target != viewer)
}

// AddConnection links an external account to the caller's profile, enforcing
// MaxConnectionsPerUser. Re-submitting an already-linked (provider, external id)
// pair updates it in place rather than failing, so a client retrying after a
// failed OAuth round trip does not get a spurious conflict.
//
// The connection is unverified: nothing here performs a handshake with the
// provider, so the value is self-asserted and clients must present it as such.
func (s *Service) AddConnection(ctx context.Context, c *Connection) (*Connection, error) {
	id, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateConnection(c); err != nil {
		return nil, err
	}

	count, err := s.repo.CountConnections(ctx, id)
	if err != nil {
		return nil, err
	}
	if count >= MaxConnectionsPerUser {
		return nil, errors.BadRequest("too many connections")
	}

	c.UserID = id
	c.Verified = false
	if err := s.repo.CreateConnection(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// UpdateConnection patches one of the caller's connections. Nil arguments are
// left unchanged. Ownership is enforced by the update itself, so passing another
// user's connection ID is a NotFound rather than an edit.
func (s *Service) UpdateConnection(ctx context.Context, connectionID string, visible *bool, displayName, profileURL *string) (*Connection, error) {
	id, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	cid, err := uuid.Parse(connectionID)
	if err != nil {
		return nil, errors.BadRequest("invalid connection id")
	}

	current, err := s.repo.GetConnection(ctx, cid)
	if err != nil {
		return nil, err
	}
	if current.UserID != id {
		// NotFound, not Forbidden: "this exists but is not yours" confirms the
		// existence of another user's connection to anybody probing IDs.
		return nil, errors.NotFound("connection not found")
	}

	if visible != nil {
		current.Visible = *visible
	}
	if displayName != nil {
		name, err := validateProfileText("display_name", *displayName, MaxConnectionFieldLength)
		if err != nil {
			return nil, err
		}
		current.DisplayName = name
	}
	if profileURL != nil {
		link, err := validateProfileURL(*profileURL)
		if err != nil {
			return nil, err
		}
		current.ProfileURL = link
	}

	if err := s.repo.UpdateConnection(ctx, current); err != nil {
		return nil, err
	}
	return current, nil
}

// DeleteConnection unlinks one of the caller's external accounts.
func (s *Service) DeleteConnection(ctx context.Context, connectionID string) error {
	id, err := callerID(ctx)
	if err != nil {
		return err
	}
	cid, err := uuid.Parse(connectionID)
	if err != nil {
		return errors.BadRequest("invalid connection id")
	}
	return s.repo.DeleteConnection(ctx, id, cid)
}
