package automod

import (
	"context"
	"fmt"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/audit"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// JoinVerdict is what the raid detector says about one join.
//
// It deliberately has no "reject" value. Refusing a join outright loses the
// person: they see a generic failure, they have no way to appeal, and a raid
// detector tuned slightly too tight silently turns away every legitimate new
// member during a growth spurt. Admitting them into a flagged, reviewable state
// keeps them addressable — a moderator can approve them in one click, or remove
// them with the kick and ban machinery that already exists and already audits.
type JoinVerdict struct {
	// Queued is true when the joiner was held for moderator review.
	Queued bool
	// LockdownEngaged is true when THIS join tripped the detector. It is the
	// signal for announcing a lockdown, and it is true exactly once per
	// engagement rather than for every subsequent join.
	LockdownEngaged bool
	// Reason explains a queued join, for the review UI.
	Reason string
}

// ObserveJoin records a guild join and decides what to do about it.
//
// This is the anti-raid entry point, called by the composition root's guild
// gateway after a membership is written. It must be called AFTER the join
// commits, not before: the verdict is advisory (see JoinVerdict), so gating the
// write on it would give the detector a veto it is not accurate enough to hold.
//
// # What counts as a raid
//
// Joins are counted in a fixed window. When RaidMinAccountAgeHours is set, only
// accounts younger than that are counted — account age is the cheapest signal
// available at join time and the one that separates a coordinated wave of
// throwaway accounts from a link going viral. When it is zero, every join
// counts, which is the right configuration for a guild that never grows
// organically and the wrong one for a guild that does.
//
// # Failure behaviour
//
// The join counter lives in Redis. If it is unreachable the detector cannot
// count, and this returns "not queued" — automod fails open here as it does on
// the send path, because a guild nobody can join during a cache blip is an
// outage while a raid that goes undetected for thirty seconds is a cleanup job.
// The one thing that does NOT fail open is an already-engaged lockdown: that is
// a decision somebody or something already made and committed to Postgres, and
// it keeps being honoured whatever Redis is doing.
func (s *Service) ObserveJoin(ctx context.Context, guildID, userID uuid.UUID) (JoinVerdict, error) {
	cfg, err := s.repo.GetConfig(ctx, guildID)
	if err != nil {
		s.logger.Warn("automod: could not load raid config",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		return JoinVerdict{}, nil
	}
	if !cfg.Enabled || !cfg.RaidEnabled {
		return JoinVerdict{}, nil
	}

	accountAge := s.accountAge(ctx, userID)

	// An engaged lockdown short-circuits: while one is in force every joiner is
	// treated the same way, and there is no point re-running the detector that
	// engaged it.
	active, err := s.activeLockdown(ctx, guildID)
	if err != nil {
		s.logger.Warn("automod: could not read lockdown state",
			zap.String("guild_id", guildID.String()), zap.Error(err))
	}
	if active != nil {
		return s.handleLockdownJoin(ctx, cfg, guildID, userID, accountAge, false), nil
	}

	count, counted, err := s.countJoin(ctx, cfg, guildID, accountAge)
	if err != nil {
		s.logger.Warn("automod: join counter unavailable; raid detection skipped",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		return JoinVerdict{}, nil
	}
	if !counted || count < int64(cfg.RaidJoinThreshold) {
		return JoinVerdict{}, nil
	}

	if _, err := s.engageLockdown(ctx, cfg, guildID, nil, int(count), fmt.Sprintf(
		"%d joins in %ds exceeded the threshold of %d",
		count, cfg.RaidJoinWindowSecs, cfg.RaidJoinThreshold)); err != nil {
		return JoinVerdict{}, nil
	}
	v := s.handleLockdownJoin(ctx, cfg, guildID, userID, accountAge, true)
	v.LockdownEngaged = true
	return v, nil
}

// countJoin increments the guild's join counter and reports the count.
//
// The second return says whether this join was counted at all: with an account
// age floor configured, joins by established accounts are deliberately not
// counted, so a guild admitting a hundred long-standing members in a minute does
// not trip a detector aimed at throwaways.
func (s *Service) countJoin(ctx context.Context, cfg Config, guildID uuid.UUID, accountAge time.Duration) (int64, bool, error) {
	if cfg.RaidMinAccountAgeHours > 0 &&
		accountAge >= time.Duration(cfg.RaidMinAccountAgeHours)*time.Hour {
		return 0, false, nil
	}
	n, err := s.counters.count(ctx, joinKey(guildID),
		time.Duration(cfg.RaidJoinWindowSecs)*time.Second)
	if err != nil {
		return 0, false, err
	}
	return n, true, nil
}

// handleLockdownJoin applies the lockdown policy to one joiner.
func (s *Service) handleLockdownJoin(ctx context.Context, cfg Config, guildID, userID uuid.UUID, age time.Duration, tripped bool) JoinVerdict {
	if !cfg.RaidQueueJoins {
		return JoinVerdict{}
	}

	reason := "joined during an anti-raid lockdown"
	if tripped {
		reason = "join that tripped the anti-raid threshold"
	}
	entry := JoinQueueEntry{
		GuildID: guildID, UserID: userID,
		AccountAgeSecs: int64(age / time.Second), Reason: reason,
	}
	if err := s.repo.QueueJoin(ctx, entry); err != nil {
		s.logger.Error("automod: could not queue joiner for review",
			zap.String("guild_id", guildID.String()),
			zap.String("user_id", userID.String()), zap.Error(err))
		return JoinVerdict{}
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: guildID.String(), UserID: SystemActor, Action: AuditJoinQueued,
		ResourceID: userID.String(), ResourceType: "user",
		Metadata: map[string]interface{}{
			"reason":           reason,
			"account_age_secs": entry.AccountAgeSecs,
		},
	})
	return JoinVerdict{Queued: true, Reason: reason}
}

// accountAge returns how old a joiner's account is, or zero when it cannot be
// determined.
//
// Zero — "brand new" — is the safe direction for an unreadable account: the age
// floor exists to catch throwaways, and defaulting an unknown age to "ancient"
// would let exactly the rows an attacker can influence opt themselves out of the
// check.
func (s *Service) accountAge(ctx context.Context, userID uuid.UUID) time.Duration {
	created, err := s.repo.AccountCreatedAt(ctx, userID)
	if err != nil {
		s.logger.Warn("automod: could not read account age",
			zap.String("user_id", userID.String()), zap.Error(err))
		return 0
	}
	age := time.Since(created)
	if age < 0 {
		return 0
	}
	return age
}

// activeLockdown returns a guild's lockdown if one is engaged and has not
// lapsed, releasing a lapsed one on the way past.
//
// # Auto-release, and why it is the default
//
// A lockdown engaged by RaidLockdownSecs releases itself. That is the more
// dangerous-looking of the two options and it is still the right default. A raid
// is bursty and bounded: the attackers leave, or get banned, and the guild has
// to return to normal. Manual-only release means the recovery is gated on a
// moderator being awake, so an attack lasting three minutes at 04:00 costs the
// guild its morning — and, worse, whoever eventually notices has no information
// the server did not already have. The failure mode of auto-release is that a
// second wave arrives after the deadline and re-engages the lockdown, which is
// self-correcting and costs one more audit entry. The failure mode of
// manual-only release is an outage nobody is watching, which is not.
//
// An operator who wants the other policy sets RaidLockdownSecs to 0 and the
// lockdown holds until ReleaseLockdown is called. That option exists because a
// guild under sustained, targeted attack genuinely does want a human in the
// loop — but it is a choice, not the thing you get by not choosing.
//
// Expiry is settled on read rather than by a sweeper, which is why this method
// can delete: the only moment the answer matters is the moment somebody asks,
// and a background job would be a second source of truth that lags.
func (s *Service) activeLockdown(ctx context.Context, guildID uuid.UUID) (*Lockdown, error) {
	l, err := s.repo.GetLockdown(ctx, guildID)
	if err != nil || l == nil {
		return nil, err
	}
	if !l.Expired(time.Now()) {
		return l, nil
	}

	if _, err := s.repo.ReleaseLockdown(ctx, guildID); err != nil {
		// The lockdown has lapsed by its own terms; failing to delete the row is
		// a cleanup problem, not a reason to keep enforcing it.
		s.logger.Warn("automod: could not clear a lapsed lockdown",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		return nil, nil
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: guildID.String(), UserID: SystemActor, Action: AuditLockdownReleased,
		ResourceID: guildID.String(), ResourceType: "guild",
		Metadata: map[string]interface{}{"reason": "lockdown duration elapsed"},
	})
	return nil, nil
}

// engageLockdown starts or extends a lockdown and records it.
func (s *Service) engageLockdown(ctx context.Context, cfg Config, guildID uuid.UUID, by *uuid.UUID, joinCount int, reason string) (*Lockdown, error) {
	var expires *time.Time
	if cfg.RaidLockdownSecs > 0 {
		t := time.Now().Add(time.Duration(cfg.RaidLockdownSecs) * time.Second)
		expires = &t
	}

	l, err := s.repo.EngageLockdown(ctx, Lockdown{
		GuildID: guildID, ExpiresAt: expires, EngagedBy: by,
		Reason: reason, JoinCount: joinCount,
	})
	if err != nil {
		s.logger.Error("automod: could not engage lockdown",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		return nil, err
	}

	actor := SystemActor
	if by != nil {
		actor = by.String()
	}
	meta := map[string]interface{}{"reason": reason, "join_count": joinCount}
	if l.ExpiresAt != nil {
		meta["expires_at"] = l.ExpiresAt.UTC().Format(time.RFC3339)
	} else {
		meta["expires_at"] = "manual release required"
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: guildID.String(), UserID: actor, Action: AuditLockdownEngaged,
		ResourceID: guildID.String(), ResourceType: "guild", Metadata: meta,
	})
	s.logger.Warn("automod: anti-raid lockdown engaged",
		zap.String("guild_id", guildID.String()), zap.String("reason", reason))
	return l, nil
}

// InviteAllowed is the gate the invite paths consult: it returns a Forbidden
// error while a lockdown is engaged and nil otherwise.
//
// Pausing invites is the single most useful thing a lockdown does. A raid is
// usually distributed through one invite link, so revoking the link's usefulness
// for ten minutes ends the wave at its source rather than dealing with each
// account as it arrives.
//
// A storage failure here returns nil — invites keep working. That is the same
// fail-open call made everywhere else in this package: refusing every invite in
// the system because one query failed would be a far larger incident than the
// one it is protecting against.
func (s *Service) InviteAllowed(ctx context.Context, guildID uuid.UUID) error {
	l, err := s.activeLockdown(ctx, guildID)
	if err != nil {
		s.logger.Warn("automod: could not check lockdown for invite",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		return nil
	}
	if l == nil {
		return nil
	}
	return errors.Forbidden("this guild is under an anti-raid lockdown; invites are paused")
}

// GetLockdown returns a guild's lockdown state, or nil when none is engaged.
func (s *Service) GetLockdown(ctx context.Context, guildIDRaw string) (*Lockdown, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.requireManageGuild(ctx, guildID); err != nil {
		return nil, err
	}
	l, err := s.activeLockdown(ctx, guildID)
	if err != nil {
		return nil, errors.Internal("failed to read lockdown state", err)
	}
	return l, nil
}

// EngageLockdown lets a moderator lock a guild down by hand, without waiting for
// the detector to notice.
//
// durationSecs overrides the configured duration; zero means the lockdown holds
// until it is released. A manual lockdown is the case where holding indefinitely
// is genuinely reasonable — a person made the decision and that same person can
// undo it — which is why the manual path defaults to no expiry while the
// automatic one defaults to a deadline.
func (s *Service) EngageLockdown(ctx context.Context, guildIDRaw string, durationSecs int, reason string) (*Lockdown, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	caller, err := s.requireManageGuild(ctx, guildID)
	if err != nil {
		return nil, err
	}
	if durationSecs < 0 || durationSecs > 86400 {
		return nil, errors.BadRequest("lockdown duration must be between 0 and 86400 seconds")
	}
	if reason = trimSpace(reason); reason == "" {
		reason = "engaged manually"
	}

	cfg := Config{RaidLockdownSecs: durationSecs}
	l, err := s.engageLockdown(ctx, cfg, guildID, &caller, 0, truncate(reason, 500))
	if err != nil {
		return nil, errors.Internal("failed to engage lockdown", err)
	}
	return l, nil
}

// ReleaseLockdown ends a lockdown early.
func (s *Service) ReleaseLockdown(ctx context.Context, guildIDRaw string) error {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return err
	}
	caller, err := s.requireManageGuild(ctx, guildID)
	if err != nil {
		return err
	}

	ok, err := s.repo.ReleaseLockdown(ctx, guildID)
	if err != nil {
		return errors.Internal("failed to release lockdown", err)
	}
	if !ok {
		return errors.NotFound("no lockdown is engaged for this guild")
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: guildID.String(), UserID: caller.String(), Action: AuditLockdownReleased,
		ResourceID: guildID.String(), ResourceType: "guild",
		Metadata: map[string]interface{}{"reason": "released by moderator"},
	})
	return nil
}

// ListJoinQueue returns the joiners held for review, oldest first.
func (s *Service) ListJoinQueue(ctx context.Context, guildIDRaw string, openOnly bool, limit, offset int) ([]JoinQueueEntry, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	if _, err := s.requireManageGuild(ctx, guildID); err != nil {
		return nil, err
	}
	entries, err := s.repo.ListJoinQueue(ctx, guildID, openOnly, clampLimit(limit), clampOffset(offset))
	if err != nil {
		return nil, errors.Internal("failed to list the join queue", err)
	}
	return entries, nil
}

// ResolveJoin records a moderator's decision about a queued joiner.
//
// It records the decision and nothing else. Removing a rejected member is a kick
// or a ban, both of which already exist in the guilds service with their own
// permission checks (KICK_MEMBERS, BAN_MEMBERS) and their own audit entries.
// Doing it from here would let MANAGE_GUILD alone remove members through a
// review screen, which is a quieter way of granting KICK_MEMBERS than granting
// it.
func (s *Service) ResolveJoin(ctx context.Context, guildIDRaw, userIDRaw string, approved bool) error {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return err
	}
	userID, err := parseUUID(userIDRaw, "user_id")
	if err != nil {
		return err
	}
	caller, err := s.requireManageGuild(ctx, guildID)
	if err != nil {
		return err
	}

	ok, err := s.repo.ResolveJoin(ctx, guildID, userID, caller, approved)
	if err != nil {
		return errors.Internal("failed to resolve the queued join", err)
	}
	if !ok {
		return errors.NotFound("no pending join-queue entry for that user")
	}
	s.writeAudit(ctx, audit.Event{
		GuildID: guildID.String(), UserID: caller.String(), Action: AuditJoinResolved,
		ResourceID: userID.String(), ResourceType: "user",
		Metadata: map[string]interface{}{"approved": approved},
	})
	return nil
}
