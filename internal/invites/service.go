package invites

import (
	"context"
	"time"

	commonv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/common/v1"
	streamv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/stream/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/events"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// GuildGateway is the guild-side collaborator this package depends on instead of
// importing internal/guilds (which would risk an import cycle and duplicate
// authorization logic that already lives there). The composition root in
// cmd/concord-api supplies a small adapter over the guilds service.
//
// The split is deliberate: this package owns the invite code — minting it,
// listing it, revoking it, claiming it race-free — and nothing else. Guild
// permissions, ban enforcement and the membership write stay on the guilds side
// of this interface.
type GuildGateway interface {
	// CanManageInvites reports whether userID may create, list or revoke invites
	// for guildID. It returns nil when allowed and a Forbidden/NotFound AppError
	// otherwise, so the guilds package chooses the error the client sees.
	CanManageInvites(ctx context.Context, guildID, userID uuid.UUID) error

	// JoinFromInvite completes an accepted invite by adding userID to guildID. It
	// is responsible for the ban check — this package never sees bans — and must
	// be idempotent, since a user may accept an invite for a guild they already
	// belong to. It returns the guild and the resulting membership for the
	// AcceptInvite response.
	JoinFromInvite(ctx context.Context, guildID, userID uuid.UUID) (*commonv1.Guild, *commonv1.GuildMember, error)

	// GuildForInvite returns public guild metadata for an invite preview and for
	// the SetVanityUrl response. It must not require the caller to be a member:
	// the preview is served to unauthenticated visitors.
	GuildForInvite(ctx context.Context, guildID uuid.UUID) (*commonv1.Guild, error)
}

// CreateOptions are the knobs on a new invite. MaxUses 0 means unlimited and
// MaxAge 0 means it never expires — both mirror the column defaults.
type CreateOptions struct {
	ChannelID    *uuid.UUID
	TargetUserID *uuid.UUID
	MaxUses      int
	MaxAge       time.Duration
}

// Service holds the invite business logic. Guild permission decisions are
// delegated to guilds (see GuildGateway); hub may be nil in tests, in which case
// events are simply not emitted.
type Service struct {
	repo   *Repository
	hub    *events.Hub
	logger *zap.Logger
	guilds GuildGateway
}

// NewService builds the invites Service. The guild gateway is injected
// afterwards with SetGuildGateway — it cannot be a constructor parameter because
// the guilds service is itself built from components that need the invites
// service, so one of the two edges has to be wired after construction.
func NewService(repo *Repository, hub *events.Hub, logger *zap.Logger) *Service {
	return &Service{repo: repo, hub: hub, logger: logger}
}

// SetGuildGateway injects the guilds-side collaborator. Wiring must call this:
// until it does, every operation needing a guild permission decision fails
// closed (see requireGuilds).
func (s *Service) SetGuildGateway(g GuildGateway) { s.guilds = g }

// Guilds returns the injected guild gateway, or nil when unset. The handler uses
// it to finish a join and to decorate proto responses with guild metadata; those
// are presentation concerns, so they live in the handler rather than here.
func (s *Service) Guilds() GuildGateway { return s.guilds }

// requireGuilds returns the gateway or an Internal error naming the setter.
// Failing closed is intentional: a nil gateway means no permission check ran, and
// serving the request anyway would silently hand out invite management to anyone.
func (s *Service) requireGuilds() (GuildGateway, error) {
	if s.guilds == nil {
		return nil, errors.Internal("invites: guild gateway is not wired (call Service.SetGuildGateway)", nil)
	}
	return s.guilds, nil
}

// callerID returns the authenticated caller's UUID, or Unauthorized/BadRequest.
func callerID(ctx context.Context) (uuid.UUID, error) {
	userID := interceptor.GetUserID(ctx)
	if userID == "" {
		return uuid.Nil, errors.Unauthorized("user not authenticated")
	}
	parsed, err := uuid.Parse(userID)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid user id")
	}
	return parsed, nil
}

// Create mints an open (link) invite for a guild on behalf of the caller, who
// must be allowed to manage the guild's invites. Passing opts.TargetUserID makes
// it an addressed invite instead; CreateDirect is the friendlier entry point for
// that. It broadcasts InviteCreated on success.
func (s *Service) Create(ctx context.Context, guildID string, opts CreateOptions) (*Invite, error) {
	guilds, err := s.requireGuilds()
	if err != nil {
		return nil, err
	}

	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	guildUUID, err := uuid.Parse(guildID)
	if err != nil {
		return nil, errors.BadRequest("invalid guild id")
	}

	if opts.MaxUses < 0 {
		return nil, errors.BadRequest("max_uses cannot be negative")
	}
	if opts.MaxAge < 0 {
		return nil, errors.BadRequest("max_age cannot be negative")
	}

	if err := guilds.CanManageInvites(ctx, guildUUID, userUUID); err != nil {
		return nil, err
	}

	inv := &Invite{
		GuildID:      guildUUID,
		ChannelID:    opts.ChannelID,
		InviterID:    userUUID,
		TargetUserID: opts.TargetUserID,
		MaxUses:      opts.MaxUses,
	}
	if opts.MaxAge > 0 {
		expiry := time.Now().Add(opts.MaxAge)
		inv.ExpiresAt = &expiry
	}

	if err := s.repo.Create(ctx, inv); err != nil {
		return nil, err
	}

	s.emitCreated(inv)
	if inv.TargetUserID != nil {
		s.emitReceived(ctx, inv)
	}

	return inv, nil
}

