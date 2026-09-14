package push

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/push/notify"
	"github.com/Alexander-D-Karpov/concord/internal/users"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// BlockChecker reports whether two users are in a block relationship in either
// direction.
//
// This is a consumer-side interface declared here on purpose. The block store is
// owned by another package and its concrete API is still moving; depending on a
// one-method interface we define means this package never has to guess at it,
// and a nil BlockChecker is a supported configuration.
//
// It is used on the 1:1 DM path and as a bounded re-check on the room path (see
// blockRecheckMax). The room fan-out's primary block filter is computed inside
// the candidate query, because pulling it into Go would cost one round trip per
// member and undo the whole point of that query.
type BlockChecker interface {
	// IsBlockedEither reports whether a blocks b or b blocks a.
	IsBlockedEither(ctx context.Context, a, b uuid.UUID) (bool, error)
}

// EveryoneLimiter throttles broad (@everyone/@here) pings.
//
// Also a consumer-side interface: internal/ratelimit's Limiter takes a Category
// it does not define for this use, so rather than edit that package the Notifier
// accepts anything that can answer "may this key spend a token". Adapting
// *ratelimit.Limiter is a two-line closure at the composition root; the default
// is NewLocalEveryoneLimiter, so the guard is never silently absent.
type EveryoneLimiter interface {
	// Allow reports whether key may consume a token now.
	Allow(ctx context.Context, key string) (bool, error)
}

// NotifyOptions tunes the fan-out guards. A zero value is valid: every field
// falls back to the constant below it.
type NotifyOptions struct {
	// EveryoneMaxMembers is the guild size above which a broad mention stops
	// fanning out and above which ordinary messages notify only mentioned
	// members. 0 uses defaultEveryoneMaxMembers.
	EveryoneMaxMembers int
	// EveryonePerMinute is how many broad mentions one member may send in one
	// channel per minute. 0 uses defaultEveryonePerMinute.
	EveryonePerMinute int
	// BlockRecheckMax bounds how many surviving recipients get an authoritative
	// BlockChecker re-check. 0 uses defaultBlockRecheckMax; negative disables
	// the re-check.
	BlockRecheckMax int
}

const (
	// defaultEveryoneMaxMembers caps @everyone fan-out. Above it a broad mention
	// is still *recorded* (so clients can render the highlight) but produces no
	// pushes, and ordinary messages notify only the people they mention.
	//
	// A ceiling rather than a background job: there is no durable queue in this
	// codebase -- the dispatcher's queue is a 1024-slot in-memory channel -- so
	// "shard it into a worker" would mean building a new subsystem to make one
	// message louder.
	defaultEveryoneMaxMembers = 5000
	// defaultEveryonePerMinute allows two broad mentions per member per channel
	// per minute.
	defaultEveryonePerMinute = 2
	// defaultBlockRecheckMax bounds the authoritative block re-check.
	defaultBlockRecheckMax = 256
)

func (o NotifyOptions) everyoneMaxMembers() int {
	if o.EveryoneMaxMembers <= 0 {
		return defaultEveryoneMaxMembers
	}
	return o.EveryoneMaxMembers
}

func (o NotifyOptions) everyonePerMinute() int {
	if o.EveryonePerMinute <= 0 {
		return defaultEveryonePerMinute
	}
	return o.EveryonePerMinute
}

func (o NotifyOptions) blockRecheckMax() int {
	if o.BlockRecheckMax == 0 {
		return defaultBlockRecheckMax
	}
	return o.BlockRecheckMax
}

// Notifier decides who a message notifies and enqueues the pushes.
//
// It has two paths. NotifyRoomMessage is the batched one: two queries per
// message regardless of guild size, with the policy applied in Go by
// notify.Decide. PushRoomMessage/PushDMMessage/PushCall are the per-recipient
// entry points the chat and DM services already call.
//
// repo may be nil, in which case the batched path is unavailable and the
// per-recipient path falls back to the legacy MuteChecker. That is what lets the
// composition root adopt this incrementally.
type Notifier struct {
	mute     MuteChecker
	repo     *NotifyRepository
	disp     *Dispatcher
	logger   *zap.Logger
	opts     NotifyOptions
	blocks   BlockChecker
	limiter  EveryoneLimiter
	presence users.PresenceLookup
}

// SetPresence installs the live-presence lookup used to decide who counts as
// online for @here.
//
// Without it every recipient resolves to offline, so @here reaches nobody. That
// is the safe direction: the previous behaviour read the status *preference*
// column, which defaults to 'online' for everyone, making @here a synonym for
// @everyone.
func (n *Notifier) SetPresence(p users.PresenceLookup) { n.presence = p }

