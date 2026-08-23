package automod

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// SystemActor is the audit_log.actor_id written for an action automod took by
// itself.
//
// It is the literal string "automod" and not a UUID on purpose. audit_log.actor_id
// is TEXT with no foreign key precisely so records can name things that are not
// rows, and a synthetic UUID would be indistinguishable from a real account in
// every audit view until somebody went looking for a user that does not exist.
// Reading "automod" in the actor column is unambiguous to a human and to a
// Filter.ActorID query.
const SystemActor = "automod"

// Audit action names written by this package. They are stable wire values: they
// appear in stored audit rows, so renaming one orphans history.
const (
	// AuditRuleTriggered records a rule firing on a message, with the actions
	// taken in the metadata.
	AuditRuleTriggered = "automod.rule_triggered"
	// AuditTimeout records automod timing a member out.
	AuditTimeout = "automod.timeout"
	// AuditConfigUpdated records a change to the guild's automod configuration.
	AuditConfigUpdated = "automod.config_updated"
	// AuditRuleCreated, AuditRuleUpdated and AuditRuleDeleted record rule
	// administration.
	AuditRuleCreated = "automod.rule_created"
	AuditRuleUpdated = "automod.rule_updated"
	AuditRuleDeleted = "automod.rule_deleted"
	// AuditLockdownEngaged records a lockdown starting, by the detector or by a
	// moderator; the metadata says which.
	AuditLockdownEngaged = "automod.lockdown_engaged"
	// AuditLockdownReleased records a lockdown ending.
	AuditLockdownReleased = "automod.lockdown_released"
	// AuditJoinQueued records a joiner being held for review.
	AuditJoinQueued = "automod.join_queued"
	// AuditJoinResolved records a moderator's decision on a queued joiner.
	AuditJoinResolved = "automod.join_resolved"
	// AuditFlagResolved records a moderator clearing a flag.
	AuditFlagResolved = "automod.flag_resolved"
)

// auditDedupeWindow is how long one (guild, rule, author) combination is
// represented by a single audit row.
//
// Without it the audit trail is a denial-of-service amplifier: a spammer sending
// two hundred messages a minute into a guild with a LOG-only rule turns each of
// their messages into an INSERT on the send path. One row a minute per spammer
// per rule is enough to reconstruct what happened, and the structured zap line
// is still emitted for every single hit, so nothing is actually lost — only the
// durable copy is thinned.
const auditDedupeWindow = time.Minute

// Evaluator is the narrow interface the chat send and edit paths depend on.
//
// EvaluateMessage returns no error, and that is a deliberate part of the
// contract rather than a simplification. This package fails OPEN: if its
// configuration or its counters are unreachable the message must still be sent.
// Returning an error would make failing open a convention every caller has to
// remember, and the one caller that forgot would turn a Redis blip into "nobody
// in this guild can talk". With no error to propagate there is nothing to get
// wrong; degradation is reported on the Decision and in the logs.
type Evaluator interface {
	EvaluateMessage(ctx context.Context, m Message) Decision
}

// Moderator applies the member-level consequence of ActionTimeout.
//
// It exists so this package never writes guild_members: the timeout column is
// the guilds package's, and two writers to one column is how a member ends up
// timed out with no audit entry to explain it. The composition root supplies a
// four-line adapter over the guilds repository.
//
// The interface takes an absolute deadline rather than a duration because the
// deadline is what is stored; converting a duration at the far end would make
// the applied timeout depend on how long the call took.
type Moderator interface {
	// TimeoutMember silences a member until `until`. It is called with no
	// authenticated actor in context — automod is the actor — so the
	// implementation must NOT run a permission check.
	TimeoutMember(ctx context.Context, guildID, userID uuid.UUID, until time.Time) error
}

