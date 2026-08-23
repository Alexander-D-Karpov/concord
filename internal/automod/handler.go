package automod

import (
	"context"

	automodv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/automod/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Handler is the AutoModService gRPC server, a thin translation layer over the
// automod Service. All authorization lives in the service; this file converts
// proto to domain and back and does nothing else.
type Handler struct {
	automodv1.UnimplementedAutoModServiceServer
	service *Service
}

// Compile-time proof that Handler implements every RPC. Without it a rename in
// the proto would only surface at server registration, at runtime.
var _ automodv1.AutoModServiceServer = (*Handler)(nil)

// NewHandler constructs the AutoModService handler.
func NewHandler(service *Service) *Handler { return &Handler{service: service} }

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

// GetConfig handles the GetConfig RPC.
func (h *Handler) GetConfig(ctx context.Context, req *automodv1.GetConfigRequest) (*automodv1.AutoModConfig, error) {
	cfg, err := h.service.GetConfig(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoConfig(cfg), nil
}

// UpdateConfig handles the UpdateConfig RPC.
//
// The request is merged onto the STORED config rather than onto the zero value,
// which is what makes the wrapper fields mean "leave unchanged". Reading first
// costs one query on a rare call and removes a whole class of "I toggled the
// master switch and my raid thresholds reset" bug reports.
func (h *Handler) UpdateConfig(ctx context.Context, req *automodv1.UpdateConfigRequest) (*automodv1.AutoModConfig, error) {
	current, err := h.service.GetConfig(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	if v := req.GetEnabled(); v != nil {
		current.Enabled = v.GetValue()
	}
	if v := req.GetRaidEnabled(); v != nil {
		current.RaidEnabled = v.GetValue()
	}
	if v := req.GetRaidJoinWindowSeconds(); v != nil {
		current.RaidJoinWindowSecs = int(v.GetValue())
	}
	if v := req.GetRaidJoinThreshold(); v != nil {
		current.RaidJoinThreshold = int(v.GetValue())
	}
	if v := req.GetRaidMinAccountAgeHours(); v != nil {
		current.RaidMinAccountAgeHours = int(v.GetValue())
	}
	if v := req.GetRaidLockdownSeconds(); v != nil {
		current.RaidLockdownSecs = int(v.GetValue())
	}
	if v := req.GetRaidQueueJoins(); v != nil {
		current.RaidQueueJoins = v.GetValue()
	}

	out, err := h.service.UpdateConfig(ctx, current)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoConfig(out), nil
}

// ---------------------------------------------------------------------------
// Rules
// ---------------------------------------------------------------------------

// ListRules handles the ListRules RPC.
func (h *Handler) ListRules(ctx context.Context, req *automodv1.ListRulesRequest) (*automodv1.ListRulesResponse, error) {
	rules, err := h.service.ListRules(ctx, req.GetGuildId(), req.GetIncludeDisabled())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	out := make([]*automodv1.AutoModRule, 0, len(rules))
	for i := range rules {
		out = append(out, toProtoRule(&rules[i]))
	}
	return &automodv1.ListRulesResponse{Rules: out}, nil
}

// CreateRule handles the CreateRule RPC.
func (h *Handler) CreateRule(ctx context.Context, req *automodv1.CreateRuleRequest) (*automodv1.AutoModRule, error) {
	guildID, err := parseUUID(req.GetGuildId(), "guild_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	rule, err := ruleFromProto(guildID, uuid.Nil, req.GetName(), req.GetEnabled(), req.GetTrigger(),
		req.GetActions(), req.GetTerms(), req.GetAllowTerms(), req.GetMentionLimit(),
		req.GetThreshold(), req.GetWindowSeconds(), req.GetTimeoutSeconds(),
		req.GetExemptRoleIds(), req.GetExemptChannelIds())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	out, err := h.service.CreateRule(ctx, rule)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoRule(&out), nil
}

// UpdateRule handles the UpdateRule RPC. It is a full replacement of the rule's
// mutable fields; see the proto for why it is not a patch.
func (h *Handler) UpdateRule(ctx context.Context, req *automodv1.UpdateRuleRequest) (*automodv1.AutoModRule, error) {
	guildID, err := parseUUID(req.GetGuildId(), "guild_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	ruleID, err := parseUUID(req.GetRuleId(), "rule_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	rule, err := ruleFromProto(guildID, ruleID, req.GetName(), req.GetEnabled(), req.GetTrigger(),
		req.GetActions(), req.GetTerms(), req.GetAllowTerms(), req.GetMentionLimit(),
		req.GetThreshold(), req.GetWindowSeconds(), req.GetTimeoutSeconds(),
		req.GetExemptRoleIds(), req.GetExemptChannelIds())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}

	out, err := h.service.UpdateRule(ctx, rule)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoRule(&out), nil
}

// DeleteRule handles the DeleteRule RPC.
func (h *Handler) DeleteRule(ctx context.Context, req *automodv1.DeleteRuleRequest) (*automodv1.EmptyResponse, error) {
	if err := h.service.DeleteRule(ctx, req.GetGuildId(), req.GetRuleId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &automodv1.EmptyResponse{}, nil
}

// ---------------------------------------------------------------------------
// Flags
// ---------------------------------------------------------------------------

// ListFlags handles the ListFlags RPC. open_only defaults to true: a review
// queue means the entries still needing review.
func (h *Handler) ListFlags(ctx context.Context, req *automodv1.ListFlagsRequest) (*automodv1.ListFlagsResponse, error) {
	flags, err := h.service.ListFlags(ctx, req.GetGuildId(), boolOrTrue(req.GetOpenOnly()),
		int(req.GetLimit()), int(req.GetOffset()))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	out := make([]*automodv1.AutoModFlag, 0, len(flags))
	for i := range flags {
		out = append(out, toProtoFlag(&flags[i]))
	}
	return &automodv1.ListFlagsResponse{Flags: out}, nil
}

// ResolveFlag handles the ResolveFlag RPC.
func (h *Handler) ResolveFlag(ctx context.Context, req *automodv1.ResolveFlagRequest) (*automodv1.EmptyResponse, error) {
	if err := h.service.ResolveFlag(ctx, req.GetGuildId(), req.GetFlagId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &automodv1.EmptyResponse{}, nil
}

// ---------------------------------------------------------------------------
// Anti-raid
// ---------------------------------------------------------------------------

// GetLockdown handles the GetLockdown RPC. No lockdown is engaged=false, not
// NOT_FOUND: it is the normal state.
func (h *Handler) GetLockdown(ctx context.Context, req *automodv1.GetLockdownRequest) (*automodv1.GetLockdownResponse, error) {
	l, err := h.service.GetLockdown(ctx, req.GetGuildId())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	if l == nil {
		return &automodv1.GetLockdownResponse{Engaged: false}, nil
	}
	return &automodv1.GetLockdownResponse{Engaged: true, Lockdown: toProtoLockdown(l)}, nil
}

// EngageLockdown handles the EngageLockdown RPC.
func (h *Handler) EngageLockdown(ctx context.Context, req *automodv1.EngageLockdownRequest) (*automodv1.AutoModLockdown, error) {
	l, err := h.service.EngageLockdown(ctx, req.GetGuildId(), int(req.GetDurationSeconds()), req.GetReason())
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoLockdown(l), nil
}

// ReleaseLockdown handles the ReleaseLockdown RPC.
func (h *Handler) ReleaseLockdown(ctx context.Context, req *automodv1.ReleaseLockdownRequest) (*automodv1.EmptyResponse, error) {
	if err := h.service.ReleaseLockdown(ctx, req.GetGuildId()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &automodv1.EmptyResponse{}, nil
}

// ListJoinQueue handles the ListJoinQueue RPC.
func (h *Handler) ListJoinQueue(ctx context.Context, req *automodv1.ListJoinQueueRequest) (*automodv1.ListJoinQueueResponse, error) {
	entries, err := h.service.ListJoinQueue(ctx, req.GetGuildId(), boolOrTrue(req.GetOpenOnly()),
		int(req.GetLimit()), int(req.GetOffset()))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	out := make([]*automodv1.AutoModJoinQueueEntry, 0, len(entries))
	for i := range entries {
		out = append(out, toProtoJoinEntry(&entries[i]))
	}
	return &automodv1.ListJoinQueueResponse{Entries: out}, nil
}

// ResolveJoin handles the ResolveJoin RPC.
func (h *Handler) ResolveJoin(ctx context.Context, req *automodv1.ResolveJoinRequest) (*automodv1.EmptyResponse, error) {
	if err := h.service.ResolveJoin(ctx, req.GetGuildId(), req.GetUserId(), req.GetApproved()); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &automodv1.EmptyResponse{}, nil
}

// ---------------------------------------------------------------------------
// Conversion
// ---------------------------------------------------------------------------

// ruleFromProto assembles a domain Rule from the flat request fields shared by
// create and update. It parses ids and maps enums; every other check is
// ValidateRule's, so there is one definition of what a valid rule is.
func ruleFromProto(guildID, ruleID uuid.UUID, name string, enabled bool,
	trigger automodv1.AutoModTrigger, actions []automodv1.AutoModAction,
	terms, allowTerms []string, mentionLimit, threshold, windowSecs, timeoutSecs int32,
	roleIDs, channelIDs []string) (Rule, error) {

	roles, err := parseUUIDs(roleIDs, "exempt_role_ids")
	if err != nil {
		return Rule{}, err
	}
	channels, err := parseUUIDs(channelIDs, "exempt_channel_ids")
	if err != nil {
		return Rule{}, err
	}
	set, err := actionsFromProto(actions)
	if err != nil {
		return Rule{}, err
	}

	return Rule{
		ID: ruleID, GuildID: guildID, Name: name, Enabled: enabled,
		Trigger: TriggerKind(trigger), Actions: set,
		Terms: terms, AllowTerms: allowTerms,
		MentionLimit: int(mentionLimit), Threshold: int(threshold),
		WindowSecs: int(windowSecs), TimeoutSecs: int(timeoutSecs),
		ExemptRoleIDs: roles, ExemptChannelIDs: channels,
	}, nil
}

// actionsFromProto folds the repeated action enum into the domain bitmask.
//
// An unrecognized or unspecified action is rejected rather than dropped. Silently
// discarding it would store a rule that does less than the operator asked for
// and give no indication of it — and if the discarded one was the only action,
// the rule would do nothing at all.
func actionsFromProto(in []automodv1.AutoModAction) (ActionSet, error) {
	var set ActionSet
	for _, a := range in {
		switch a {
		case automodv1.AutoModAction_AUTOMOD_ACTION_LOG:
			set |= ActionLog
		case automodv1.AutoModAction_AUTOMOD_ACTION_FLAG:
			set |= ActionFlag
		case automodv1.AutoModAction_AUTOMOD_ACTION_BLOCK:
			set |= ActionBlock
		case automodv1.AutoModAction_AUTOMOD_ACTION_TIMEOUT:
			set |= ActionTimeout
		default:
			return 0, errors.BadRequest("unknown automod action")
		}
	}
	if set == 0 {
		return 0, errors.BadRequest("a rule must specify at least one action")
	}
	return set, nil
}

// actionsToProto expands the domain bitmask back into the repeated enum, in bit
// order so responses are deterministic.
func actionsToProto(set ActionSet) []automodv1.AutoModAction {
	out := make([]automodv1.AutoModAction, 0, 4)
	for _, e := range []struct {
		bit ActionSet
		pb  automodv1.AutoModAction
	}{
		{ActionLog, automodv1.AutoModAction_AUTOMOD_ACTION_LOG},
		{ActionFlag, automodv1.AutoModAction_AUTOMOD_ACTION_FLAG},
		{ActionBlock, automodv1.AutoModAction_AUTOMOD_ACTION_BLOCK},
		{ActionTimeout, automodv1.AutoModAction_AUTOMOD_ACTION_TIMEOUT},
	} {
		if set&e.bit != 0 {
			out = append(out, e.pb)
		}
	}
	return out
}

// toProtoRule converts a stored rule for the wire.
func toProtoRule(r *Rule) *automodv1.AutoModRule {
	pb := &automodv1.AutoModRule{
		Id: r.ID.String(), GuildId: r.GuildID.String(), Name: r.Name, Enabled: r.Enabled,
		Trigger: automodv1.AutoModTrigger(r.Trigger), Actions: actionsToProto(r.Actions),
		Terms: r.Terms, AllowTerms: r.AllowTerms,
		MentionLimit: int32(r.MentionLimit), Threshold: int32(r.Threshold),
		WindowSeconds: int32(r.WindowSecs), TimeoutSeconds: int32(r.TimeoutSecs),
		ExemptRoleIds: idStrings(r.ExemptRoleIDs), ExemptChannelIds: idStrings(r.ExemptChannelIDs),
		CreatedAt: timestamppb.New(r.CreatedAt), UpdatedAt: timestamppb.New(r.UpdatedAt),
	}
	if r.CreatedBy != nil {
		pb.CreatedBy = r.CreatedBy.String()
	}
	return pb
}

// toProtoConfig converts a guild configuration for the wire.
func toProtoConfig(c Config) *automodv1.AutoModConfig {
	pb := &automodv1.AutoModConfig{
		GuildId: c.GuildID.String(), Enabled: c.Enabled,
		RaidEnabled:            c.RaidEnabled,
		RaidJoinWindowSeconds:  int32(c.RaidJoinWindowSecs),
		RaidJoinThreshold:      int32(c.RaidJoinThreshold),
		RaidMinAccountAgeHours: int32(c.RaidMinAccountAgeHours),
		RaidLockdownSeconds:    int32(c.RaidLockdownSecs),
		RaidQueueJoins:         c.RaidQueueJoins,
		Version:                c.Version,
	}
	if !c.UpdatedAt.IsZero() {
		pb.UpdatedAt = timestamppb.New(c.UpdatedAt)
	}
	return pb
}

// toProtoFlag converts a review-queue entry for the wire.
func toProtoFlag(f *Flag) *automodv1.AutoModFlag {
	pb := &automodv1.AutoModFlag{
		Id: f.ID.String(), GuildId: f.GuildID.String(), ChannelId: f.ChannelID.String(),
		RuleName: f.RuleName, AuthorId: f.AuthorID.String(),
		ContentExcerpt: f.ContentExcerpt, Matched: f.Matched,
		Actions: actionsToProto(f.Actions), CreatedAt: timestamppb.New(f.CreatedAt),
	}
	if f.RuleID != nil {
		pb.RuleId = f.RuleID.String()
	}
	if f.MessageID != nil {
		pb.MessageId = wrapperspb.Int64(*f.MessageID)
	}
	if f.ResolvedAt != nil {
		pb.ResolvedAt = timestamppb.New(*f.ResolvedAt)
	}
	if f.ResolvedBy != nil {
		pb.ResolvedBy = f.ResolvedBy.String()
	}
	return pb
}

// toProtoLockdown converts a lockdown for the wire.
func toProtoLockdown(l *Lockdown) *automodv1.AutoModLockdown {
	if l == nil {
		return nil
	}
	pb := &automodv1.AutoModLockdown{
		GuildId: l.GuildID.String(), EngagedAt: timestamppb.New(l.EngagedAt),
		Reason: l.Reason, JoinCount: int32(l.JoinCount),
	}
	// ExpiresAt stays unset rather than becoming the zero timestamp: unset is how
	// "holds until released" is expressed, and the epoch would read as "expired
	// in 1970".
	if l.ExpiresAt != nil {
		pb.ExpiresAt = timestamppb.New(*l.ExpiresAt)
	}
	if l.EngagedBy != nil {
		pb.EngagedBy = l.EngagedBy.String()
	}
	return pb
}

// toProtoJoinEntry converts a queued joiner for the wire.
func toProtoJoinEntry(e *JoinQueueEntry) *automodv1.AutoModJoinQueueEntry {
	pb := &automodv1.AutoModJoinQueueEntry{
		GuildId: e.GuildID.String(), UserId: e.UserID.String(),
		QueuedAt: timestamppb.New(e.QueuedAt), AccountAgeSeconds: e.AccountAgeSecs,
		Reason: e.Reason,
	}
	if e.ResolvedAt != nil {
		pb.ResolvedAt = timestamppb.New(*e.ResolvedAt)
	}
	if e.ResolvedBy != nil {
		pb.ResolvedBy = e.ResolvedBy.String()
	}
	if e.Approved != nil {
		pb.Approved = *e.Approved
	}
	return pb
}

// parseUUIDs parses an id list, naming the field in the error.
func parseUUIDs(raw []string, field string) ([]uuid.UUID, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]uuid.UUID, 0, len(raw))
	for _, s := range raw {
		id, err := uuid.Parse(trimSpace(s))
		if err != nil {
			return nil, errors.BadRequest("invalid " + field)
		}
		out = append(out, id)
	}
	return out, nil
}

// idStrings renders an id slice for the wire, never returning nil so the JSON
// gateway emits [] rather than null.
func idStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}

// boolOrTrue reads an optional bool that defaults to true when the client did
// not send one.
func boolOrTrue(v *wrapperspb.BoolValue) bool {
	if v == nil {
		return true
	}
	return v.GetValue()
}