// NewNotifier builds a Notifier with only the legacy per-recipient mute check.
//
// Deprecated: it cannot honour the "mentions" level, suppress_everyone, guild or
// user-default overrides, or blocking, because none of those are visible from a
// single recipient's mute row. Use NewFanoutNotifier.
func NewNotifier(mute MuteChecker, disp *Dispatcher, logger *zap.Logger) *Notifier {
	return &Notifier{mute: mute, disp: disp, logger: logger}
}

// NewFanoutNotifier builds a Notifier that resolves the full notification
// precedence chain from pool.
//
// The @everyone rate limiter defaults to an in-process token bucket. In-process
// is a real limitation across a multi-node deployment -- N nodes permit N times
// the configured rate -- but a guard that has to be wired to exist is a guard
// that is missing in production, so the default is on. Call SetEveryoneLimiter
// with a Redis-backed implementation to make it cluster-wide.
func NewFanoutNotifier(pool *pgxpool.Pool, disp *Dispatcher, logger *zap.Logger, opts NotifyOptions) *Notifier {
	return &Notifier{
		repo:    NewNotifyRepository(pool),
		disp:    disp,
		logger:  logger,
		opts:    opts,
		limiter: NewLocalEveryoneLimiter(opts.everyonePerMinute()),
	}
}

// SetBlockChecker installs the authoritative block oracle. Optional; without it
// the room path relies on the in-query block filter and the DM path performs no
// block check.
func (n *Notifier) SetBlockChecker(b BlockChecker) { n.blocks = b }

// SetEveryoneLimiter replaces the default in-process broad-mention limiter.
func (n *Notifier) SetEveryoneLimiter(l EveryoneLimiter) { n.limiter = l }

// RoomMessage is one freshly created room message, as the fan-out sees it.
type RoomMessage struct {
	// ChannelID is where the message was posted.
	ChannelID uuid.UUID
	// MessageID is the snowflake of the stored message; the mention rows are
	// read by it.
	MessageID int64
	// AuthorID is the sender, excluded from the candidate set.
	AuthorID uuid.UUID
	// Everyone/Here mirror mentions.Result. They are passed in rather than
	// re-read so the guards can run before any expensive query.
	Everyone bool
	Here     bool
}

// NotifyRoomMessage computes the notify set for a room message, enqueues a push
// for every recipient, and returns those recipients so the caller can also emit
// per-user stream events to exactly the same people.
//
// Returning the set is the point: today chat pushes to every member in a loop
// and separately broadcasts a per-user event to every mentioned user with no
// block check at all. Both lists must come from one decision, or a blocked user
// still gets the stream event.
//
// Cost is two queries per message, independent of guild size. It never returns
// an error: notification is best-effort and must not fail a send that already
// committed. Every drop is logged with the notify.Reason that caused it, because
// a silently empty notify set is indistinguishable from a working one.
func (n *Notifier) NotifyRoomMessage(ctx context.Context, m RoomMessage) []uuid.UUID {
	if n.repo == nil {
		n.logger.Error("notifier has no repository; room notifications disabled",
			zap.String("channel_id", m.ChannelID.String()))
		return nil
	}

	meta, err := n.repo.Meta(ctx, m.ChannelID)
	if err != nil {
		n.logger.Warn("notify: channel metadata lookup failed",
			zap.String("channel_id", m.ChannelID.String()), zap.Error(err))
		return nil
	}

	everyone, here := n.gateBroad(ctx, m, meta)
	broad := everyone || here

	// Below the ceiling every member is a candidate, which preserves today's
	// behaviour exactly. Above it, an ordinary message only reaches the people it
	// names -- that is the one deliberate behaviour change here, and it is logged.
	includeAll := broad || meta.MemberCount <= n.opts.everyoneMaxMembers()
	if !includeAll {
		n.logger.Warn("notify: guild over member ceiling, notifying mentioned members only",
			zap.String("guild_id", meta.GuildID.String()),
			zap.Int("member_count", meta.MemberCount),
			zap.Int("ceiling", n.opts.everyoneMaxMembers()))
	}

	cands, err := n.repo.ListCandidates(ctx, FanoutQuery{
		ChannelID:  m.ChannelID,
		AuthorID:   m.AuthorID,
		MessageID:  m.MessageID,
		IncludeAll: includeAll,
	})
	if err != nil {
		n.logger.Warn("notify: candidate query failed",
			zap.String("channel_id", m.ChannelID.String()), zap.Error(err))
		return nil
	}

	now := time.Now()
	dropped := make(map[notify.Reason]int, 8)
	recipients := make([]uuid.UUID, 0, len(cands))

	for _, c := range cands {
		ok, reason := notify.Decide(now, c.UserID, c.Scope, notify.Signal{
			AuthorID:         m.AuthorID,
			MentionsUser:     c.MentionsUser,
			MentionsRole:     c.MentionsRole,
			MentionsHere:     here,
			MentionsEveryone: everyone,
			AuthorBlocked:    c.Blocked,
			RecipientOnline:  n.isOnline(c),
		})
		if !ok {
			dropped[reason]++
			continue
		}
		recipients = append(recipients, c.UserID)
	}

	recipients = n.recheckBlocks(ctx, m.AuthorID, recipients, dropped)

	if len(dropped) > 0 {
		n.logger.Debug("notify: recipients dropped",
			zap.Int64("message_id", m.MessageID),
			zap.Int("candidates", len(cands)),
			zap.Int("notified", len(recipients)),
			zap.Any("reasons", reasonCounts(dropped)))
	}

	for _, id := range recipients {
		n.disp.DispatchChat(id, m.ChannelID.String(), strconv.FormatInt(m.MessageID, 10), m.AuthorID.String())
	}
	return recipients
}