// Service is the automod business logic and every authorization decision in this
// package. The handler does input translation only.
//
// Optional collaborators (cache, audit, moderator) may be nil, and each nil
// degrades one feature rather than failing a call: with no cache the spam
// triggers are skipped, with no audit logger enforcement is logged but not
// recorded, with no moderator ActionTimeout is a no-op that says so. perms is
// the one dependency that is not optional — see checker.
type Service struct {
	repo  *Repository
	rules *ruleCache
	// counters is the window counter behind the two spam triggers and the join
	// detector. It is an interface, not the concrete Redis type, so those
	// behaviours can be tested deterministically; see windowCounter.
	counters windowCounter
	// cache is held separately from counters because audit deduplication needs
	// SetNX, which is not part of the counting contract and should not be pushed
	// into it just to share one field.
	cache  *cache.Cache
	logger *zap.Logger

	perms perms.Checker
	audit *audit.Logger
	mod   Moderator
}

// Compile-time proof that the service is usable as the chat hook.
var _ Evaluator = (*Service)(nil)

// NewService assembles the automod Service. cacheClient may be nil, which
// disables the spam triggers (they are the only feature that needs Redis) and
// disables audit deduplication.
func NewService(repo *Repository, cacheClient *cache.Cache, logger *zap.Logger) *Service {
	return &Service{
		repo:     repo,
		rules:    newRuleCache(repo),
		counters: &counters{cache: cacheClient},
		cache:    cacheClient,
		logger:   logger,
	}
}

// SetPermissionChecker installs the checker every authorization decision here
// runs through. The composition root must call it.
func (s *Service) SetPermissionChecker(c perms.Checker) { s.perms = c }

// SetAuditLogger installs the audit sink. Without it, automatic actions are
// logged but not recorded.
func (s *Service) SetAuditLogger(l *audit.Logger) { s.audit = l }

// SetModerator installs the member-timeout applier. Without it, ActionTimeout is
// inert and says so once per hit.
func (s *Service) SetModerator(m Moderator) { s.mod = m }

// Compilations reports how many rule-set compilations have happened. It exists
// for tests and debug metrics; see ruleCache.Compilations.
func (s *Service) Compilations() int64 { return s.rules.Compilations() }

// checker returns the installed permission checker, or an error if there is none.
//
// Administration fails CLOSED here, exactly as in guilds, chat and tasks: an
// unwired checker refuses to let anyone edit rules. Note the deliberate
// asymmetry with EvaluateMessage, which fails OPEN — configuring automod is an
// authorization decision and enforcement is a content-quality decision, and they
// get opposite defaults for that reason.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// requireManageGuild authorizes an automod administration call.
//
// MANAGE_GUILD gates every surface in this package, including the read-only flag
// and join queues, and the reads are the interesting case. A flag record carries
// an excerpt of a message from any channel in the guild, so gating the review
// queue on a channel-scoped bit like MANAGE_MESSAGES would let a moderator
// trusted with one channel read filtered content out of every other one. The
// review UI must not be a way around channel visibility.
//
// No new permission bit is allocated for automod. Adding one would mean a
// migration over every existing role just so guilds could re-grant something
// MANAGE_GUILD already means.
func (s *Service) requireManageGuild(ctx context.Context, guildID uuid.UUID) (uuid.UUID, error) {
	caller, err := callerID(ctx)
	if err != nil {
		return uuid.Nil, err
	}
	pc, err := s.checker()
	if err != nil {
		return uuid.Nil, err
	}
	if err := pc.RequireGuild(ctx, guildID, caller, permissions.ManageGuild); err != nil {
		return uuid.Nil, err
	}
	return caller, nil
}

// ---------------------------------------------------------------------------
// The send path
// ---------------------------------------------------------------------------

