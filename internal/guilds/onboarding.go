package guilds

import (
	"context"
	stderrors "errors"
	"strconv"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/common/logging"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// Onboarding is a guild's configuration for what happens to somebody between
// accepting an invite and becoming a participating member.
//
// A guild with no guild_onboarding row uses defaultOnboarding(), so the zero
// configuration costs no write and no migration backfill.
//
// ConfiguredBy is the administrator whose authority every automatic grant
// borrows. It is nil once that account is deleted, which disables the grants —
// see roles.Service.AuthorizeRoleGrant for why an unattributed grant must fail
// closed rather than proceed.
type Onboarding struct {
	WelcomeEnabled   bool
	WelcomeChannelID *uuid.UUID
	WelcomeMessage   string

	ScreeningEnabled bool
	ScreeningRules   string
	ScreenedRoleID   *uuid.UUID

	AutoRoleIDs  []uuid.UUID
	ConfiguredBy *uuid.UUID
	UpdatedAt    time.Time
}

// Screening is one member's view of a guild's rules: what they must agree to and
// whether they have.
//
// Accepted is a record of agreement, NOT the gate. What actually gates
// participation is whether the member holds the guild's screened role, which the
// ordinary permission resolver already answers. Keeping the two separate lets a
// moderator revoke the role from somebody who misbehaved without erasing the
// fact that they did agree.
type Screening struct {
	Required bool
	Rules    string
	Accepted bool
}

// defaultOnboarding is the configuration a guild has before anyone touches it:
// nothing happens on join. It matches the guild_onboarding column defaults, so a
// guild configured through this service and one created by a raw INSERT agree.
func defaultOnboarding() Onboarding { return Onboarding{} }

// maxWelcomeMessageLength and maxScreeningRulesLength bound the two free-text
// fields. They are generous — a rules text is genuinely long — but they exist so
// neither column can be used as general-purpose storage by a client that has
// MANAGE_GUILD anyway.
const (
	maxWelcomeMessageLength = 2000
	maxScreeningRulesLength = 8000
)

// maxAutoRoles caps how many roles a single join may grant.
//
// The bound is about the join path, not about taste: every auto-role is an
// authorization round trip plus a write, and a guild that configured fifty of
// them would add fifty of each to the latency of accepting an invite.
const maxAutoRoles = 10

// AuditGuildOnboardingUpdate records a change to the welcome, auto-role or
// screening configuration. It is in the same vocabulary as the other audit
// actions this package writes (see audit.go) because it is an administrative act
// with the same blast radius as a settings change: it decides what every future
// member is handed on arrival.
const AuditGuildOnboardingUpdate = "guild.onboarding_update"

// RoleAuthority grants roles on behalf of the administrator who configured the
// grant, and answers whether such a configuration is allowed in the first place.
//
// It is an interface here, and injected, because role storage and the hierarchy
// rules belong to internal/roles: this package knows WHICH roles a guild wants
// handed out on join, and knows nothing whatsoever about whether that is
// permitted. Duplicating the rank comparison and the "cannot grant what you
// lack" rule locally would be a second implementation of the security core, and
// second implementations drift.
//
// *roles.Service satisfies it. The composition root installs it with
// SetRoleAuthority; there is no adapter type because the signatures were chosen
// to match.
//
// Every method takes the configurer explicitly rather than reading an identity
// from the context. An auto-role fires during somebody else's invite
// acceptance and a screening grant during the joiner's own request, so the
// context identity is never the authority — passing it implicitly would be
// passing the wrong one.
type RoleAuthority interface {
	// AuthorizeRoleGrant reports whether configurerID may hand roleID out
	// automatically in guildID, right now.
	AuthorizeRoleGrant(ctx context.Context, guildID, configurerID, roleID uuid.UUID) error

	// AuthorizeScreeningRole additionally requires that the role would actually
	// gate something: @everyone must not already grant the participation
	// permissions, and the role must add something to it.
	AuthorizeScreeningRole(ctx context.Context, guildID, configurerID, roleID uuid.UUID) error

	// GrantRole re-checks AuthorizeRoleGrant and then gives roleID to userID,
	// invalidating the permission cache. Granting a role the member already holds
	// succeeds and does nothing.
	GrantRole(ctx context.Context, guildID, configurerID, roleID, userID uuid.UUID) error
}

// SetRoleAuthority installs the role granter used by auto-roles and member
// screening. Until it is called, configuring either is refused and neither
// fires — failing closed, like every other unwired dependency in this package.
func (s *Service) SetRoleAuthority(a RoleAuthority) { s.roleAuth = a }

// roleAuthority returns the installed granter or an error.
//
// The direction matters for the same reason it does in Service.checker: a
// missing granter must mean "this guild's onboarding does not hand out roles",
// which is a visible, reported problem, and never "hand them out unchecked".
func (s *Service) roleAuthority() (RoleAuthority, error) {
	if s.roleAuth == nil {
		return nil, errors.Internal("role authority not configured", nil)
	}
	return s.roleAuth, nil
}

// WelcomeSender posts a guild's welcome message.
//
// Like VoiceEvictor, it is a one-method interface satisfied by an adapter in the
// composition root, because posting a message belongs to internal/chat and this
// package must not depend on it. The adapter is also where the question "who is
// the author of a message the server sent?" is answered — this package supplies
// the channel, the recipient and the rendered text, and nothing else.
//
// The contract is best-effort. A welcome message that fails to post must never
// undo the join that prompted it: the member is already in the guild and the
// MemberJoined event has already gone out.
type WelcomeSender interface {
	SendWelcome(ctx context.Context, guildID, channelID, userID uuid.UUID, content string) error
}

// SetWelcomeSender installs the welcome-message poster. Until it is called,
// welcome messages are silently not sent; everything else about onboarding still
// works, which is why this is a setter rather than a constructor argument.
func (s *Service) SetWelcomeSender(w WelcomeSender) { s.welcome = w }

// ---------------------------------------------------------------------------
// The join hook
// ---------------------------------------------------------------------------

// applyOnboarding runs a guild's arrival flow for a member who has just been
// added. It is called from AddMember, which is the single join path every route
// funnels through, so an invite-driven join and any other kind get the same
// treatment.
//
// It never returns an error, and that is a decision rather than laziness: by the
// time it runs the membership row has committed and MemberJoined has been
// broadcast. There is no rollback available and no caller who could act on a
// failure, so each step is best-effort and logs. A guild whose auto-role is
// misconfigured must still admit its members.
//
// Auto-roles are granted synchronously because they are part of what the member
// IS — a client that re-reads its permissions the instant it sees MemberJoined
// should see them. The welcome message is dispatched detached, because it is
// cosmetic and a chat write has no business adding latency to accepting an
// invite.
func (s *Service) applyOnboarding(ctx context.Context, guildID, userID uuid.UUID) {
	ob, err := s.repo.GetOnboarding(ctx, guildID)
	if err != nil {
		logging.FromContext(ctx).Warn("guilds: failed to load onboarding configuration",
			zap.String("guild_id", guildID.String()), zap.Error(err))
		return
	}

	s.grantAutoRoles(ctx, guildID, userID, ob)
	s.sendWelcome(ctx, guildID, userID, ob)
}

// grantAutoRoles hands the guild's configured auto-roles to a new member.
//
// Each grant is re-authorized against the configuring administrator's CURRENT
// standing by RoleAuthority.GrantRole, so a configuration written by somebody
// who has since been demoted, stripped of MANAGE_ROLES or removed from the guild
// stops handing out roles. That re-check is the reason this cannot simply insert
// role_members rows.
//
// One failing role does not stop the others: they are independent grants, and
// abandoning the rest because of one would make the outcome depend on row order.
func (s *Service) grantAutoRoles(ctx context.Context, guildID, userID uuid.UUID, ob Onboarding) {
	if len(ob.AutoRoleIDs) == 0 {
		return
	}
	auth, err := s.roleAuthority()
	if err != nil {
		logging.FromContext(ctx).Error("guilds: auto-roles configured but no role authority is wired",
			zap.String("guild_id", guildID.String()))
		return
	}

	configurer := derefUUIDValue(ob.ConfiguredBy)
	for _, roleID := range ob.AutoRoleIDs {
		if err := auth.GrantRole(ctx, guildID, configurer, roleID, userID); err != nil {
			logging.FromContext(ctx).Warn("guilds: auto-role grant refused",
				zap.String("guild_id", guildID.String()),
				zap.String("user_id", userID.String()),
				zap.String("role_id", roleID.String()),
				zap.Error(err))
		}
	}
}

// sendWelcome renders and dispatches the guild's welcome message.
//
// The send is detached from the request context and runs in its own goroutine
// for the same reason broadcastToGuild is: it outlives the RPC that triggered
// it, and inheriting a context cancelled when the handler returns would drop
// most of them.
func (s *Service) sendWelcome(ctx context.Context, guildID, userID uuid.UUID, ob Onboarding) {
	if s.welcome == nil || !ob.WelcomeEnabled || ob.WelcomeChannelID == nil || ob.WelcomeMessage == "" {
		return
	}
	channelID := *ob.WelcomeChannelID

	detached := context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(detached, 10*time.Second)
		defer cancel()

		content, err := s.renderWelcome(ctx, guildID, userID, ob.WelcomeMessage)
		if err != nil {
			logging.FromContext(ctx).Warn("guilds: failed to render welcome message",
				zap.String("guild_id", guildID.String()), zap.Error(err))
			return
		}
		if err := s.welcome.SendWelcome(ctx, guildID, channelID, userID, content); err != nil {
			logging.FromContext(ctx).Warn("guilds: failed to post welcome message",
				zap.String("guild_id", guildID.String()),
				zap.String("channel_id", channelID.String()),
				zap.Error(err))
		}
	}()
}

