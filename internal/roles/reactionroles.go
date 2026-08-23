package roles

import (
	"context"
	stderrors "errors"
	"strconv"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/emoji"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The reaction-role modes. They are stored verbatim in
// reaction_role_bindings.mode, which CHECKs them, so these strings are a storage
// contract as well as a wire one: renaming one orphans every existing binding.
const (
	// ModeToggle grants the role when the reaction is added and revokes it when
	// the reaction is removed. The default, and what "reaction role" means to
	// most people.
	ModeToggle = "toggle"

	// ModeVerify grants the role when the reaction is added and does nothing when
	// it is removed.
	//
	// It exists because the toggle semantics are a footgun for rules acceptance:
	// a member tidying up their own reactions, or a client that clears reactions
	// on a re-render, would silently un-verify themselves and lose access to the
	// guild with no visible cause.
	ModeVerify = "verify"

	// ModePickOne behaves like ModeToggle, except that gaining the role revokes
	// every sibling role in the same GroupKey — one colour, one region, one
	// pronoun set at a time.
	ModePickOne = "pick_one"
)

// maxGroupKeyLength bounds the mutual-exclusion group name. It is a label, not
// content; the cap exists so the column cannot be used as storage.
const maxGroupKeyLength = 64

// ReactionRoleBinding is one configured mapping: reacting to MessageID with
// Emoji grants RoleID.
//
// Emoji is the canonical form messaging/emoji.Validate produces — a literal
// unicode grapheme cluster, or "custom:<uuid>" for a custom emoji. Storing the
// canonical form is what lets a dispatch be a single equality comparison that
// works for both kinds.
//
// ConfiguredBy is nil once the configuring account has been deleted. That is not
// a cosmetic gap: it is the authority every grant is re-checked against, so a
// nil value disables the binding (see Service.AuthorizeRoleGrant).
type ReactionRoleBinding struct {
	ID           uuid.UUID
	GuildID      uuid.UUID
	ChannelID    uuid.UUID
	MessageID    int64
	Emoji        string
	RoleID       uuid.UUID
	Mode         string
	GroupKey     string
	ConfiguredBy *uuid.UUID
	CreatedAt    time.Time
}

// StaleReaction names a reaction that is still on a message but no longer
// reflects reality, because a ModePickOne grant just revoked the role it stood
// for.
//
// This package cannot remove it: reactions belong to internal/chat, and reaching
// into another package's table to delete a row it broadcasts events about would
// desynchronize every connected client. So the fact is reported instead, and the
// caller — which is already inside chat's reaction handler — clears it through
// the normal path that also emits MessageReactionRemoved.
type StaleReaction struct {
	ChannelID uuid.UUID
	MessageID int64
	UserID    uuid.UUID
	Emoji     string
}

// ReactionRoleEffect is what one dispatch did, so the caller can finish the job.
//
// Matched is false when the reaction was not bound to any role, which is the
// overwhelmingly common case and is not an error.
type ReactionRoleEffect struct {
	// Matched reports whether the reaction hit a configured binding at all.
	Matched bool
	// RoleID is the role the binding names, set whenever Matched is true.
	RoleID uuid.UUID
	// Granted and Revoked report which way the member's role set moved. Both are
	// false for a ModeVerify reaction removal, which deliberately does nothing.
	Granted bool
	Revoked bool
	// StaleReactions lists reactions the caller should remove on the member's
	// behalf; always empty unless a ModePickOne grant cleared siblings.
	StaleReactions []StaleReaction
}

// ReactionRoleService is the reaction-role half of this package: configuration
// CRUD plus the two dispatch entry points chat calls when a reaction lands.
//
// It is a thin view over Service rather than a peer of it, because every grant
// it performs must go through Service.GrantRole — the hierarchy rules, the
// "cannot grant what you lack" rule and the epoch bump are not optional and are
// not reimplemented here. Constructing several is harmless: the type holds no
// state beyond the Service it borrows.
type ReactionRoleService struct {
	roles *Service
}

// NewReactionRoleService builds the reaction-role service over an existing roles
// Service, reusing its pool, permission checker and event hub.
func NewReactionRoleService(svc *Service) *ReactionRoleService {
	return &ReactionRoleService{roles: svc}
}

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

// ConfigureReactionRole binds an emoji on a message to a role.
//
// Authorization is two independent questions, both asked here:
//
//   - May the caller configure things in this channel? They must hold
//     VIEW_CHANNEL and MANAGE_ROLES *in the channel*, not merely guild-wide, so
//     an administrator whose access to a private channel was revoked by an
//     overwrite cannot plant a binding on a message there.
//   - May the caller hand this particular role out? That is
//     Service.AuthorizeRoleGrant, and it is the check that stops a reaction role
//     from becoming privilege escalation — see its doc comment.
//
// The guild is resolved from the channel, never taken from the request: the
// binding's guild_id decides which guild's roles and epoch a later grant
// touches, and trusting a client-supplied one would let a caller authorize
// against one guild and write into another.
//
// Re-binding the same (message, emoji) is a Conflict rather than a silent
// replacement. Overwriting would let one administrator retarget another's
// binding without leaving a trace of the role that used to be there.
func (s *ReactionRoleService) ConfigureReactionRole(
	ctx context.Context,
	channelIDRaw, messageIDRaw, emojiRaw, roleIDRaw, mode, groupKey string,
) (*ReactionRoleBinding, error) {
	channelID, err := parseUUID(channelIDRaw, "channel_id")
	if err != nil {
		return nil, err
	}
	messageID, err := parseMessageID(messageIDRaw)
	if err != nil {
		return nil, err
	}
	roleID, err := parseUUID(roleIDRaw, "role_id")
	if err != nil {
		return nil, err
	}
	mode, groupKey, err = normalizeMode(mode, groupKey)
	if err != nil {
		return nil, err
	}

	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	guildID, err := s.roles.channelGuild(ctx, channelID)
	if err != nil {
		return nil, err
	}
	if err := s.roles.perms.RequireChannel(ctx, channelID, caller,
		permissions.ViewChannel|permissions.ManageRoles); err != nil {
		return nil, err
	}
	if err := s.roles.AuthorizeRoleGrant(ctx, guildID, caller, roleID); err != nil {
		return nil, err
	}

	ref, err := s.validateEmoji(ctx, emojiRaw)
	if err != nil {
		return nil, err
	}

	b := &ReactionRoleBinding{
		ID:           uuid.New(),
		GuildID:      guildID,
		ChannelID:    channelID,
		MessageID:    messageID,
		Emoji:        ref,
		RoleID:       roleID,
		Mode:         mode,
		GroupKey:     groupKey,
		ConfiguredBy: &caller,
	}
	if err := s.insert(ctx, b); err != nil {
		return nil, err
	}
	return b, nil
}

// DeleteReactionRole removes a binding. Existing role grants are left alone: the
// members who reacted keep the role, because deleting the binding is a statement
// about the future, and mass-revoking a role as a side effect of tidying up a
// message would be a far bigger action than the one the administrator asked for.
//
// It requires the same channel-scoped authority as configuring one, plus
// AuthorizeRoleGrant on the bound role — an administrator who could not have
// created this binding must not be able to dismantle it either.
func (s *ReactionRoleService) DeleteReactionRole(ctx context.Context, bindingIDRaw string) error {
	bindingID, err := parseUUID(bindingIDRaw, "binding_id")
	if err != nil {
		return err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return err
	}

	b, err := s.getByID(ctx, bindingID)
	if err != nil {
		return err
	}
	if err := s.roles.perms.RequireChannel(ctx, b.ChannelID, caller,
		permissions.ViewChannel|permissions.ManageRoles); err != nil {
		return err
	}
	if err := s.roles.AuthorizeRoleGrant(ctx, b.GuildID, caller, b.RoleID); err != nil {
		return err
	}

	tag, err := s.roles.pool.Exec(ctx, `DELETE FROM reaction_role_bindings WHERE id = $1`, bindingID)
	if err != nil {
		return errors.Internal("failed to delete reaction role", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.NotFound("reaction role not found")
	}
	return nil
}

// ListReactionRoles returns a guild's bindings, newest first. It requires
// MANAGE_ROLES guild-wide: the list names roles and the administrators who
// configured them, which is administration rather than participation.
//
// The channel-scoped check that ConfigureReactionRole applies is deliberately
// not repeated per row. A caller who holds MANAGE_ROLES guild-wide can already
// enumerate every role; what the listing adds is which message each is pinned
// to, and hiding that would leave an administrator unable to audit bindings in
// channels they cannot open — which is exactly when auditing matters.
func (s *ReactionRoleService) ListReactionRoles(ctx context.Context, guildIDRaw string) ([]ReactionRoleBinding, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.roles.perms.RequireGuild(ctx, guildID, caller, permissions.ManageRoles); err != nil {
		return nil, err
	}

	rows, err := s.roles.pool.Query(ctx,
		`SELECT `+bindingColumns+` FROM reaction_role_bindings WHERE guild_id = $1 ORDER BY created_at DESC`,
		guildID)
	if err != nil {
		return nil, errors.Internal("failed to list reaction roles", err)
	}
	defer rows.Close()

	out := []ReactionRoleBinding{}
	for rows.Next() {
		b, err := scanBinding(rows)
		if err != nil {
			return nil, errors.Internal("failed to list reaction roles", err)
		}
		out = append(out, *b)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Dispatch — the entry points internal/chat calls
// ---------------------------------------------------------------------------

// OnReactionAdded applies the reaction-role binding for (messageID, emoji), if
// there is one.
//
// # Contract for the caller
//
// Call it AFTER the reaction row has committed and the MessageReactionAdded
// event has been emitted, with the reacting user's id passed explicitly rather
// than read from the context. Doing it in that order matters twice over: a
// binding lookup must never be able to fail the reaction itself, and the role
// grant is authorized by the binding's configuring administrator, not by the
// member who reacted — reading an identity from the context here would be
// reading the wrong one.
//
// An error means the grant did not happen. It must not fail the reaction, which
// has already committed and been broadcast; log it and move on. The common
// "this reaction is not a reaction role" case is not an error — it returns a
// zero ReactionRoleEffect with Matched false, after one primary-key lookup.
//
// When the effect carries StaleReactions, the caller should remove each one on
// the member's behalf through chat's normal removal path, so other clients see
// the pick-one switch happen.
func (s *ReactionRoleService) OnReactionAdded(
	ctx context.Context,
	channelID uuid.UUID,
	messageID int64,
	userID uuid.UUID,
	rawEmoji string,
) (ReactionRoleEffect, error) {
	b, err := s.lookup(ctx, channelID, messageID, rawEmoji)
	if err != nil || b == nil {
		return ReactionRoleEffect{}, err
	}

	effect := ReactionRoleEffect{Matched: true, RoleID: b.RoleID}
	if err := s.roles.GrantRole(ctx, b.GuildID, configurer(b), b.RoleID, userID); err != nil {
		return effect, err
	}
	effect.Granted = true

	if b.Mode == ModePickOne {
		stale, err := s.clearSiblings(ctx, b, userID)
		effect.StaleReactions = stale
		if err != nil {
			return effect, err
		}
	}
	return effect, nil
}

// OnReactionRemoved revokes the role bound to (messageID, emoji), if there is
// one and the binding's mode says removal means anything.
//
// ModeVerify bindings return Matched with neither Granted nor Revoked set: they
// are add-only by definition, and reporting the match rather than a bare miss
// lets a caller tell "not a reaction role" from "deliberately ignored".
//
// The same contract as OnReactionAdded applies: call it after the removal has
// committed, pass the user explicitly, and treat an error as advisory.
func (s *ReactionRoleService) OnReactionRemoved(
	ctx context.Context,
	channelID uuid.UUID,
	messageID int64,
	userID uuid.UUID,
	rawEmoji string,
) (ReactionRoleEffect, error) {
	b, err := s.lookup(ctx, channelID, messageID, rawEmoji)
	if err != nil || b == nil {
		return ReactionRoleEffect{}, err
	}

	effect := ReactionRoleEffect{Matched: true, RoleID: b.RoleID}
	if b.Mode == ModeVerify {
		return effect, nil
	}

	if err := s.roles.RevokeRole(ctx, b.GuildID, configurer(b), b.RoleID, userID); err != nil {
		return effect, err
	}
	effect.Revoked = true
	return effect, nil
}

// clearSiblings revokes every other role in a pick-one group from userID and
// reports the reactions that stood for them.
//
// Sibling bindings are matched on (guild_id, group_key), not on message id: a
// group may legitimately span several messages, and scoping exclusivity to a
// single message would silently stop enforcing it the moment an administrator
// split a long list in two.
//
// Revocation failures are collected rather than returned on the first one. A
// group with three siblings whose middle role cannot be revoked should still
// lose the other two — stopping halfway would leave the member holding an
// arbitrary subset that depends on row order.
func (s *ReactionRoleService) clearSiblings(
	ctx context.Context,
	b *ReactionRoleBinding,
	userID uuid.UUID,
) ([]StaleReaction, error) {
	rows, err := s.roles.pool.Query(ctx, `
		SELECT `+bindingColumns+`
		FROM reaction_role_bindings
		WHERE guild_id = $1 AND group_key = $2 AND id <> $3
	`, b.GuildID, b.GroupKey, b.ID)
	if err != nil {
		return nil, errors.Internal("failed to list reaction-role group", err)
	}
	defer rows.Close()

	var siblings []ReactionRoleBinding
	for rows.Next() {
		sib, err := scanBinding(rows)
		if err != nil {
			return nil, errors.Internal("failed to list reaction-role group", err)
		}
		siblings = append(siblings, *sib)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Internal("failed to list reaction-role group", err)
	}

	var (
		stale []StaleReaction
		errs  []error
	)
	for i := range siblings {
		sib := &siblings[i]
		// A group may contain two emoji for the same role; revoking it because of
		// one of them would undo the grant that just happened.
		if sib.RoleID == b.RoleID {
			continue
		}
		if err := s.roles.RevokeRole(ctx, sib.GuildID, configurer(sib), sib.RoleID, userID); err != nil {
			errs = append(errs, err)
			continue
		}
		stale = append(stale, StaleReaction{
			ChannelID: sib.ChannelID,
			MessageID: sib.MessageID,
			UserID:    userID,
			Emoji:     sib.Emoji,
		})
	}
	return stale, stderrors.Join(errs...)
}

// ---------------------------------------------------------------------------
// Storage
// ---------------------------------------------------------------------------

// bindingColumns is the shared SELECT list, kept in one place so every query
// stays in step with scanBinding.
const bindingColumns = `
	id, guild_id, channel_id, message_id, emoji, role_id, mode, group_key,
	configured_by, created_at
`

// scanBinding reads one row selected with bindingColumns.
func scanBinding(row interface{ Scan(dest ...any) error }) (*ReactionRoleBinding, error) {
	b := &ReactionRoleBinding{}
	if err := row.Scan(
		&b.ID, &b.GuildID, &b.ChannelID, &b.MessageID, &b.Emoji, &b.RoleID,
		&b.Mode, &b.GroupKey, &b.ConfiguredBy, &b.CreatedAt,
	); err != nil {
		return nil, err
	}
	return b, nil
}

// insert writes a new binding, mapping a duplicate (message, emoji) to Conflict
// and a dangling message or role to BadRequest rather than letting a raw driver
// error escape.
func (s *ReactionRoleService) insert(ctx context.Context, b *ReactionRoleBinding) error {
	err := s.roles.pool.QueryRow(ctx, `
		INSERT INTO reaction_role_bindings
			(id, guild_id, channel_id, message_id, emoji, role_id, mode, group_key, configured_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		RETURNING created_at
	`, b.ID, b.GuildID, b.ChannelID, b.MessageID, b.Emoji, b.RoleID, b.Mode, b.GroupKey, b.ConfiguredBy,
	).Scan(&b.CreatedAt)
	if err == nil {
		return nil
	}

	var pgErr *pgconn.PgError
	if stderrors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgUniqueViolation:
			return errors.Conflict("that emoji is already bound to a role on this message")
		case pgForeignKeyViolation:
			return errors.BadRequest("message or role not found")
		}
	}
	return errors.Internal("failed to create reaction role", err)
}

// Postgres SQLSTATEs the insert maps to typed application errors.
const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
)

// getByID loads one binding.
func (s *ReactionRoleService) getByID(ctx context.Context, id uuid.UUID) (*ReactionRoleBinding, error) {
	b, err := scanBinding(s.roles.pool.QueryRow(ctx,
		`SELECT `+bindingColumns+` FROM reaction_role_bindings WHERE id = $1`, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("reaction role not found")
	}
	if err != nil {
		return nil, errors.Internal("failed to load reaction role", err)
	}
	return b, nil
}

// lookup resolves a reaction to its binding, or (nil, nil) when there is none.
//
// The channel is verified rather than trusted even though message ids are
// globally unique snowflakes: it costs nothing, and it means a caller that
// passes a mismatched pair gets no grant instead of a grant in the wrong guild.
func (s *ReactionRoleService) lookup(
	ctx context.Context,
	channelID uuid.UUID,
	messageID int64,
	rawEmoji string,
) (*ReactionRoleBinding, error) {
	b, err := scanBinding(s.roles.pool.QueryRow(ctx,
		`SELECT `+bindingColumns+` FROM reaction_role_bindings WHERE message_id = $1 AND emoji = $2`,
		messageID, canonicalEmoji(rawEmoji)))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.Internal("failed to look up reaction role", err)
	}
	if b.ChannelID != channelID {
		return nil, nil
	}
	return b, nil
}

// ---------------------------------------------------------------------------
// Parsing and validation
// ---------------------------------------------------------------------------

// configurer reads a binding's configuring administrator, yielding uuid.Nil when
// the account is gone. AuthorizeRoleGrant turns uuid.Nil into a refusal, so a
// binding whose configurer was deleted stops granting rather than granting
// unattributed.
func configurer(b *ReactionRoleBinding) uuid.UUID {
	if b.ConfiguredBy == nil {
		return uuid.Nil
	}
	return *b.ConfiguredBy
}

// parseMessageID decodes a snowflake from its decimal string form, which is how
// message ids cross the wire: they are 64-bit and a JSON number would round-trip
// through float64 and silently change above 2^53.
func parseMessageID(raw string) (int64, error) {
	if raw == "" {
		return 0, errors.BadRequest("message_id is required")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, errors.BadRequest("invalid message_id")
	}
	return id, nil
}

// normalizeMode validates the mode/group_key pair, defaulting an empty mode to
// ModeToggle.
//
// group_key is required for ModePickOne and forbidden for the others, mirroring
// the reaction_role_group_only_for_pick_one CHECK. A group on a toggle binding
// would be a setting that does nothing, which is the failure mode this whole
// change set exists to remove.
func normalizeMode(mode, groupKey string) (string, string, error) {
	if mode == "" {
		mode = ModeToggle
	}
	groupKey = strings.TrimSpace(groupKey)

	switch mode {
	case ModeToggle, ModeVerify:
		if groupKey != "" {
			return "", "", errors.BadRequest("group_key applies only to pick_one bindings")
		}
	case ModePickOne:
		if groupKey == "" {
			return "", "", errors.BadRequest("group_key is required for a pick_one binding")
		}
		if len(groupKey) > maxGroupKeyLength {
			return "", "", errors.BadRequest("group_key is too long")
		}
	default:
		return "", "", errors.BadRequest(`mode must be "toggle", "verify" or "pick_one"`)
	}
	return mode, groupKey, nil
}

// validateEmoji canonicalizes a configured emoji and, for a custom one, checks
// that it actually exists and is available.
//
// The existence check is done at configuration time only. At dispatch time the
// emoji is whatever chat stored, and a binding to an emoji that has since been
// deleted simply stops matching — which is the right outcome, and cheaper than
// a join on every reaction.
func (s *ReactionRoleService) validateEmoji(ctx context.Context, raw string) (string, error) {
	ref, err := emoji.Validate(raw)
	if err != nil {
		return "", errors.BadRequest("emoji must be a single unicode emoji or a custom emoji reference")
	}
	if !ref.IsCustom() {
		return ref.Raw, nil
	}

	var available bool
	err = s.roles.pool.QueryRow(ctx,
		`SELECT available FROM custom_emojis WHERE id = $1`, ref.ID).Scan(&available)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return "", errors.NotFound("custom emoji not found")
	}
	if err != nil {
		return "", errors.Internal("failed to check custom emoji", err)
	}
	if !available {
		return "", errors.BadRequest("that custom emoji is not available")
	}
	return ref.Raw, nil
}

// canonicalEmoji normalizes a reaction value for lookup, falling back to the raw
// string when it does not validate.
//
// The fallback is deliberate. Bindings are stored canonical, so a value that
// validates is compared in canonical form; a value that does not validate cannot
// have been stored by this package and will simply miss — but comparing it
// as-is keeps the lookup total rather than making an unrecognized emoji an
// error on a path that must never fail the reaction it follows.
func canonicalEmoji(raw string) string {
	ref, err := emoji.Validate(raw)
	if err != nil {
		return raw
	}
	return ref.Raw
}