// EvaluateMessage runs a guild's automod rules against one message and applies
// every consequence except the block itself, which only the caller can do.
//
// Returning a Decision rather than an error is what makes the fail-open policy
// structural; see Evaluator. The caller's entire obligation is:
//
//	if d := automod.EvaluateMessage(ctx, m); d.Blocked() { reject }
//
// Side effects — the audit record, the review-queue flag, the timeout — happen
// here, before the return, because they must happen whether or not the caller
// blocks and because a detached goroutine would lose the request context that
// stamps the audit row with an IP.
//
// # Cost
//
// The common case (a guild with no rules, or a message that matches nothing)
// is: one map read under an RLock, one clock comparison, and one pass of RE2
// over at most MaxScanBytes per content rule. No database read, no Redis round
// trip, no regexp compilation. Everything that could cost more than that is
// behind a rule actually existing, or a rule actually matching.
func (s *Service) EvaluateMessage(ctx context.Context, m Message) Decision {
	if m.GuildID == uuid.Nil || m.AuthorID == uuid.Nil {
		return Decision{}
	}

	g, err := s.rules.get(ctx, m.GuildID)
	if err != nil {
		// Compile failures come back WITH a usable snapshot; a load failure comes
		// back without one. Both are logged here, once per refresh rather than
		// once per message, because that is where they are detected.
		s.logger.Warn("automod: rule snapshot degraded",
			zap.String("guild_id", m.GuildID.String()), zap.Error(err))
	}
	if g == nil || g.empty() {
		return Decision{Degraded: err != nil}
	}

	d := s.evaluate(ctx, g, m)
	if len(d.Hits) == 0 {
		d.Degraded = d.Degraded || err != nil
		return d
	}
	s.applyActions(ctx, g, m, &d)
	return d
}

// applyActions carries out everything a decision implies other than rejecting
// the send.
//
// Order matters: the timeout is applied before the flags are written, so that if
// the process dies between them the member is silenced and a moderator has a
// missing flag, rather than a flag describing a punishment that was never
// applied.
func (s *Service) applyActions(ctx context.Context, g *compiledGuild, m Message, d *Decision) {
	if d.Actions.Has(ActionTimeout) {
		s.applyTimeout(ctx, g, m, *d)
	}
	for _, h := range d.Hits {
		if h.Actions.Has(ActionFlag) {
			s.raiseFlag(ctx, m, h, d)
		}
		s.recordHit(ctx, m, h)
	}
}

// applyTimeout silences the author for the longest timeout any tripped rule asks
// for.
//
// The guild owner is the one hard-coded exemption in this package, and it is not
// a convenience. Everywhere else in the system the owner is un-actionable by
// moderation — the permission checker reports their hierarchy position as
// MaxInt32 and guilds refuses to kick, ban or time them out. A rule that could
// silence the owner would be the only way to moderate someone the rest of the
// system says cannot be moderated, and a guild whose owner locked themselves out
// with a regex has no route back in. Every other action, including BLOCK, still
// applies to the owner: their message can be refused, they just cannot be
// muted by a machine.
func (s *Service) applyTimeout(ctx context.Context, g *compiledGuild, m Message, d Decision) {
	dur := d.TimeoutDuration()
	if dur <= 0 {
		return
	}
	if m.AuthorID == g.ownerID {
		s.logger.Info("automod: not timing out the guild owner",
			zap.String("guild_id", m.GuildID.String()))
		return
	}
	if s.mod == nil {
		s.logger.Warn("automod: TIMEOUT action configured but no moderator is wired; ignoring",
			zap.String("guild_id", m.GuildID.String()))
		return
	}

	until := time.Now().Add(dur)
	if err := s.mod.TimeoutMember(ctx, m.GuildID, m.AuthorID, until); err != nil {
		s.logger.Error("automod: timeout failed",
			zap.String("guild_id", m.GuildID.String()),
			zap.String("user_id", m.AuthorID.String()), zap.Error(err))
		return
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: m.GuildID.String(), UserID: SystemActor, Action: AuditTimeout,
		ResourceID: m.AuthorID.String(), ResourceType: "user",
		Metadata: map[string]interface{}{
			"duration_seconds": int64(dur / time.Second),
			"until":            until.UTC().Format(time.RFC3339),
			"rule":             d.BlockReasonOrFirst(),
		},
	})
}

