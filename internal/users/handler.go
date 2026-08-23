package users

import (
	"context"
	"time"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	usersv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/users/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Handler is the gRPC UsersService server; it validates requests and delegates to
// Service, translating domain errors into gRPC status errors.
type Handler struct {
	usersv1.UnimplementedUsersServiceServer
	service *Service
}

// NewHandler returns a Handler backed by the given Service.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// GetSelf returns the authenticated caller's own user, decorated with self-only
// fields such as their status preference.
func (h *Handler) GetSelf(ctx context.Context, req *usersv1.GetSelfRequest) (*commonv1.User, error) {
	user, err := h.service.GetSelf(ctx)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoUser(user), nil
}

// DeleteAccount schedules the caller's own account for deletion and returns the
// instant after which it can no longer be recovered.
//
// There is no target-user parameter and there never should be: this is the
// self-serve path. Administrative removal of somebody else's account is a different
// action with a different permission, and giving this RPC a user_id would make the
// two indistinguishable at the wire.
func (h *Handler) DeleteAccount(ctx context.Context, req *usersv1.DeleteAccountRequest) (*usersv1.DeleteAccountResponse, error) {
	purgeAfter, err := h.service.DeleteAccount(ctx, req.GetPassword())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.DeleteAccountResponse{PurgeAfter: timestamppb.New(purgeAfter)}, nil
}

// GetUser returns a public view of the user by ID; it errors if user_id is empty.
func (h *Handler) GetUser(ctx context.Context, req *usersv1.GetUserRequest) (*commonv1.User, error) {
	if req.UserId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("user_id is required"))
	}
	user, err := h.service.GetUser(ctx, req.UserId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoUser(user), nil
}

// GetUserByHandle returns a public view of the user with the given handle; it
// errors if handle is empty.
func (h *Handler) GetUserByHandle(ctx context.Context, req *usersv1.GetUserByHandleRequest) (*commonv1.User, error) {
	if req.Handle == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("handle is required"))
	}
	user, err := h.service.GetUserByHandle(ctx, req.Handle)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoUser(user), nil
}

// UpdateProfile updates the caller's display name, avatar URL, and bio (empty
// fields are left unchanged) and returns the updated user.
func (h *Handler) UpdateProfile(ctx context.Context, req *usersv1.UpdateProfileRequest) (*commonv1.User, error) {
	user, err := h.service.UpdateProfile(ctx, req.DisplayName, req.AvatarUrl, req.Bio)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoUser(user), nil
}

// UpdateStatus sets the caller's status preference and returns the updated user
// with the resulting effective status.
func (h *Handler) UpdateStatus(ctx context.Context, req *usersv1.UpdateStatusRequest) (*commonv1.User, error) {
	user, err := h.service.UpdateStatus(ctx, req.Status)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoUser(user), nil
}

// SearchUsers returns users matching the query with cursor-based pagination
// (default limit 50 when unset). It errors if query is empty.
func (h *Handler) SearchUsers(ctx context.Context, req *usersv1.SearchUsersRequest) (*usersv1.SearchUsersResponse, error) {
	if req.Query == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("query is required"))
	}
	limit := int(req.Limit)
	if limit <= 0 {
		limit = 50
	}
	var cursor *string
	if req.Cursor != "" {
		cursor = &req.Cursor
	}
	users, nextCursor, err := h.service.SearchUsers(ctx, req.Query, limit, cursor)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	protoUsers := make([]*commonv1.User, len(users))
	for i, user := range users {
		protoUsers[i] = toProtoUser(user)
	}
	hasMore := nextCursor != nil
	nextCursorStr := ""
	if nextCursor != nil {
		nextCursorStr = *nextCursor
	}
	return &usersv1.SearchUsersResponse{
		Users:      protoUsers,
		NextCursor: nextCursorStr,
		HasMore:    hasMore,
	}, nil
}