// CreateDirect addresses an invite to one user, which puts it in their invite
// inbox instead of producing a link to share. It is single-use by construction —
// it exists for exactly one recipient — and never expires, so the recipient can
// act on it whenever they next log in. Inviting yourself is rejected, and the
// schema's partial unique index makes a second live invite to the same user a
// Conflict.
func (s *Service) CreateDirect(ctx context.Context, guildID, targetUserID string, channelID *string) (*Invite, error) {
	targetUUID, err := uuid.Parse(targetUserID)
	if err != nil {
		return nil, errors.BadRequest("invalid user id")
	}

	inviterUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	if inviterUUID == targetUUID {
		return nil, errors.BadRequest("cannot invite yourself")
	}

	var channelUUID *uuid.UUID
	if channelID != nil && *channelID != "" {
		parsed, err := uuid.Parse(*channelID)
		if err != nil {
			return nil, errors.BadRequest("invalid channel id")
		}
		channelUUID = &parsed
	}

	return s.Create(ctx, guildID, CreateOptions{
		ChannelID:    channelUUID,
		TargetUserID: &targetUUID,
		MaxUses:      1,
	})
}

// Get loads an invite by code for the public preview. It returns dead invites
// too (the caller reports them as "no longer valid" via Invite.IsLive) but an
// unknown code is NotFound.
func (s *Service) Get(ctx context.Context, code string) (*Invite, error) {
	if code == "" {
		return nil, errors.BadRequest("invite code is required")
	}
	return s.repo.GetByCode(ctx, code)
}

// Accept claims an invite for the authenticated caller and returns where it
// leads. It does not add guild membership: that requires the ban check and the
// membership write, both of which belong to the guilds package (see
// GuildGateway.JoinFromInvite). The caller is responsible for completing the
// join once this returns.
//
// The use count is consumed before the join runs. A join that fails afterwards
// therefore burns a use — the alternative, holding a transaction open across the
// guilds call, would widen the race this method exists to close.
func (s *Service) Accept(ctx context.Context, code string) (*Claim, error) {
	if code == "" {
		return nil, errors.BadRequest("invite code is required")
	}

	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	return s.repo.Claim(ctx, code, userUUID)
}

// Revoke kills an invite. The inviter may always withdraw their own invite and
// the recipient of an addressed invite may always decline it (these are the old
// CancelRoomInvite and RejectRoomInvite paths); anyone else needs guild invite
// management permission. Revoking an already-revoked invite succeeds quietly but
// emits no second event.
func (s *Service) Revoke(ctx context.Context, code string) error {
	if code == "" {
		return errors.BadRequest("invite code is required")
	}

	userUUID, err := callerID(ctx)
	if err != nil {
		return err
	}

	inv, err := s.repo.GetByCode(ctx, code)
	if err != nil {
		return err
	}

	selfService := inv.InviterID == userUUID ||
		(inv.TargetUserID != nil && *inv.TargetUserID == userUUID)
	if !selfService {
		guilds, err := s.requireGuilds()
		if err != nil {
			return err
		}
		if err := guilds.CanManageInvites(ctx, inv.GuildID, userUUID); err != nil {
			return err
		}
	}

	revoked, err := s.repo.Revoke(ctx, code)
	if err != nil {
		return err
	}
	if revoked {
		s.emitRevoked(inv)
	}

	return nil
}

// ListGuildInvites returns a guild's live invites for the invite-management UI.
// Use counts and inviter identities are visible here, which is why it requires
// invite management permission.
func (s *Service) ListGuildInvites(ctx context.Context, guildID string) ([]*Invite, error) {
	guilds, err := s.requireGuilds()
	if err != nil {
		return nil, err
	}

	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	guildUUID, err := uuid.Parse(guildID)
	if err != nil {
		return nil, errors.BadRequest("invalid guild id")
	}

	if err := guilds.CanManageInvites(ctx, guildUUID, userUUID); err != nil {
		return nil, err
	}

	return s.repo.ListByGuild(ctx, guildUUID)
}

// ListMyInvites returns the caller's invite inbox: still-claimable invites
// addressed to them.
func (s *Service) ListMyInvites(ctx context.Context) ([]*Invite, error) {
	userUUID, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	return s.repo.ListForTarget(ctx, userUUID)
}