// raiseFlag files one hit into the guild's review queue and records the flag id
// on the decision so the caller can link it to the persisted message.
func (s *Service) raiseFlag(ctx context.Context, m Message, h Hit, d *Decision) {
	ruleID := h.RuleID
	var messageID *int64
	if m.MessageID != 0 {
		id := m.MessageID
		messageID = &id
	}
	f, err := s.repo.CreateFlag(ctx, Flag{
		GuildID: m.GuildID, ChannelID: m.ChannelID,
		RuleID: &ruleID, RuleName: h.RuleName, AuthorID: m.AuthorID,
		MessageID: messageID, ContentExcerpt: m.Content, Matched: h.Matched,
		Actions: h.Actions,
	})
	if err != nil {
		s.logger.Error("automod: could not raise flag",
			zap.String("guild_id", m.GuildID.String()), zap.Error(err))
		return
	}
	d.FlagIDs = append(d.FlagIDs, f.ID)
}

// recordHit logs a rule firing and writes the audit row, deduplicated.
//
// The zap line is unconditional and the audit row is not: see auditDedupeWindow.
// When the dedupe check itself fails — no cache configured, or Redis is down —
// the row IS written. Failing toward recording is the right direction for an
// audit trail: too many rows is a storage problem, too few is a moderation
// dispute nobody can settle.
func (s *Service) recordHit(ctx context.Context, m Message, h Hit) {
	s.logger.Info("automod hit",
		zap.String("guild_id", m.GuildID.String()),
		zap.String("channel_id", m.ChannelID.String()),
		zap.String("user_id", m.AuthorID.String()),
		zap.String("rule", h.RuleName),
		zap.String("trigger", h.Trigger.String()),
		zap.Strings("actions", h.Actions.Names()),
		zap.String("matched", h.Matched))

	if s.shouldSkipAudit(ctx, m.GuildID, h.RuleID, m.AuthorID) {
		return
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: m.GuildID.String(), UserID: SystemActor, Action: AuditRuleTriggered,
		ResourceID: h.RuleID.String(), ResourceType: "automod_rule",
		Metadata: map[string]interface{}{
			"channel_id": m.ChannelID.String(),
			"author_id":  m.AuthorID.String(),
			"rule_name":  h.RuleName,
			"trigger":    h.Trigger.String(),
			"actions":    h.Actions.Names(),
			"matched":    h.Matched,
		},
	})
}

// shouldSkipAudit reports whether this (guild, rule, author) already has an audit
// row inside the dedupe window. A cache failure reports false — write the row.
func (s *Service) shouldSkipAudit(ctx context.Context, guildID, ruleID, authorID uuid.UUID) bool {
	if s.cache == nil {
		return false
	}
	first, err := s.cache.SetNX(ctx,
		auditDedupeKey(guildID, ruleID, authorID), 1, auditDedupeWindow)
	if err != nil {
		return false
	}
	return !first
}

// writeAudit persists one audit event, stamping it with the caller's request
// context, and logs rather than propagates a failure.
//
// An audit write must never be the reason a message is refused. It is a record
// of a decision that has already been made, so a failure here is an operational
// problem to alert on, not a reason to change the outcome the user sees.
func (s *Service) writeAudit(ctx context.Context, e audit.Event) {
	if s.audit == nil {
		return
	}
	e.IPAddress, e.UserAgent = audit.RequestContext(ctx)
	if err := s.audit.Log(ctx, e); err != nil {
		s.logger.Error("automod: audit write failed",
			zap.String("action", e.Action), zap.Error(err))
	}
}

// LinkFlags attaches a persisted message id to the flags a decision raised.
//
// It is optional wiring. A flag is fully reviewable without it — it carries the
// channel, the author, the timestamp and an excerpt of the content — so the
// required chat hook stays a single line. Calling it after the message is stored
// upgrades the review UI from "here is what they said" to "here is the message",
// which is worth one extra statement on the send path but is not worth blocking
// the integration on.
func (s *Service) LinkFlags(ctx context.Context, flagIDs []uuid.UUID, messageID int64) {
	if len(flagIDs) == 0 || messageID == 0 {
		return
	}
	if err := s.repo.LinkFlagsToMessage(ctx, flagIDs, messageID); err != nil {
		s.logger.Warn("automod: could not link flags to message", zap.Error(err))
	}
}