// ListUsersByIDs returns public views for the requested user IDs, returning an
// empty list when none are given.
func (h *Handler) ListUsersByIDs(ctx context.Context, req *usersv1.ListUsersByIDsRequest) (*usersv1.ListUsersByIDsResponse, error) {
	if len(req.UserIds) == 0 {
		return &usersv1.ListUsersByIDsResponse{Users: []*commonv1.User{}}, nil
	}
	users, err := h.service.ListUsersByIDs(ctx, req.UserIds)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	protoUsers := make([]*commonv1.User, len(users))
	for i, user := range users {
		protoUsers[i] = toProtoUser(user)
	}
	return &usersv1.ListUsersByIDsResponse{Users: protoUsers}, nil
}

// UploadAvatar processes and stores the caller's new avatar, returning the new
// avatar/thumbnail URLs and the history entry. It errors if image_data is empty.
func (h *Handler) UploadAvatar(ctx context.Context, req *usersv1.UploadAvatarRequest) (*usersv1.UploadAvatarResponse, error) {
	if len(req.ImageData) == 0 {
		return nil, errors.ToGRPCError(errors.BadRequest("image_data is required"))
	}
	user, av, err := h.service.UploadAvatar(ctx, req.ImageData, req.Filename)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.UploadAvatarResponse{
		AvatarUrl:    user.AvatarURL,
		ThumbnailUrl: user.AvatarThumbnailURL,
		Avatar:       toProtoAvatarEntry(av),
	}, nil
}

// DeleteAvatar removes one of the caller's avatar history entries by ID; it errors
// if avatar_id is empty.
func (h *Handler) DeleteAvatar(ctx context.Context, req *usersv1.DeleteAvatarRequest) (*usersv1.DeleteAvatarResponse, error) {
	if req.AvatarId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("avatar_id is required"))
	}
	if err := h.service.DeleteAvatar(ctx, req.AvatarId); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.DeleteAvatarResponse{}, nil
}

// GetAvatarHistory returns the recent avatars for the given user; it errors if
// user_id is empty.
func (h *Handler) GetAvatarHistory(ctx context.Context, req *usersv1.GetAvatarHistoryRequest) (*usersv1.GetAvatarHistoryResponse, error) {
	if req.UserId == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("user_id is required"))
	}
	avatars, err := h.service.GetAvatarHistory(ctx, req.UserId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	proto := make([]*commonv1.AvatarEntry, len(avatars))
	for i, av := range avatars {
		proto[i] = toProtoAvatarEntry(av)
	}
	return &usersv1.GetAvatarHistoryResponse{Avatars: proto}, nil
}

// UpdatePresence records a client-reported liveness change ("online" or "idle")
// and returns the caller's resulting effective status.
func (h *Handler) UpdatePresence(ctx context.Context, req *usersv1.UpdatePresenceRequest) (*usersv1.UpdatePresenceResponse, error) {
	status, err := h.service.UpdatePresence(ctx, req.GetPresence())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.UpdatePresenceResponse{Status: status}, nil
}

// GetUserProfile returns the given user's profile as the caller may see it; it
// errors if user_id is empty.
func (h *Handler) GetUserProfile(ctx context.Context, req *usersv1.GetUserProfileRequest) (*usersv1.UserProfile, error) {
	if req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("user_id is required"))
	}
	profile, err := h.service.GetProfile(ctx, req.GetUserId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoProfile(profile), nil
}

// GetSelfProfile returns the caller's own profile, including the fields nobody
// else may see.
func (h *Handler) GetSelfProfile(ctx context.Context, req *usersv1.GetSelfProfileRequest) (*usersv1.UserProfile, error) {
	profile, err := h.service.GetProfile(ctx, "")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoProfile(profile), nil
}

// UpdateUserProfile patches the caller's profile. Absent fields are left
// unchanged; present ones are applied even when empty, which is how a field is
// cleared.
func (h *Handler) UpdateUserProfile(ctx context.Context, req *usersv1.UpdateUserProfileRequest) (*usersv1.UserProfile, error) {
	update := ProfileUpdate{
		DisplayName:        req.DisplayName,
		Bio:                req.Bio,
		Pronouns:           req.Pronouns,
		BirthdayVisibility: req.BirthdayVisibility,
		ClearBirthday:      req.GetClearBirthday(),
	}
	if b := req.GetBirthday(); b != nil {
		update.Birthday = &Birthday{
			Month: int(b.GetMonth()),
			Day:   int(b.GetDay()),
			Year:  int(b.GetYear()),
		}
	}
	profile, err := h.service.UpdateUserProfile(ctx, update)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoProfile(profile), nil
}