// SetVanity points a guild's vanity URL at the given code, or clears it when
// vanity is empty. The code is validated against the same pattern the schema
// enforces so a bad value fails as BadRequest rather than as a constraint
// violation.
func (s *Service) SetVanity(ctx context.Context, guildID, vanity string) error {
	guilds, err := s.requireGuilds()
	if err != nil {
		return err
	}

	userUUID, err := callerID(ctx)
	if err != nil {
		return err
	}

	guildUUID, err := uuid.Parse(guildID)
	if err != nil {
		return errors.BadRequest("invalid guild id")
	}

	if err := guilds.CanManageInvites(ctx, guildUUID, userUUID); err != nil {
		return err
	}

	if vanity == "" {
		return s.repo.ClearVanity(ctx, guildUUID)
	}
	if !vanityPattern.MatchString(vanity) {
		return errors.BadRequest("vanity url must be 4-32 characters of A-Z, a-z, 0-9, '-' or '_'")
	}

	return s.repo.SetVanity(ctx, guildUUID, vanity, userUUID)
}

// ToProto converts an invite to its wire form. It is exported because the
// handler is not the only place invites are marshalled — stream events carry the
// same message.
func ToProto(inv *Invite) *commonv1.Invite {
	if inv == nil {
		return nil
	}

	out := &commonv1.Invite{
		Code:      inv.Code,
		GuildId:   inv.GuildID.String(),
		InviterId: inv.InviterID.String(),
		MaxUses:   int32(inv.MaxUses),
		Uses:      int32(inv.Uses),
		IsVanity:  inv.IsVanity,
		CreatedAt: timestamppb.New(inv.CreatedAt),
	}
	if inv.ChannelID != nil {
		out.ChannelId = inv.ChannelID.String()
	}
	if inv.TargetUserID != nil {
		out.TargetUserId = inv.TargetUserID.String()
	}
	if inv.ExpiresAt != nil {
		out.ExpiresAt = timestamppb.New(*inv.ExpiresAt)
	}
	return out
}

// emitCreated announces a new invite.
//
// The hub has no guild-wide topic — subscriptions are per channel — so the event
// goes to the landing channel when there is one, and always to the creator's own
// stream so their other sessions update immediately.
func (s *Service) emitCreated(inv *Invite) {
	if s.hub == nil {
		return
	}

	event := func() *streamv1.ServerEvent {
		return &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_InviteCreated{
				InviteCreated: &streamv1.InviteCreated{Invite: ToProto(inv)},
			},
		}
	}

	if inv.ChannelID != nil {
		s.hub.BroadcastToRoom(inv.ChannelID.String(), event())
	}
	s.hub.BroadcastToUser(inv.InviterID.String(), event())
}

// emitRevoked announces that a code is dead, using the same fan-out as
// emitCreated.
func (s *Service) emitRevoked(inv *Invite) {
	if s.hub == nil {
		return
	}

	event := func() *streamv1.ServerEvent {
		return &streamv1.ServerEvent{
			EventId:   uuid.New().String(),
			CreatedAt: timestamppb.Now(),
			Payload: &streamv1.ServerEvent_InviteRevoked{
				InviteRevoked: &streamv1.InviteRevoked{
					Code:    inv.Code,
					GuildId: inv.GuildID.String(),
				},
			},
		}
	}

	if inv.ChannelID != nil {
		s.hub.BroadcastToRoom(inv.ChannelID.String(), event())
	}
	s.hub.BroadcastToUser(inv.InviterID.String(), event())
	if inv.TargetUserID != nil {
		s.hub.BroadcastToUser(inv.TargetUserID.String(), event())
	}
}

// emitReceived drops an addressed invite into the recipient's live stream so
// their inbox badge updates without a poll.
//
// GuildName is filled in from the guild gateway when one is wired; the display
// name of the inviter is left to the client to resolve, because looking it up
// here would make this package depend on users just to decorate an event.
func (s *Service) emitReceived(ctx context.Context, inv *Invite) {
	if s.hub == nil || inv.TargetUserID == nil {
		return
	}

	payload := &streamv1.InviteReceived{
		Code:      inv.Code,
		GuildId:   inv.GuildID.String(),
		InvitedBy: inv.InviterID.String(),
	}
	if s.guilds != nil {
		if guild, err := s.guilds.GuildForInvite(ctx, inv.GuildID); err == nil && guild != nil {
			payload.GuildName = guild.GetName()
		} else if err != nil && s.logger != nil {
			s.logger.Debug("invite: guild lookup for InviteReceived failed",
				zap.String("guild_id", inv.GuildID.String()),
				zap.Error(err),
			)
		}
	}

	s.hub.BroadcastToUser(inv.TargetUserID.String(), &streamv1.ServerEvent{
		EventId:   uuid.New().String(),
		CreatedAt: timestamppb.Now(),
		Payload:   &streamv1.ServerEvent_InviteReceived{InviteReceived: payload},
	})
}
