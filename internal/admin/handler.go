package admin

import (
	"context"
	"time"

	adminv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/admin/v1"
	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// Handler is the gRPC AdminService server: it validates the request, maps the
// wire filters onto an audit.Filter, and maps stored events back onto the wire.
// The authorization decision lives in Service.
type Handler struct {
	adminv1.UnimplementedAdminServiceServer
	service *Service
}

// NewHandler returns a Handler backed by the given Service.
func NewHandler(service *Service) *Handler {
	return &Handler{
		service: service,
	}
}

// Handler implements the full generated service interface. Asserting it here
// means a proto change that adds an RPC breaks this package's build rather than
// the composition root's.
var _ adminv1.AdminServiceServer = (*Handler)(nil)

// ListAuditLog returns req.GuildId's audit entries, newest first, for a caller
// holding at least moderator rank in that guild.
func (h *Handler) ListAuditLog(ctx context.Context, req *adminv1.ListAuditLogRequest) (*adminv1.ListAuditLogResponse, error) {
	if req.GetGuildId() == "" {
		return nil, status.Error(codes.InvalidArgument, "guild_id is required")
	}

	after, before := unixBound(req.GetAfter()), unixBound(req.GetBefore())
	if after != nil && before != nil && !after.Before(*before) {
		return nil, status.Error(codes.InvalidArgument, "after must be earlier than before")
	}

	entries, err := h.service.ListAuditLog(ctx, req.GetGuildId(), audit.Filter{
		Action:  req.GetAction(),
		ActorID: req.GetActorId(),
		After:   after,
		Before:  before,
		Limit:   int(req.GetLimit()),
		Offset:  int(req.GetOffset()),
	})
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	resp := &adminv1.ListAuditLogResponse{Entries: make([]*adminv1.AuditLogEntry, 0, len(entries))}
	for _, e := range entries {
		resp.Entries = append(resp.Entries, &adminv1.AuditLogEntry{
			Id:         e.ID.String(),
			ActorId:    e.UserID,
			Action:     e.Action,
			TargetId:   e.ResourceID,
			TargetType: e.ResourceType,
			CreatedAt:  e.Timestamp.Unix(),
			GuildId:    e.GuildID,
			IpAddress:  e.IPAddress,
			UserAgent:  e.UserAgent,
			Metadata:   metadataToProto(e.Metadata),
		})
	}
	return resp, nil
}

// unixBound converts an optional unix-seconds bound to a *time.Time, treating 0
// (the proto default for an absent int64) as "unbounded".
func unixBound(sec int64) *time.Time {
	if sec == 0 {
		return nil
	}
	t := time.Unix(sec, 0)
	return &t
}

// metadataToProto converts a stored metadata object to a Struct, returning nil
// when there is nothing to convert.
//
// A conversion failure yields nil rather than an error: metadata is contextual
// detail, and a single unrepresentable value must not make the surrounding audit
// entries unreadable.
func metadataToProto(m map[string]interface{}) *structpb.Struct {
	if len(m) == 0 {
		return nil
	}
	s, err := structpb.NewStruct(m)
	if err != nil {
		return nil
	}
	return s
}