// The placeholders a welcome message may contain. They are substituted, not
// evaluated: there is no expression language here, and a template that names an
// unknown placeholder simply keeps the literal text.
const (
	// welcomePlaceholderUser becomes an @handle mention of the joining member.
	welcomePlaceholderUser = "{user}"
	// welcomePlaceholderGuild becomes the guild's name.
	welcomePlaceholderGuild = "{guild}"
	// welcomePlaceholderCount becomes the guild's member count after the join.
	welcomePlaceholderCount = "{member_count}"
)

// renderWelcome substitutes the placeholders in a welcome template.
//
// {user} renders as "@handle" rather than a raw id because that is the mention
// syntax messaging/mentions actually parses; the composition root's adapter
// additionally passes the member's id as an explicit mention target, so the ping
// lands even if the handle is later changed.
func (s *Service) renderWelcome(ctx context.Context, guildID, userID uuid.UUID, template string) (string, error) {
	out := template

	if strings.Contains(out, welcomePlaceholderUser) {
		handle, err := s.repo.userHandle(ctx, userID)
		if err != nil {
			return "", err
		}
		out = strings.ReplaceAll(out, welcomePlaceholderUser, "@"+handle)
	}
	if strings.Contains(out, welcomePlaceholderGuild) || strings.Contains(out, welcomePlaceholderCount) {
		guild, err := s.repo.GetByID(ctx, guildID)
		if err != nil {
			return "", err
		}
		out = strings.ReplaceAll(out, welcomePlaceholderGuild, guild.Name)
		out = strings.ReplaceAll(out, welcomePlaceholderCount, strconv.Itoa(guild.MemberCount))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Configuration RPCs
// ---------------------------------------------------------------------------

// GetOnboarding returns a guild's onboarding configuration. Requires
// MANAGE_GUILD: the configuration names roles and the channel the welcome is
// posted to, which is administration. A member who only needs to read the rules
// uses GetMemberScreening.
func (s *Service) GetOnboarding(ctx context.Context, guildID string) (Onboarding, error) {
	cc, err := s.requirePerm(ctx, guildID, permissions.ManageGuild)
	if err != nil {
		return Onboarding{}, err
	}
	return s.repo.GetOnboarding(ctx, cc.guild.ID)
}

// OnboardingUpdate is a partial update: a nil pointer leaves that field alone.
//
// The two id fields accept "" to mean "clear it", which is the only way to unset
// them — the same convention UpdateGuild uses for its channel pointers.
//
// AutoRoleIDs is a pointer to a slice rather than a slice because the set is
// replaced wholesale, and a bare nil slice cannot say whether the caller meant
// "leave the auto-roles alone" or "there should be none".
type OnboardingUpdate struct {
	WelcomeEnabled   *bool
	WelcomeChannelID *string
	WelcomeMessage   *string

	ScreeningEnabled *bool
	ScreeningRules   *string
	ScreenedRoleID   *string

	AutoRoleIDs *[]string
}

// UpdateOnboarding applies a partial update to a guild's onboarding
// configuration and returns the result. Requires MANAGE_GUILD.
//
// Every role named by the update is authorized against the CALLER before it is
// stored, which is the configuration-time half of the escalation defence: an
// administrator may not wire up an auto-role or a screening role they could not
// assign by hand, and in particular may not point one at a role carrying
// permissions they do not themselves hold. (The other half runs at grant time,
// because the caller may be demoted afterwards; see RoleAuthority.)
//
// The caller becomes the configuration's configured_by. That is not merely
// attribution — it is the identity every later grant borrows authority from — so
// touching any part of the configuration transfers responsibility for all of it
// to whoever touched it last. Anything else would let an administrator edit only
// the welcome text and leave someone else's name attached to the role grants.
func (s *Service) UpdateOnboarding(ctx context.Context, guildID string, u OnboardingUpdate) (Onboarding, error) {
	cc, err := s.requirePerm(ctx, guildID, permissions.ManageGuild)
	if err != nil {
		return Onboarding{}, err
	}
	caller := cc.member.UserID

	next, err := s.repo.GetOnboarding(ctx, cc.guild.ID)
	if err != nil {
		return Onboarding{}, err
	}
	if err := applyOnboardingUpdate(&next, u); err != nil {
		return Onboarding{}, err
	}
	if err := s.validateOnboarding(ctx, cc.guild.ID, caller, next); err != nil {
		return Onboarding{}, err
	}

	next.ConfiguredBy = &caller
	if err := s.repo.UpsertOnboarding(ctx, cc.guild.ID, next); err != nil {
		return Onboarding{}, errors.Internal("failed to update onboarding configuration", err)
	}

	s.auditGuildAction(ctx, cc.guild.ID, caller, AuditGuildOnboardingUpdate, map[string]interface{}{
		"welcome_enabled":   next.WelcomeEnabled,
		"screening_enabled": next.ScreeningEnabled,
		"auto_role_count":   len(next.AutoRoleIDs),
		"screened_role_id":  derefUUID(next.ScreenedRoleID),
	})

	return s.repo.GetOnboarding(ctx, cc.guild.ID)
}

// applyOnboardingUpdate folds a partial update into the current configuration,
// validating only what can be checked without I/O (parsing, lengths, counts).
func applyOnboardingUpdate(ob *Onboarding, u OnboardingUpdate) error {
	if u.WelcomeEnabled != nil {
		ob.WelcomeEnabled = *u.WelcomeEnabled
	}
	if u.WelcomeMessage != nil {
		if len(*u.WelcomeMessage) > maxWelcomeMessageLength {
			return errors.BadRequest("welcome_message is too long")
		}
		ob.WelcomeMessage = *u.WelcomeMessage
	}
	if u.WelcomeChannelID != nil {
		id, err := optionalUUID(*u.WelcomeChannelID, "welcome_channel_id")
		if err != nil {
			return err
		}
		ob.WelcomeChannelID = id
	}

	if u.ScreeningEnabled != nil {
		ob.ScreeningEnabled = *u.ScreeningEnabled
	}
	if u.ScreeningRules != nil {
		if len(*u.ScreeningRules) > maxScreeningRulesLength {
			return errors.BadRequest("screening_rules is too long")
		}
		ob.ScreeningRules = *u.ScreeningRules
	}
	if u.ScreenedRoleID != nil {
		id, err := optionalUUID(*u.ScreenedRoleID, "screened_role_id")
		if err != nil {
			return err
		}
		ob.ScreenedRoleID = id
	}

	if u.AutoRoleIDs != nil {
		ids, err := parseAutoRoleIDs(*u.AutoRoleIDs)
		if err != nil {
			return err
		}
		ob.AutoRoleIDs = ids
	}
	return nil
}

// parseAutoRoleIDs parses and de-duplicates the auto-role set, preserving the
// caller's order so the stored configuration reads back the way it was written.
func parseAutoRoleIDs(raw []string) ([]uuid.UUID, error) {
	if len(raw) > maxAutoRoles {
		return nil, errors.BadRequest("too many auto-roles; at most " + strconv.Itoa(maxAutoRoles))
	}
	seen := make(map[uuid.UUID]bool, len(raw))
	out := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		id, err := parseUUIDField(r, "role_id")
		if err != nil {
			return nil, err
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

// validateOnboarding checks the configuration a caller is about to store: the
// coherence rules first (they need no I/O and produce the clearest messages),
// then the authorization of every role it names.
func (s *Service) validateOnboarding(ctx context.Context, guildID, caller uuid.UUID, ob Onboarding) error {
	if ob.WelcomeEnabled {
		if ob.WelcomeChannelID == nil {
			return errors.BadRequest("welcome_channel_id is required when the welcome message is enabled")
		}
		if strings.TrimSpace(ob.WelcomeMessage) == "" {
			return errors.BadRequest("welcome_message is required when the welcome message is enabled")
		}
	}
	if ob.WelcomeChannelID != nil {
		// The channel is verified against the guild rather than trusted. This
		// package otherwise never reads channels, but a welcome posted into a
		// channel belonging to some other guild would leak the joiner's arrival —
		// and the id arrives from the client, so it is not a fact, it is a claim.
		if err := s.repo.requireChannelInGuild(ctx, guildID, *ob.WelcomeChannelID); err != nil {
			return err
		}
	}

	if ob.ScreeningEnabled {
		if ob.ScreenedRoleID == nil {
			return errors.BadRequest("screened_role_id is required when member screening is enabled")
		}
		if strings.TrimSpace(ob.ScreeningRules) == "" {
			return errors.BadRequest("screening_rules is required when member screening is enabled")
		}
	}

	if ob.ScreenedRoleID != nil {
		for _, id := range ob.AutoRoleIDs {
			// Granting the screened role on arrival would let every joiner past the
			// gate without ever seeing the rules, which is not a misconfiguration a
			// guild should be able to reach by accident.
			if id == *ob.ScreenedRoleID {
				return errors.BadRequest(
					"the screened role cannot also be an auto-role; that would grant it before the rules are accepted")
			}
		}
	}

	if ob.ScreenedRoleID == nil && len(ob.AutoRoleIDs) == 0 {
		return nil
	}
	auth, err := s.roleAuthority()
	if err != nil {
		return err
	}
	if ob.ScreenedRoleID != nil {
		if err := auth.AuthorizeScreeningRole(ctx, guildID, caller, *ob.ScreenedRoleID); err != nil {
			return err
		}
	}
	for _, id := range ob.AutoRoleIDs {
		if err := auth.AuthorizeRoleGrant(ctx, guildID, caller, id); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Screening RPCs
// ---------------------------------------------------------------------------

// GetMemberScreening returns the caller's own view of a guild's rules. Members
// only — and deliberately available to a member who has not accepted yet, since
// they are the entire audience for it.
func (s *Service) GetMemberScreening(ctx context.Context, guildID string) (Screening, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return Screening{}, err
	}
	return s.screeningFor(ctx, cc.guild.ID, cc.member.UserID)
}

// AcceptMemberScreening records the caller's agreement to a guild's rules and
// grants them the screened role.
//
// The grant happens BEFORE the acceptance is recorded, and the order is the
// point: if the grant is refused — because the configuring administrator has
// since been demoted, or the screened role has been deleted — no acceptance row
// is written, so the member is not left holding a receipt for access they never
// received. Re-accepting is idempotent: the grant is a no-op and the timestamp
// refreshes.
//
// Note what this method does NOT do: it does not consult the acceptance table
// before granting. The table is a record of agreement, not the gate, so an
// administrator who revoked the screened role from a member can have them
// re-accept to get it back rather than having to delete a row nobody can see.
func (s *Service) AcceptMemberScreening(ctx context.Context, guildID string) (Screening, error) {
	cc, err := s.resolve(ctx, guildID)
	if err != nil {
		return Screening{}, err
	}

	ob, err := s.repo.GetOnboarding(ctx, cc.guild.ID)
	if err != nil {
		return Screening{}, err
	}
	if !ob.ScreeningEnabled {
		return Screening{}, errors.BadRequest("this guild does not require member screening")
	}
	if ob.ScreenedRoleID == nil {
		// Reachable only by deleting the screened role, which sets the column NULL.
		return Screening{}, errors.Internal(
			"member screening is enabled but its role no longer exists; an administrator must reconfigure it", nil)
	}

	auth, err := s.roleAuthority()
	if err != nil {
		return Screening{}, err
	}
	if err := auth.GrantRole(ctx, cc.guild.ID, derefUUIDValue(ob.ConfiguredBy),
		*ob.ScreenedRoleID, cc.member.UserID); err != nil {
		return Screening{}, err
	}

	if err := s.repo.RecordScreeningAcceptance(ctx, cc.guild.ID, cc.member.UserID); err != nil {
		return Screening{}, errors.Internal("failed to record screening acceptance", err)
	}

	return s.screeningFor(ctx, cc.guild.ID, cc.member.UserID)
}

// screeningFor builds one member's screening view. The rules text is returned
// even when screening is disabled, so a client can render what a guild once
// asked without a second call; Required is what says whether it is in force.
func (s *Service) screeningFor(ctx context.Context, guildID, userID uuid.UUID) (Screening, error) {
	ob, err := s.repo.GetOnboarding(ctx, guildID)
	if err != nil {
		return Screening{}, err
	}
	accepted, err := s.repo.HasAcceptedScreening(ctx, guildID, userID)
	if err != nil {
		return Screening{}, errors.Internal("failed to read screening acceptance", err)
	}
	return Screening{
		Required: ob.ScreeningEnabled,
		Rules:    ob.ScreeningRules,
		Accepted: accepted,
	}, nil
}

// ---------------------------------------------------------------------------
// Storage
// ---------------------------------------------------------------------------

// GetOnboarding returns a guild's onboarding configuration, or the defaults when
// it has never been configured. It is uncached: it is read once per join, which
// is not a hot path, and a stale auto-role set would hand out roles a guild has
// already removed.
func (r *Repository) GetOnboarding(ctx context.Context, guildID uuid.UUID) (Onboarding, error) {
	ob := defaultOnboarding()

	err := r.pool.QueryRow(ctx, `
		SELECT welcome_enabled, welcome_channel_id, welcome_message,
		       screening_enabled, screening_rules, screened_role_id,
		       configured_by, updated_at
		FROM guild_onboarding WHERE guild_id = $1
	`, guildID).Scan(
		&ob.WelcomeEnabled, &ob.WelcomeChannelID, &ob.WelcomeMessage,
		&ob.ScreeningEnabled, &ob.ScreeningRules, &ob.ScreenedRoleID,
		&ob.ConfiguredBy, &ob.UpdatedAt,
	)
	if err != nil && !stderrors.Is(err, pgx.ErrNoRows) {
		return Onboarding{}, errors.Internal("failed to load onboarding configuration", err)
	}

	ids, err := r.listAutoRoles(ctx, guildID)
	if err != nil {
		return Onboarding{}, errors.Internal("failed to load auto-roles", err)
	}
	ob.AutoRoleIDs = ids
	return ob, nil
}

// listAutoRoles reads a guild's auto-role set in configuration order.
func (r *Repository) listAutoRoles(ctx context.Context, guildID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT role_id FROM guild_auto_roles WHERE guild_id = $1 ORDER BY created_at, role_id`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// UpsertOnboarding persists a guild's configuration in one transaction: the
// scalar row is upserted and the auto-role set is fully replaced
// (delete-then-insert, so removing a role is expressible), matching how
// UpdateSettings handles word filters.
func (r *Repository) UpsertOnboarding(ctx context.Context, guildID uuid.UUID, ob Onboarding) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		INSERT INTO guild_onboarding
			(guild_id, welcome_enabled, welcome_channel_id, welcome_message,
			 screening_enabled, screening_rules, screened_role_id, configured_by, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW())
		ON CONFLICT (guild_id) DO UPDATE SET
			welcome_enabled = EXCLUDED.welcome_enabled,
			welcome_channel_id = EXCLUDED.welcome_channel_id,
			welcome_message = EXCLUDED.welcome_message,
			screening_enabled = EXCLUDED.screening_enabled,
			screening_rules = EXCLUDED.screening_rules,
			screened_role_id = EXCLUDED.screened_role_id,
			configured_by = EXCLUDED.configured_by,
			updated_at = NOW()
	`, guildID, ob.WelcomeEnabled, ob.WelcomeChannelID, ob.WelcomeMessage,
		ob.ScreeningEnabled, ob.ScreeningRules, ob.ScreenedRoleID, ob.ConfiguredBy,
	); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `DELETE FROM guild_auto_roles WHERE guild_id = $1`, guildID); err != nil {
		return err
	}
	for _, roleID := range ob.AutoRoleIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO guild_auto_roles (guild_id, role_id, configured_by)
			VALUES ($1, $2, $3) ON CONFLICT DO NOTHING
		`, guildID, roleID, ob.ConfiguredBy); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// HasAcceptedScreening reports whether a member has agreed to a guild's rules.
func (r *Repository) HasAcceptedScreening(ctx context.Context, guildID, userID uuid.UUID) (bool, error) {
	var accepted bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM guild_screening_acceptances WHERE guild_id = $1 AND user_id = $2)
	`, guildID, userID).Scan(&accepted)
	return accepted, err
}

// RecordScreeningAcceptance records (or refreshes) a member's agreement.
func (r *Repository) RecordScreeningAcceptance(ctx context.Context, guildID, userID uuid.UUID) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO guild_screening_acceptances (guild_id, user_id)
		VALUES ($1, $2)
		ON CONFLICT (guild_id, user_id) DO UPDATE SET accepted_at = NOW()
	`, guildID, userID)
	return err
}

// requireChannelInGuild returns nil when channelID is a live channel of guildID.
//
// This is the only place this package reads the channels table, and it is here
// because the alternative is trusting a client-supplied id: the welcome channel
// is where a joiner's arrival gets announced, and pointing it at another guild's
// channel would be a cross-guild leak configured through a form field. The check
// is a single indexed lookup and the answer cannot come from anywhere else.
func (r *Repository) requireChannelInGuild(ctx context.Context, guildID, channelID uuid.UUID) error {
	var exists bool
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM channels
			WHERE id = $1 AND guild_id = $2 AND deleted_at IS NULL
		)
	`, channelID, guildID).Scan(&exists)
	if err != nil {
		return errors.Internal("failed to verify channel", err)
	}
	if !exists {
		return errors.BadRequest("welcome_channel_id is not a channel of this guild")
	}
	return nil
}

// userHandle reads a user's @handle, used to render the {user} placeholder.
func (r *Repository) userHandle(ctx context.Context, userID uuid.UUID) (string, error) {
	var handle string
	err := r.pool.QueryRow(ctx, `SELECT handle FROM users WHERE id = $1`, userID).Scan(&handle)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return "", errors.NotFound("user not found")
	}
	return handle, err
}

// derefUUIDValue reads an optional id as a value, yielding uuid.Nil when unset.
// uuid.Nil is what RoleAuthority reads as "no configuring administrator", which
// it refuses, so an unset configurer fails every grant closed.
func derefUUIDValue(id *uuid.UUID) uuid.UUID {
	if id == nil {
		return uuid.Nil
	}
	return *id
}

// parseUUIDField parses a required id field from the wire, naming the field in
// the error so a caller with several id arguments can tell which one was wrong.
func parseUUIDField(raw, field string) (uuid.UUID, error) {
	if raw == "" {
		return uuid.Nil, errors.BadRequest(field + " is required")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid " + field)
	}
	return id, nil
}