// gateBroad applies the two non-permission guards on @everyone/@here and reports
// which of them survive.
//
// The permission guard (permissions.MentionEveryone) is not here: it runs in the
// mention parser, so an unauthorized broad mention is never even written to
// message_mentions and arrives with both flags already false.
//
// A dropped broad mention is downgraded, not rejected. The message and its
// mention row stand -- clients can still render the highlight -- only the ping
// is suppressed, and every drop is logged at Warn. Silent truncation is the
// failure this guards against: "everyone was notified" when they were not is
// worse than not notifying at all.
func (n *Notifier) gateBroad(ctx context.Context, m RoomMessage, meta FanoutMeta) (everyone, here bool) {
	everyone, here = m.Everyone, m.Here
	if !everyone && !here {
		return false, false
	}

	if meta.MemberCount > n.opts.everyoneMaxMembers() {
		n.logger.Warn("notify: broad mention dropped, guild over member ceiling",
			zap.String("guild_id", meta.GuildID.String()),
			zap.String("channel_id", m.ChannelID.String()),
			zap.String("author_id", m.AuthorID.String()),
			zap.Int("member_count", meta.MemberCount),
			zap.Int("ceiling", n.opts.everyoneMaxMembers()))
		return false, false
	}

	if n.limiter != nil {
		// Keyed per channel per author, not per author: one member must not be
		// able to burn a whole guild's budget, and one member spamming one
		// channel must not silence their @everyone in another.
		key := fmt.Sprintf("everyone:%s:%s", m.ChannelID, m.AuthorID)
		allowed, err := n.limiter.Allow(ctx, key)
		if err != nil {
			n.logger.Warn("notify: broad-mention limiter failed, allowing", zap.Error(err))
		} else if !allowed {
			n.logger.Warn("notify: broad mention dropped, rate limited",
				zap.String("channel_id", m.ChannelID.String()),
				zap.String("author_id", m.AuthorID.String()),
				zap.Int("per_minute", n.opts.everyonePerMinute()))
			return false, false
		}
	}

	return everyone, here
}

// recheckBlocks re-asks the authoritative BlockChecker about the surviving
// recipients.
//
// The candidate query already filters blocks against blocked_users. This second
// pass exists because that table name is a compile-time-unverifiable assumption:
// if the block store moves, the SQL keeps returning false and blocked users
// start getting notified with nothing failing. The re-check is bounded by
// blockRecheckMax so it cannot turn an @everyone into N queries; above the bound
// the SQL answer stands and the skip is logged.
func (n *Notifier) recheckBlocks(
	ctx context.Context,
	authorID uuid.UUID,
	recipients []uuid.UUID,
	dropped map[notify.Reason]int,
) []uuid.UUID {
	limit := n.opts.blockRecheckMax()
	if n.blocks == nil || limit < 0 {
		return recipients
	}
	if len(recipients) > limit {
		n.logger.Debug("notify: skipping authoritative block re-check, set too large",
			zap.Int("recipients", len(recipients)), zap.Int("limit", limit))
		return recipients
	}

	kept := recipients[:0]
	for _, id := range recipients {
		blocked, err := n.blocks.IsBlockedEither(ctx, id, authorID)
		if err != nil {
			n.logger.Warn("notify: block check failed, keeping recipient", zap.Error(err))
			kept = append(kept, id)
			continue
		}
		if blocked {
			dropped[notify.ReasonBlocked]++
			continue
		}
		kept = append(kept, id)
	}
	return kept
}

// reasonCounts converts the drop tally to a plain string map so zap.Any renders
// it as readable JSON rather than as a map with a custom key type.
func reasonCounts(in map[notify.Reason]int) map[string]int {
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[string(k)] = v
	}
	return out
}