// ---------------------------------------------------------------------------
// Administration
// ---------------------------------------------------------------------------

// GetConfig returns a guild's automod configuration.
func (s *Service) GetConfig(ctx context.Context, guildIDRaw string) (Config, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return Config{}, err
	}
	if _, err := s.requireManageGuild(ctx, guildID); err != nil {
		return Config{}, err
	}
	cfg, err := s.repo.GetConfig(ctx, guildID)
	if err != nil {
		return Config{}, errors.Internal("failed to load automod config", err)
	}
	return cfg, nil
}

// UpdateConfig replaces a guild's automod configuration.
//
// It invalidates the local snapshot immediately so the change is visible on this
// instance on the very next message; other instances converge within
// snapshotTTL via the version probe. See ruleCache.invalidate for why there is
// no cross-instance invalidation channel.
func (s *Service) UpdateConfig(ctx context.Context, cfg Config) (Config, error) {
	caller, err := s.requireManageGuild(ctx, cfg.GuildID)
	if err != nil {
		return Config{}, err
	}
	if err := validateConfig(&cfg); err != nil {
		return Config{}, err
	}

	out, err := s.repo.UpsertConfig(ctx, cfg)
	if err != nil {
		return Config{}, errors.Internal("failed to save automod config", err)
	}
	s.rules.invalidate(cfg.GuildID)

	s.writeAudit(ctx, audit.Event{
		GuildID: cfg.GuildID.String(), UserID: caller.String(), Action: AuditConfigUpdated,
		ResourceID: cfg.GuildID.String(), ResourceType: "automod_config",
		Metadata: map[string]interface{}{
			"enabled":          out.Enabled,
			"raid_enabled":     out.RaidEnabled,
			"raid_threshold":   out.RaidJoinThreshold,
			"raid_window_secs": out.RaidJoinWindowSecs,
			"lockdown_secs":    out.RaidLockdownSecs,
		},
	})
	return out, nil
}

// ListRules returns a guild's rules. includeDisabled controls whether rules that
// are switched off are returned; a management UI wants them, and nothing else
// does.
func (s *Service) ListRules(ctx context.Context, guildIDRaw string, includeDisabled bool) ([]Rule, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.requireManageGuild(ctx, guildID); err != nil {
		return nil, err
	}
	rules, err := s.repo.ListRules(ctx, guildID, !includeDisabled)
	if err != nil {
		return nil, errors.Internal("failed to list automod rules", err)
	}
	return rules, nil
}

// CreateRule validates and stores a new rule.
//
// The rule is compiled here, before it is stored, and a compile failure is
// returned to the operator as a BadRequest. Storing first and discovering the
// problem at the next recompile would leave a rule that looks configured,
// appears in the list, and silently never fires.
func (s *Service) CreateRule(ctx context.Context, rule Rule) (Rule, error) {
	caller, err := s.requireManageGuild(ctx, rule.GuildID)
	if err != nil {
		return Rule{}, err
	}
	if err := ValidateRule(&rule); err != nil {
		return Rule{}, err
	}
	n, err := s.repo.CountRules(ctx, rule.GuildID)
	if err != nil {
		return Rule{}, errors.Internal("failed to count automod rules", err)
	}
	if n >= MaxRulesPerGuild {
		return Rule{}, errors.BadRequest(fmt.Sprintf(
			"guild already has the maximum of %d automod rules", MaxRulesPerGuild))
	}

	rule.CreatedBy = &caller
	out, err := s.repo.CreateRule(ctx, rule)
	if err != nil {
		return Rule{}, wrapWrite(err, "create automod rule")
	}
	s.rules.invalidate(rule.GuildID)
	s.auditRule(ctx, caller, out, AuditRuleCreated)
	return out, nil
}