// UploadBanner stores the caller's new profile banner and returns its URL. It
// errors if image_data is empty.
func (h *Handler) UploadBanner(ctx context.Context, req *usersv1.UploadBannerRequest) (*usersv1.UploadBannerResponse, error) {
	url, err := h.service.UploadBanner(ctx, req.GetImageData(), req.GetFilename())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.UploadBannerResponse{BannerUrl: url}, nil
}

// DeleteBanner removes the caller's profile banner.
func (h *Handler) DeleteBanner(ctx context.Context, req *usersv1.DeleteBannerRequest) (*usersv1.DeleteBannerResponse, error) {
	if err := h.service.DeleteBanner(ctx); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.DeleteBannerResponse{}, nil
}

// SetCustomStatus sets the caller's custom status line.
func (h *Handler) SetCustomStatus(ctx context.Context, req *usersv1.SetCustomStatusRequest) (*usersv1.CustomStatus, error) {
	var expiresAt *time.Time
	if ts := req.GetExpiresAt(); ts != nil {
		t := ts.AsTime()
		expiresAt = &t
	}
	status, err := h.service.SetCustomStatus(ctx, req.GetText(), req.GetEmoji(), expiresAt)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoCustomStatus(status), nil
}

// ClearCustomStatus removes the caller's custom status line.
func (h *Handler) ClearCustomStatus(ctx context.Context, req *usersv1.ClearCustomStatusRequest) (*usersv1.ClearCustomStatusResponse, error) {
	if err := h.service.ClearCustomStatus(ctx); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.ClearCustomStatusResponse{}, nil
}

// ListConnections returns a user's linked external accounts; hidden ones are
// included only when the caller is the owner.
func (h *Handler) ListConnections(ctx context.Context, req *usersv1.ListConnectionsRequest) (*usersv1.ListConnectionsResponse, error) {
	if req.GetUserId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("user_id is required"))
	}
	connections, err := h.service.ListConnections(ctx, req.GetUserId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.ListConnectionsResponse{Connections: toProtoConnections(connections)}, nil
}

// AddConnection links an external account to the caller's profile.
func (h *Handler) AddConnection(ctx context.Context, req *usersv1.AddConnectionRequest) (*usersv1.UserConnection, error) {
	conn, err := h.service.AddConnection(ctx, &Connection{
		Provider:    req.GetProvider(),
		ExternalID:  req.GetExternalId(),
		DisplayName: req.GetDisplayName(),
		ProfileURL:  req.GetProfileUrl(),
		Visible:     req.GetVisible(),
	})
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoConnection(conn), nil
}

// UpdateConnection patches one of the caller's connections; absent fields are
// left unchanged.
func (h *Handler) UpdateConnection(ctx context.Context, req *usersv1.UpdateConnectionRequest) (*usersv1.UserConnection, error) {
	if req.GetConnectionId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("connection_id is required"))
	}
	conn, err := h.service.UpdateConnection(ctx, req.GetConnectionId(), req.Visible, req.DisplayName, req.ProfileUrl)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoConnection(conn), nil
}