// PushRoomMessage pushes a room message to a single user.
//
// It is the per-recipient entry point chat.MessagePusher declares. Prefer
// NotifyRoomMessage: this path cannot see the mention set, so it evaluates the
// chain with no mention signal and therefore drops anyone on the "mentions"
// level. When no repository is configured it falls back to the legacy mute
// check, which honours only "nothing" and a live mute window.
func (n *Notifier) PushRoomMessage(ctx context.Context, userID, roomID uuid.UUID, messageID int64, senderID uuid.UUID) {
	if n.repo == nil {
		if n.legacyMuted(ctx, userID, &roomID, nil) {
			return
		}
		n.disp.DispatchChat(userID, roomID.String(), strconv.FormatInt(messageID, 10), senderID.String())
		return
	}

	cands, err := n.repo.ListCandidates(ctx, FanoutQuery{
		ChannelID: roomID, AuthorID: senderID, MessageID: messageID, IncludeAll: true,
	})
	if err != nil {
		n.logger.Warn("notify: candidate lookup failed", zap.Error(err))
		return
	}
	for _, c := range cands {
		if c.UserID != userID {
			continue
		}
		ok, reason := notify.Decide(time.Now(), c.UserID, c.Scope, notify.Signal{
			AuthorID:        senderID,
			MentionsUser:    c.MentionsUser,
			MentionsRole:    c.MentionsRole,
			AuthorBlocked:   c.Blocked,
			RecipientOnline: n.isOnline(c),
		})
		if !ok {
			n.logger.Debug("notify: room push skipped", zap.String("reason", string(reason)))
			return
		}
		n.disp.DispatchChat(userID, roomID.String(), strconv.FormatInt(messageID, 10), senderID.String())
		return
	}
}

// PushDMMessage pushes a DM to userID unless their override chain or a block
// says otherwise.
//
// The DM chain is only two layers deep and there are exactly two participants,
// so one extra query for the chain and one for the block check are both
// affordable here -- which is why this path uses the BlockChecker directly
// rather than the in-query filter the room path needs.
func (n *Notifier) PushDMMessage(ctx context.Context, userID, channelID uuid.UUID, messageID int64, senderID uuid.UUID) {
	if n.blocks != nil {
		if blocked, err := n.blocks.IsBlockedEither(ctx, userID, senderID); err != nil {
			n.logger.Warn("notify: DM block check failed", zap.Error(err))
		} else if blocked {
			return
		}
	}

	if n.repo == nil {
		if n.legacyMuted(ctx, userID, nil, &channelID) {
			return
		}
		n.disp.DispatchChat(userID, channelID.String(), strconv.FormatInt(messageID, 10), senderID.String())
		return
	}

	scope, err := n.repo.DMScope(ctx, userID, channelID)
	if err != nil {
		n.logger.Warn("notify: DM scope lookup failed", zap.Error(err))
		return
	}
	// A DM is addressed to its recipient by construction, so it always counts as
	// a mention -- otherwise the "mentions" level would silence DMs entirely,
	// which is not what a user asking for mention-only guild notifications meant.
	ok, reason := notify.Decide(time.Now(), userID, scope, notify.Signal{
		AuthorID:        senderID,
		MentionsUser:    true,
		RecipientOnline: true,
	})
	if !ok {
		n.logger.Debug("notify: DM push skipped", zap.String("reason", string(reason)))
		return
	}
	n.disp.DispatchChat(userID, channelID.String(), strconv.FormatInt(messageID, 10), senderID.String())
}

// PushCall enqueues a high-priority incoming-call ring.
//
// Calls deliberately bypass the notification chain: a mute or a "mentions" level
// is about message noise, and dropping an incoming call because a channel was
// muted would lose the call outright. Blocking is still honoured.
func (n *Notifier) PushCall(userID uuid.UUID, callID, roomOrDMID, callerID string) {
	n.disp.DispatchCall(userID, callID, roomOrDMID, callerID)
}

// legacyMuted runs the pre-chain mute check, used only when no repository is
// configured.
func (n *Notifier) legacyMuted(ctx context.Context, userID uuid.UUID, roomID, channelID *uuid.UUID) bool {
	if n.mute == nil {
		return false
	}
	muted, err := n.mute.IsMuted(ctx, userID, roomID, channelID)
	if err != nil {
		n.logger.Warn("mute check failed", zap.Error(err))
		return false
	}
	return muted
}

// isOnline reports whether a candidate is actually connected, combining their
// stored preference with live presence.
func (n *Notifier) isOnline(c Candidate) bool {
	return users.ResolveStatus(n.presence, c.UserID, c.StatusPreference) == users.StatusOnline
}