// UpdateRule replaces a rule's mutable fields.
func (s *Service) UpdateRule(ctx context.Context, rule Rule) (Rule, error) {
	caller, err := s.requireManageGuild(ctx, rule.GuildID)
	if err != nil {
		return Rule{}, err
	}
	if rule.ID == uuid.Nil {
		return Rule{}, errors.BadRequest("rule id is required")
	}
	if err := ValidateRule(&rule); err != nil {
		return Rule{}, err
	}

	out, err := s.repo.UpdateRule(ctx, rule)
	if err != nil {
		return Rule{}, wrapWrite(err, "update automod rule")
	}
	s.rules.invalidate(rule.GuildID)
	s.auditRule(ctx, caller, out, AuditRuleUpdated)
	return out, nil
}

// DeleteRule removes a rule. Flags it already raised survive it — see the
// ON DELETE SET NULL on automod_flags.rule_id.
func (s *Service) DeleteRule(ctx context.Context, guildIDRaw, ruleIDRaw string) error {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return err
	}
	ruleID, err := parseUUID(ruleIDRaw, "rule_id")
	if err != nil {
		return err
	}
	caller, err := s.requireManageGuild(ctx, guildID)
	if err != nil {
		return err
	}

	ok, err := s.repo.DeleteRule(ctx, guildID, ruleID)
	if err != nil {
		return errors.Internal("failed to delete automod rule", err)
	}
	if !ok {
		return errors.NotFound("automod rule not found")
	}
	s.rules.invalidate(guildID)
	s.writeAudit(ctx, audit.Event{
		GuildID: guildID.String(), UserID: caller.String(), Action: AuditRuleDeleted,
		ResourceID: ruleID.String(), ResourceType: "automod_rule",
	})
	return nil
}

// auditRule records a rule administration action.
func (s *Service) auditRule(ctx context.Context, caller uuid.UUID, r Rule, action string) {
	s.writeAudit(ctx, audit.Event{
		GuildID: r.GuildID.String(), UserID: caller.String(), Action: action,
		ResourceID: r.ID.String(), ResourceType: "automod_rule",
		Metadata: map[string]interface{}{
			"name":    r.Name,
			"trigger": r.Trigger.String(),
			"actions": r.Actions.Names(),
			"enabled": r.Enabled,
		},
	})
}

// ListFlags returns a guild's review queue.
func (s *Service) ListFlags(ctx context.Context, guildIDRaw string, openOnly bool, limit, offset int) ([]Flag, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.requireManageGuild(ctx, guildID); err != nil {
		return nil, err
	}
	flags, err := s.repo.ListFlags(ctx, guildID, openOnly, clampLimit(limit), clampOffset(offset))
	if err != nil {
		return nil, errors.Internal("failed to list automod flags", err)
	}
	return flags, nil
}

// ResolveFlag marks a flag reviewed.
func (s *Service) ResolveFlag(ctx context.Context, guildIDRaw, flagIDRaw string) error {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return err
	}
	flagID, err := parseUUID(flagIDRaw, "flag_id")
	if err != nil {
		return err
	}
	caller, err := s.requireManageGuild(ctx, guildID)
	if err != nil {
		return err
	}

	ok, err := s.repo.ResolveFlag(ctx, guildID, flagID, caller)
	if err != nil {
		return errors.Internal("failed to resolve automod flag", err)
	}
	if !ok {
		return errors.NotFound("automod flag not found or already resolved")
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: guildID.String(), UserID: caller.String(), Action: AuditFlagResolved,
		ResourceID: flagID.String(), ResourceType: "automod_flag",
	})
	return nil
}

// ---------------------------------------------------------------------------
// Validation
// ---------------------------------------------------------------------------

// Paging bounds for the flag and join-queue listings, mirroring the audit
// package's so an operator does not have to learn two.
const (
	defaultListLimit = 50
	maxListLimit     = 200
)

// clampLimit applies the listing bounds.
func clampLimit(limit int) int {
	if limit <= 0 {
		return defaultListLimit
	}
	if limit > maxListLimit {
		return maxListLimit
	}
	return limit
}

// clampOffset floors a negative offset at zero.
func clampOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	return offset
}