// DeleteConnection unlinks one of the caller's external accounts.
func (h *Handler) DeleteConnection(ctx context.Context, req *usersv1.DeleteConnectionRequest) (*usersv1.DeleteConnectionResponse, error) {
	if req.GetConnectionId() == "" {
		return nil, errors.ToGRPCError(errors.BadRequest("connection_id is required"))
	}
	if err := h.service.DeleteConnection(ctx, req.GetConnectionId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &usersv1.DeleteConnectionResponse{}, nil
}

// toProtoProfile maps an already-filtered domain Profile to its protobuf form.
//
// It performs no visibility decisions of its own: Profile arrives with hidden
// fields already removed (see Service.GetProfile), so this is a pure translation.
// Keeping the two apart is what makes the filtering auditable in one place rather
// than spread across a mapping function that also has to be read for policy.
func toProtoProfile(p *Profile) *usersv1.UserProfile {
	if p == nil || p.User == nil {
		return &usersv1.UserProfile{}
	}
	u := p.User
	out := &usersv1.UserProfile{
		UserId:             u.ID.String(),
		Handle:             u.Handle,
		DisplayName:        u.DisplayName,
		AvatarUrl:          u.AvatarURL,
		AvatarThumbnailUrl: u.AvatarThumbnailURL,
		BannerUrl:          u.BannerURL,
		Bio:                u.Bio,
		Pronouns:           u.Pronouns,
		BirthdayVisibility: p.BirthdayVisibility,
		Status:             u.Status,
		StatusPreference:   u.StatusPreference,
		CreatedAt:          timestamppb.New(u.CreatedAt),
		Connections:        toProtoConnections(p.Connections),
	}
	if p.Birthday != nil {
		out.Birthday = &usersv1.Birthday{
			Month: int32(p.Birthday.Month),
			Day:   int32(p.Birthday.Day),
			Year:  int32(p.Birthday.Year),
		}
	}
	if p.CustomStatus != nil {
		out.CustomStatus = toProtoCustomStatus(p.CustomStatus)
	}
	return out
}

// toProtoCustomStatus maps a domain CustomStatus to protobuf, leaving expires_at
// unset when the status does not expire.
func toProtoCustomStatus(c *CustomStatus) *usersv1.CustomStatus {
	if c == nil {
		return &usersv1.CustomStatus{}
	}
	out := &usersv1.CustomStatus{Text: c.Text, Emoji: c.Emoji}
	if c.ExpiresAt != nil {
		out.ExpiresAt = timestamppb.New(*c.ExpiresAt)
	}
	return out
}

// toProtoConnection maps a domain Connection to protobuf.
func toProtoConnection(c *Connection) *usersv1.UserConnection {
	if c == nil {
		return &usersv1.UserConnection{}
	}
	return &usersv1.UserConnection{
		Id:          c.ID.String(),
		Provider:    c.Provider,
		ExternalId:  c.ExternalID,
		DisplayName: c.DisplayName,
		ProfileUrl:  c.ProfileURL,
		Verified:    c.Verified,
		Visible:     c.Visible,
		CreatedAt:   timestamppb.New(c.CreatedAt),
	}
}

// toProtoConnections maps a slice of connections, returning an empty (non-nil)
// slice so a client sees [] rather than null.
func toProtoConnections(in []*Connection) []*usersv1.UserConnection {
	out := make([]*usersv1.UserConnection, 0, len(in))
	for _, c := range in {
		out = append(out, toProtoConnection(c))
	}
	return out
}

// toProtoUser maps a domain User to its protobuf representation, omitting bio when empty.
func toProtoUser(user *User) *commonv1.User {
	proto := &commonv1.User{
		Id:                 user.ID.String(),
		Handle:             user.Handle,
		DisplayName:        user.DisplayName,
		AvatarUrl:          user.AvatarURL,
		AvatarThumbnailUrl: user.AvatarThumbnailURL,
		CreatedAt:          timestamppb.New(user.CreatedAt),
		Status:             user.Status,
		StatusPreference:   user.StatusPreference,
	}
	if user.Bio != "" {
		proto.Bio = user.Bio
	}
	return proto
}

// toProtoAvatarEntry maps a domain UserAvatar to its protobuf AvatarEntry.
func toProtoAvatarEntry(av *UserAvatar) *commonv1.AvatarEntry {
	return &commonv1.AvatarEntry{
		Id:               av.ID.String(),
		UserId:           av.UserID.String(),
		FullUrl:          av.FullURL,
		ThumbnailUrl:     av.ThumbnailURL,
		OriginalFilename: av.OriginalFilename,
		CreatedAt:        timestamppb.New(av.CreatedAt),
	}
}
