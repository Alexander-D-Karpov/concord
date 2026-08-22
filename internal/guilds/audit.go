package guilds

import (
	"context"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/google/uuid"
)

// The actions this package writes to the audit trail. They are exported because
// they are the vocabulary a client filters the log by (admin.ListAuditLog's
// `action` filter matches these strings exactly), so they are API, not detail.
//
// The "<subject>.<verb>" shape is inherited from the room-era records that are
// still in the table; the subject changed from "user"/"room" to
// "member"/"guild" with the data model, so a query for the new names cannot
// accidentally match legacy rows written under the old authorization rules.
const (
	// AuditMemberKick records a member being removed without a ban.
	AuditMemberKick = "member.kick"
	// AuditMemberBan records a member being banned and removed.
	AuditMemberBan = "member.ban"
	// AuditMemberUnban records a ban being lifted.
	AuditMemberUnban = "member.unban"
	// AuditMemberTimeout records a timeout being set or cleared; the metadata's
	// duration_seconds is 0 for a clear.
	AuditMemberTimeout = "member.timeout"
	// AuditMemberVoiceMute records a guild-wide voice mute.
	AuditMemberVoiceMute = "member.voice_mute"
	// AuditMemberVoiceUnmute records a guild-wide voice mute being lifted.
	AuditMemberVoiceUnmute = "member.voice_unmute"
	// AuditMemberRoleUpdate records a change to a member's legacy_role.
	AuditMemberRoleUpdate = "member.role_update"
	// AuditGuildSettingsUpdate records a settings replacement.
	AuditGuildSettingsUpdate = "guild.settings_update"
	// AuditGuildOwnershipTransfer records ownership moving to another member.
	AuditGuildOwnershipTransfer = "guild.ownership_transfer"
	// AuditGuildDelete records a guild being soft-deleted.
	AuditGuildDelete = "guild.delete"
)

// Target types used in the audit records this package writes. They tell a reader
// how to interpret the record's target id.
const (
	auditTargetUser  = "user"
	auditTargetGuild = "guild"
)

// AuditLogger persists a moderation record. It is declared here, as a one-method
// interface over the event type internal/audit already defines, for two reasons:
// the dependency stays optional (a nil AuditLogger is a valid configuration, so
// tests and embedders that do not want a trail need supply nothing), and this
// package never has to know how or where the record is stored.
//
// *audit.Logger satisfies it.
type AuditLogger interface {
	Log(ctx context.Context, e audit.Event) error
}

// The production implementation. Asserted here so a change to either side breaks
// this package's build rather than the composition root's.
var _ AuditLogger = (*audit.Logger)(nil)

// SetAuditLogger installs the audit sink for this service's moderation actions.
// Until it is called, moderation still works and simply leaves no audit trail —
// which is why the composition root must call it. Pass a non-nil implementation:
// a typed nil pointer stored in the interface would defeat the nil check in
// writeAudit.
func (s *Service) SetAuditLogger(l AuditLogger) { s.audit = l }

// writeAudit records one moderation action, stamping it with the request's IP
// and user agent so the trail says where the action came from as well as who
// took it.
//
// It is called after the mutation has already committed and deliberately
// swallows its error: an audit sink that is down must not roll back a ban. The
// logger reports its own failures.
func (s *Service) writeAudit(ctx context.Context, e audit.Event) {
	if s.audit == nil {
		return
	}
	e.IPAddress, e.UserAgent = audit.RequestContext(ctx)
	_ = s.audit.Log(ctx, e)
}

// auditMemberAction is the common shape of the member-targeted records: actor,
// guild, and a user target. metadata may be nil.
func (s *Service) auditMemberAction(
	ctx context.Context,
	guildID, actorID, targetID uuid.UUID,
	action string,
	metadata map[string]interface{},
) {
	s.writeAudit(ctx, audit.Event{
		GuildID:      guildID.String(),
		UserID:       actorID.String(),
		Action:       action,
		ResourceID:   targetID.String(),
		ResourceType: auditTargetUser,
		Metadata:     metadata,
	})
}

// auditGuildAction is the common shape of the records that target the guild
// itself rather than one of its members.
func (s *Service) auditGuildAction(
	ctx context.Context,
	guildID, actorID uuid.UUID,
	action string,
	metadata map[string]interface{},
) {
	s.writeAudit(ctx, audit.Event{
		GuildID:      guildID.String(),
		UserID:       actorID.String(),
		Action:       action,
		ResourceID:   guildID.String(),
		ResourceType: auditTargetGuild,
		Metadata:     metadata,
	})
}

// auditReason folds a moderator-supplied reason into an audit record's metadata.
// The reason has no column of its own; the audit entry is where it belongs, and
// omitting the key entirely when no reason was given keeps "" and "not stated"
// from looking different in stored JSON.
func auditReason(reason string) map[string]interface{} {
	if reason == "" {
		return nil
	}
	return map[string]interface{}{"reason": reason}
}

// auditDurationMeta builds the metadata for a time-bounded action: a reason (when
// given) plus the duration in seconds, where 0 means permanent for a ban and
// "cleared" for a timeout.
func auditDurationMeta(reason string, duration time.Duration) map[string]interface{} {
	meta := map[string]interface{}{"duration_seconds": int64(duration / time.Second)}
	if reason != "" {
		meta["reason"] = reason
	}
	return meta
}

// RequireModeratorAccess reports whether the authenticated caller holds at least
// moderator rank in guildID, returning nil when they do and the same Forbidden /
// Unauthorized errors the moderation RPCs use when they do not.
//
// It is exported so that packages which act on guild-scoped data they do not own
// — internal/admin reading the audit trail is the case that exists — can reuse
// this package's authorization instead of reimplementing the rank ladder against
// guild_members. action names the attempted operation and appears in the error
// message.
func (s *Service) RequireModeratorAccess(ctx context.Context, guildID, action string) error {
	_, err := s.requireModerator(ctx, guildID, action)
	return err
}