// ValidateRule checks and normalizes a rule before it is stored.
//
// It duplicates the CHECK constraints in migration 040 on purpose. The database
// is the backstop that makes a bad row impossible; this is what turns a
// violation into a message an operator can act on ("term 12 exceeds 100
// characters") instead of a constraint name. It also compiles the rule, which
// the database cannot do.
func ValidateRule(r *Rule) error {
	if r.GuildID == uuid.Nil {
		return errors.BadRequest("guild id is required")
	}
	r.Name = trimSpace(r.Name)
	if r.Name == "" || len(r.Name) > 100 {
		return errors.BadRequest("rule name must be 1-100 characters")
	}
	if !r.Trigger.Valid() {
		return errors.BadRequest("unknown automod trigger")
	}
	if r.Actions == 0 || r.Actions&^allActions != 0 {
		return errors.BadRequest("rule must specify at least one known action")
	}
	if !r.Actions.Has(ActionTimeout) {
		// Silently zeroing rather than rejecting: a client that sends a duration
		// alongside a non-timeout action has expressed a harmless redundancy, and
		// the database CHECK would otherwise reject the whole rule for it.
		r.TimeoutSecs = 0
	}
	if r.TimeoutSecs < 0 || r.TimeoutSecs > 2419200 {
		return errors.BadRequest("timeout must be between 0 and 28 days")
	}
	if len(r.Terms) > MaxTermsPerRule || len(r.AllowTerms) > MaxTermsPerRule {
		return errors.BadRequest(fmt.Sprintf("a rule may carry at most %d terms", MaxTermsPerRule))
	}
	if len(r.ExemptRoleIDs) > 50 {
		return errors.BadRequest("a rule may exempt at most 50 roles")
	}
	if len(r.ExemptChannelIDs) > 200 {
		return errors.BadRequest("a rule may exempt at most 200 channels")
	}

	// Compiling is the real validation: it is what proves the terms are within
	// the pattern budget and that a regex rule's patterns are valid RE2.
	if _, err := compileRule(r); err != nil {
		return errors.BadRequest("invalid automod rule: " + err.Error())
	}
	return nil
}

// validateConfig bounds the anti-raid parameters, mirroring migration 040's
// CHECKs with actionable messages.
func validateConfig(c *Config) error {
	if c.GuildID == uuid.Nil {
		return errors.BadRequest("guild id is required")
	}
	if c.RaidJoinWindowSecs < 10 || c.RaidJoinWindowSecs > 3600 {
		return errors.BadRequest("raid join window must be between 10 and 3600 seconds")
	}
	if c.RaidJoinThreshold < 2 {
		return errors.BadRequest("raid join threshold must be at least 2")
	}
	if c.RaidMinAccountAgeHours < 0 || c.RaidMinAccountAgeHours > 8760 {
		return errors.BadRequest("minimum account age must be between 0 and 8760 hours")
	}
	if c.RaidLockdownSecs < 0 || c.RaidLockdownSecs > 86400 {
		return errors.BadRequest("lockdown duration must be between 0 and 86400 seconds")
	}
	return nil
}

// callerID returns the authenticated caller, or an Unauthorized error.
func callerID(ctx context.Context) (uuid.UUID, error) {
	raw := interceptor.GetUserID(ctx)
	if raw == "" {
		return uuid.Nil, errors.Unauthorized("user not authenticated")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid user id")
	}
	return id, nil
}

// parseUUID parses an id, naming the field in the error.
func parseUUID(raw, field string) (uuid.UUID, error) {
	id, err := uuid.Parse(trimSpace(raw))
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid " + field)
	}
	return id, nil
}

// wrapWrite turns a storage error into the right typed error. A unique-violation
// on the name is the one case a client can fix, so it gets a Conflict rather
// than an Internal.
func wrapWrite(err error, what string) error {
	if isUniqueViolation(err) {
		return errors.Conflict("an automod rule with that name already exists")
	}
	return errors.Internal("failed to "+what, err)
}

// itoa is strconv.Itoa under a shorter name, used where a query is built.
func itoa(n int) string { return strconv.Itoa(n) }
