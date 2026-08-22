package admin

import (
	"context"

	"github.com/Alexander-D-Karpov/concord/internal/audit"
)

// GuildAuthorizer decides whether the authenticated caller may perform a
// moderator-level operation in a guild, returning nil when they may and a
// Forbidden/Unauthorized error when they may not.
//
// It is declared here rather than taking *guilds.Service directly so this
// package does not depend on the guilds package to read a table it owns, and so
// the rank ladder stays defined once, in guilds. *guilds.Service satisfies it via
// RequireModeratorAccess.
type GuildAuthorizer interface {
	RequireModeratorAccess(ctx context.Context, guildID, action string) error
}

// Service exposes the guild audit trail. It holds no moderation logic of its own:
// every action that produces an audit record is implemented in internal/guilds,
// which is also what writes the records this service reads.
//
// auditLog may be nil, in which case listings come back empty rather than
// failing — an API deployed without an audit sink should report "no history",
// not an error, because that is the truth.
// The service takes no *zap.Logger: it performs no side effects worth narrating,
// and the errors it returns are already logged by the gRPC logging interceptor.
type Service struct {
	guilds   GuildAuthorizer
	auditLog *audit.Logger
}

// NewService constructs a Service. auditLogger may be nil (see Service); guilds
// must not be, since without it no read can be authorized.
func NewService(guilds GuildAuthorizer, auditLogger *audit.Logger) *Service {
	return &Service{
		guilds:   guilds,
		auditLog: auditLogger,
	}
}

// ListAuditLog returns the guild's audit entries matching filter, newest first.
//
// The caller must hold at least moderator rank in the guild: the trail names the
// members who were acted on and the moderators who acted, which ordinary members
// have no business reading. That check is the guilds service's to make, and a
// non-member gets the same Forbidden a non-member gets from any other guild read,
// so the endpoint cannot be used to probe which guild ids exist.
func (s *Service) ListAuditLog(ctx context.Context, guildID string, filter audit.Filter) ([]audit.Event, error) {
	if err := s.guilds.RequireModeratorAccess(ctx, guildID, "read the audit log"); err != nil {
		return nil, err
	}
	if s.auditLog == nil {
		return nil, nil
	}
	return s.auditLog.ListFiltered(ctx, guildID, filter)
}
