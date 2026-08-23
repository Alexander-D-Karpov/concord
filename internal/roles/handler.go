package roles

import (
	"context"
	"strconv"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	rolesv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/roles/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Handler is the RolesService gRPC server: a translation layer over Service. It
// unwraps optional fields and maps domain types to the wire; every
// authorization decision — permissions, hierarchy, escalation — lives in the
// service, where it can be tested without gRPC.
type Handler struct {
	rolesv1.UnimplementedRolesServiceServer
	service   *Service
	reactions *ReactionRoleService
}

// NewHandler constructs the RolesService handler.
//
// It builds its own ReactionRoleService rather than taking one, so that adding
// the reaction-role RPCs costs the composition root no new wiring. That is safe
// because the type holds no state of its own — it is a view over the Service
// passed here — and the composition root is free to construct another for the
// chat reaction hook.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service, reactions: NewReactionRoleService(service)}
}

// Handler implements the full generated service interface. The assertion lives
// here rather than at the registration call site so a proto change that adds an
// RPC breaks this package's build, not the composition root's.
var _ rolesv1.RolesServiceServer = (*Handler)(nil)

// ListRoles handles the ListRoles RPC.
func (h *Handler) ListRoles(ctx context.Context, req *rolesv1.ListRolesRequest) (*rolesv1.ListRolesResponse, error) {
	roles, err := h.service.ListRoles(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &rolesv1.ListRolesResponse{Roles: toProtoRoles(roles)}, nil
}

// CreateRole handles the CreateRole RPC.
func (h *Handler) CreateRole(ctx context.Context, req *rolesv1.CreateRoleRequest) (*commonv1.GuildRole, error) {
	role, err := h.service.CreateRole(
		ctx,
		req.GetGuildId(),
		req.GetName(),
		req.GetColor(),
		req.GetPermissions(),
		req.GetHoist(),
		req.GetMentionable(),
		req.GetPosition(),
	)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoRole(role), nil
}

// UpdateRole handles the UpdateRole RPC. Each editable field arrives as an
// optional wrapper; only a present wrapper becomes a non-nil pointer, so an
// absent field is left unchanged rather than reset to its zero value.
func (h *Handler) UpdateRole(ctx context.Context, req *rolesv1.UpdateRoleRequest) (*commonv1.GuildRole, error) {
	role, err := h.service.UpdateRole(
		ctx,
		req.GetGuildId(),
		req.GetRoleId(),
		stringWrapper(req.GetName()),
		int32Wrapper(req.GetColor()),
		stringWrapper(req.GetPermissions()),
		boolWrapper(req.GetHoist()),
		boolWrapper(req.GetMentionable()),
	)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoRole(role), nil
}

// DeleteRole handles the DeleteRole RPC.
func (h *Handler) DeleteRole(ctx context.Context, req *rolesv1.DeleteRoleRequest) (*rolesv1.EmptyResponse, error) {
	if err := h.service.DeleteRole(ctx, req.GetGuildId(), req.GetRoleId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &rolesv1.EmptyResponse{}, nil
}

// ReorderRoles handles the ReorderRoles RPC, returning the guild's roles in
// their new order so a client does not have to re-list them.
func (h *Handler) ReorderRoles(ctx context.Context, req *rolesv1.ReorderRolesRequest) (*rolesv1.ListRolesResponse, error) {
	roles, err := h.service.ReorderRoles(ctx, req.GetGuildId(), req.GetRoleIds())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &rolesv1.ListRolesResponse{Roles: toProtoRoles(roles)}, nil
}

// AddMemberRole handles the AddMemberRole RPC.
func (h *Handler) AddMemberRole(ctx context.Context, req *rolesv1.AddMemberRoleRequest) (*commonv1.GuildMember, error) {
	member, err := h.service.AddMemberRole(ctx, req.GetGuildId(), req.GetUserId(), req.GetRoleId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoMember(member), nil
}

// RemoveMemberRole handles the RemoveMemberRole RPC.
func (h *Handler) RemoveMemberRole(ctx context.Context, req *rolesv1.RemoveMemberRoleRequest) (*commonv1.GuildMember, error) {
	member, err := h.service.RemoveMemberRole(ctx, req.GetGuildId(), req.GetUserId(), req.GetRoleId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoMember(member), nil
}

// ListChannelOverwrites handles the ListChannelOverwrites RPC.
func (h *Handler) ListChannelOverwrites(
	ctx context.Context,
	req *rolesv1.ListChannelOverwritesRequest,
) (*rolesv1.ListChannelOverwritesResponse, error) {
	overwrites, err := h.service.ListChannelOverwrites(ctx, req.GetChannelId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	out := make([]*commonv1.ChannelOverwrite, len(overwrites))
	for i := range overwrites {
		out[i] = toProtoOverwrite(&overwrites[i])
	}
	return &rolesv1.ListChannelOverwritesResponse{Overwrites: out}, nil
}

// SetChannelOverwrite handles the SetChannelOverwrite RPC.
func (h *Handler) SetChannelOverwrite(
	ctx context.Context,
	req *rolesv1.SetChannelOverwriteRequest,
) (*commonv1.ChannelOverwrite, error) {
	o, err := h.service.SetChannelOverwrite(
		ctx,
		req.GetChannelId(),
		req.GetTargetId(),
		req.GetTargetType(),
		req.GetAllow(),
		req.GetDeny(),
	)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoOverwrite(o), nil
}

// DeleteChannelOverwrite handles the DeleteChannelOverwrite RPC.
func (h *Handler) DeleteChannelOverwrite(
	ctx context.Context,
	req *rolesv1.DeleteChannelOverwriteRequest,
) (*rolesv1.EmptyResponse, error) {
	err := h.service.DeleteChannelOverwrite(ctx, req.GetChannelId(), req.GetTargetId(), req.GetTargetType())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &rolesv1.EmptyResponse{}, nil
}

// ListPermissionDefinitions handles the ListPermissionDefinitions RPC, returning
// the server's permission catalog so an admin UI cannot drift from the server's
// bit allocation.
func (h *Handler) ListPermissionDefinitions(
	_ context.Context,
	_ *rolesv1.ListPermissionDefinitionsRequest,
) (*rolesv1.ListPermissionDefinitionsResponse, error) {
	defs := ListPermissionDefinitions()
	out := make([]*rolesv1.PermissionDefinition, len(defs))
	for i, d := range defs {
		out[i] = &rolesv1.PermissionDefinition{
			Bit:   d.Bit.String(),
			Name:  d.Name,
			Group: d.Group,
		}
	}
	return &rolesv1.ListPermissionDefinitionsResponse{Permissions: out}, nil
}

// ConfigureReactionRole handles the ConfigureReactionRole RPC.
func (h *Handler) ConfigureReactionRole(
	ctx context.Context,
	req *rolesv1.ConfigureReactionRoleRequest,
) (*rolesv1.ReactionRoleBinding, error) {
	b, err := h.reactions.ConfigureReactionRole(
		ctx,
		req.GetChannelId(),
		req.GetMessageId(),
		req.GetEmoji(),
		req.GetRoleId(),
		req.GetMode(),
		req.GetGroupKey(),
	)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoBinding(b), nil
}

// DeleteReactionRole handles the DeleteReactionRole RPC.
func (h *Handler) DeleteReactionRole(
	ctx context.Context,
	req *rolesv1.DeleteReactionRoleRequest,
) (*rolesv1.EmptyResponse, error) {
	if err := h.reactions.DeleteReactionRole(ctx, req.GetBindingId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &rolesv1.EmptyResponse{}, nil
}

// ListReactionRoles handles the ListReactionRoles RPC.
func (h *Handler) ListReactionRoles(
	ctx context.Context,
	req *rolesv1.ListReactionRolesRequest,
) (*rolesv1.ListReactionRolesResponse, error) {
	bindings, err := h.reactions.ListReactionRoles(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	out := make([]*rolesv1.ReactionRoleBinding, len(bindings))
	for i := range bindings {
		out[i] = toProtoBinding(&bindings[i])
	}
	return &rolesv1.ListReactionRolesResponse{Bindings: out}, nil
}

// toProtoBinding converts a reaction-role binding to the wire message. The
// message id goes out as a decimal string for the same reason a permission
// bitfield does: it is 64 bits wide and a JSON number would lose precision.
func toProtoBinding(b *ReactionRoleBinding) *rolesv1.ReactionRoleBinding {
	out := &rolesv1.ReactionRoleBinding{
		Id:        b.ID.String(),
		GuildId:   b.GuildID.String(),
		ChannelId: b.ChannelID.String(),
		MessageId: strconv.FormatInt(b.MessageID, 10),
		Emoji:     b.Emoji,
		RoleId:    b.RoleID.String(),
		Mode:      b.Mode,
		GroupKey:  b.GroupKey,
		CreatedAt: timestamppb.New(b.CreatedAt),
	}
	if b.ConfiguredBy != nil {
		out.ConfiguredBy = b.ConfiguredBy.String()
	}
	return out
}

// toProtoRole converts a stored role to the wire message. The bitfield goes out
// as a decimal string, never a JSON number: it is 63 bits wide and a float64
// round-trip would silently corrupt anything above 2^53.
func toProtoRole(r *perms.Role) *commonv1.GuildRole {
	return &commonv1.GuildRole{
		Id:          r.ID.String(),
		GuildId:     r.GuildID.String(),
		Name:        r.Name,
		Color:       r.Color,
		Position:    r.Position,
		Permissions: r.Permissions.String(),
		Hoist:       r.Hoist,
		Mentionable: r.Mentionable,
		Managed:     r.Managed,
		IsDefault:   r.IsDefault,
	}
}

// toProtoRoles converts a role slice, preserving the repository's ordering
// (strongest first).
func toProtoRoles(roles []perms.Role) []*commonv1.GuildRole {
	out := make([]*commonv1.GuildRole, len(roles))
	for i := range roles {
		out[i] = toProtoRole(&roles[i])
	}
	return out
}

// toProtoOverwrite converts a stored overwrite to the wire message.
func toProtoOverwrite(o *perms.Overwrite) *commonv1.ChannelOverwrite {
	return &commonv1.ChannelOverwrite{
		ChannelId:  o.ChannelID.String(),
		TargetId:   o.TargetID.String(),
		TargetType: o.TargetType,
		Allow:      o.Allow.String(),
		Deny:       o.Deny.String(),
	}
}

// toProtoMember converts the membership projection to the wire message.
//
// Permissions is populated because only a holder of ManageRoles can reach the
// RPCs that return a Member. TimeoutUntil stays nil when unset rather than
// becoming the zero timestamp, so a client can tell "not timed out" from "timed
// out at the epoch".
func toProtoMember(m *Member) *commonv1.GuildMember {
	roleIDs := make([]string, len(m.RoleIDs))
	for i, id := range m.RoleIDs {
		roleIDs[i] = id.String()
	}

	pm := &commonv1.GuildMember{
		GuildId:     m.GuildID.String(),
		UserId:      m.UserID.String(),
		Nickname:    derefString(m.Nickname),
		AvatarUrl:   derefString(m.AvatarURL),
		JoinedAt:    timestamppb.New(m.JoinedAt),
		Status:      m.Status,
		RoleIds:     roleIDs,
		Permissions: m.Permissions.String(),
	}
	if m.TimeoutUntil != nil {
		pm.TimeoutUntil = timestamppb.New(*m.TimeoutUntil)
	}
	return pm
}

// stringWrapper unwraps an optional StringValue, preserving the difference
// between "absent" (nil) and "present but empty" — the distinction is the whole
// reason these fields are wrappers rather than bare strings.
func stringWrapper(w *wrapperspb.StringValue) *string {
	if w == nil {
		return nil
	}
	v := w.GetValue()
	return &v
}

// int32Wrapper unwraps an optional Int32Value.
func int32Wrapper(w *wrapperspb.Int32Value) *int32 {
	if w == nil {
		return nil
	}
	v := w.GetValue()
	return &v
}

// boolWrapper unwraps an optional BoolValue. Without the wrapper an absent
// boolean would be indistinguishable from an explicit false, which would silently
// un-hoist every role edited through a client that omits the field.
func boolWrapper(w *wrapperspb.BoolValue) *bool {
	if w == nil {
		return nil
	}
	v := w.GetValue()
	return &v
}

// derefString reads an optional string column, yielding "" when unset — which is
// how proto3 scalars spell "absent".
func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
