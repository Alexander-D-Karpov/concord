package push

import (
	stderrors "errors"
	"time"

	"context"

	"github.com/Alexander-D-Karpov/concord/internal/push/notify"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Candidate is one channel member plus every fact notify.Decide needs about
// them, all produced by a single query.
type Candidate struct {
	// UserID is the potential recipient.
	UserID uuid.UUID
	// Online reports whether the recipient is actually connected; it gates @here.
	//
	// It is resolved from live presence, not from users.status. That column holds
	// the status *preference* and migration 020 defaults it to 'online', so
	// reading it directly made every member count as online and @here behave
	// identically to @everyone.
	Online bool

	// StatusPreference is the raw users.status column, kept only so the caller
	// can combine it with presence. Not a displayable status.
	StatusPreference string
	// Blocked is true when a block exists in either direction between this
	// member and the message author.
	Blocked bool
	// MentionsRole is true when this member holds one of the roles the message
	// mentioned.
	MentionsRole bool
	// MentionsUser is true when this member was directly @mentioned.
	MentionsUser bool
	// Scope is the member's resolved override chain for this channel.
	Scope notify.Scope
}

// FanoutQuery selects the candidate set for one message.
type FanoutQuery struct {
	// ChannelID is the channel the message was posted in.
	ChannelID uuid.UUID
	// AuthorID is excluded from the result and is the other side of the block
	// check.
	AuthorID uuid.UUID
	// MessageID identifies the message_mentions rows to read.
	MessageID int64
	// IncludeAll selects every member. When false only members the message
	// actually mentions are returned, which is what keeps an ordinary message in
	// a very large guild from materializing one row per member.
	IncludeAll bool
}

// FanoutMeta is the cheap pre-flight lookup that decides how expensive the real
// fan-out is allowed to be.
type FanoutMeta struct {
	// GuildID owns the channel.
	GuildID uuid.UUID
	// MemberCount is guilds.member_count, maintained by the trigger added in
	// migration 024. It is denormalized on purpose: counting guild_members on
	// every message is exactly the cost this whole design exists to avoid.
	MemberCount int
}

// NotifyRepository reads everything the notification fan-out needs.
//
// Its one query deliberately crosses package ownership -- it reads
// notification_overrides (owned by features), blocked_users (social), guild_roles
// membership (perms) and message_mentions (chat) in one statement. That is the
// entire point: the alternative is one round trip per member per message, which
// is 1001 queries for a 1000-member guild. The query is strictly read-only and
// this is the only place it happens.
type NotifyRepository struct {
	pool *pgxpool.Pool
}

// NewNotifyRepository builds a NotifyRepository over pool.
func NewNotifyRepository(pool *pgxpool.Pool) *NotifyRepository {
	return &NotifyRepository{pool: pool}
}

// Meta resolves a channel to its guild and that guild's member count.
//
// It is a separate round trip from ListCandidates because its answer decides
// ListCandidates' IncludeAll argument -- the ceiling has to be known before the
// expensive query is shaped. Both hits are single-row indexed lookups, so a
// message costs two queries regardless of guild size.
func (r *NotifyRepository) Meta(ctx context.Context, channelID uuid.UUID) (FanoutMeta, error) {
	var m FanoutMeta
	err := r.pool.QueryRow(ctx, `
		SELECT g.id, g.member_count
		FROM channels c
		JOIN guilds g ON g.id = c.guild_id
		WHERE c.id = $1 AND c.deleted_at IS NULL AND g.deleted_at IS NULL
	`, channelID).Scan(&m.GuildID, &m.MemberCount)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return FanoutMeta{}, nil
	}
	return m, err
}

// listCandidatesSQL is the whole fan-out in one statement.
//
// Notes on the joins, each of which is load-bearing:
//
//   - channel_members is the membership read seam (migration 028); it maps a
//     channel to the members of its owning guild.
//   - The block EXISTS is symmetric. The recipient blocking the author is the
//     obvious case; the author blocking the recipient is included because
//     notifying someone about a message from a person who blocked them is a
//     one-way channel the blocker did not consent to.
//   - The three notification_overrides joins each pin the scope columns they do
//     NOT use to NULL. Without that, joining on channel alone can match a user's
//     guild row as well and multiply the candidate rows -- one duplicate push
//     per extra match.
//   - guild_settings is LEFT JOINed because a guild need not have a settings
//     row; COALESCE supplies the 'all' default.
//   - The final IncludeAll predicate is what makes an ordinary message in a
//     100k-member guild touch only the mentioned rows.
const listCandidatesSQL = `
WITH mentioned_roles AS (
    SELECT role_id FROM message_mentions
    WHERE message_id = $3 AND mention_type = 'role' AND role_id IS NOT NULL
)
SELECT cm.user_id,
       COALESCE(u.status, 'offline'),
       EXISTS (SELECT 1 FROM blocked_users b
               WHERE (b.blocker_id = cm.user_id AND b.blocked_id = $2)
                  OR (b.blocker_id = $2 AND b.blocked_id = cm.user_id)),
       EXISTS (SELECT 1 FROM role_members rm
               JOIN mentioned_roles mr ON mr.role_id = rm.role_id
               WHERE rm.guild_id = cm.guild_id AND rm.user_id = cm.user_id),
       EXISTS (SELECT 1 FROM message_mentions mm
               WHERE mm.message_id = $3 AND mm.mention_type = 'user' AND mm.user_id = cm.user_id),
       ch.override_level, ch.mute_until, ch.suppress_everyone,
       g.override_level,  g.mute_until,  g.suppress_everyone,
       ud.override_level, ud.mute_until, ud.suppress_everyone,
       COALESCE(gs.default_notification_level, 'all')
FROM channel_members cm
JOIN users u ON u.id = cm.user_id AND u.deleted_at IS NULL
LEFT JOIN guild_settings gs ON gs.guild_id = cm.guild_id
LEFT JOIN notification_overrides ch
       ON ch.user_id = cm.user_id AND ch.room_id = cm.room_id
      AND ch.guild_id IS NULL AND ch.channel_id IS NULL
LEFT JOIN notification_overrides g
       ON g.user_id = cm.user_id AND g.guild_id = cm.guild_id
      AND g.room_id IS NULL AND g.channel_id IS NULL
LEFT JOIN notification_overrides ud
       ON ud.user_id = cm.user_id
      AND ud.guild_id IS NULL AND ud.room_id IS NULL AND ud.channel_id IS NULL
WHERE cm.room_id = $1
  AND cm.user_id <> $2
  AND ($4 OR EXISTS (
        SELECT 1 FROM message_mentions mm2
        WHERE mm2.message_id = $3
          AND ((mm2.mention_type = 'user' AND mm2.user_id = cm.user_id)
            OR (mm2.mention_type = 'role'
                AND mm2.role_id IN (SELECT role_id FROM mentioned_roles)
                AND EXISTS (SELECT 1 FROM role_members rm2
                            WHERE rm2.role_id = mm2.role_id
                              AND rm2.guild_id = cm.guild_id
                              AND rm2.user_id = cm.user_id)))))
`

// ListCandidates returns every member of q.ChannelID that could be notified
// about q.MessageID, with their block status, mention flags and resolved
// override chain, in one round trip.
//
// A row that fails to scan aborts the call rather than being skipped: a partial
// candidate set means silently notifying fewer people than the message asked
// for, and silence is the failure mode that is impossible to notice.
func (r *NotifyRepository) ListCandidates(ctx context.Context, q FanoutQuery) ([]Candidate, error) {
	rows, err := r.pool.Query(ctx, listCandidatesSQL, q.ChannelID, q.AuthorID, q.MessageID, q.IncludeAll)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Candidate
	for rows.Next() {
		var (
			c                                 Candidate
			chLevel, gLevel, udLevel          *string
			chMute, gMute, udMute             *time.Time
			chSuppress, gSuppress, udSuppress *bool
			guildDefault                      string
		)
		if err := rows.Scan(
			&c.UserID, &c.StatusPreference, &c.Blocked, &c.MentionsRole, &c.MentionsUser,
			&chLevel, &chMute, &chSuppress,
			&gLevel, &gMute, &gSuppress,
			&udLevel, &udMute, &udSuppress,
			&guildDefault,
		); err != nil {
			return nil, err
		}

		c.Scope = notify.Scope{
			Channel:      newOverride(chLevel, chMute, chSuppress),
			Guild:        newOverride(gLevel, gMute, gSuppress),
			UserDefault:  newOverride(udLevel, udMute, udSuppress),
			GuildDefault: notify.ParseLevel(guildDefault),
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DMScope resolves the override chain for one side of a DM.
//
// A DM has no guild, so only two layers exist: the per-channel row (keyed on
// notification_overrides.channel_id, which for DMs is the DM channel) and the
// user's global default. Two rows for one recipient is a single indexed lookup,
// so the 1:1 path does not need the batch machinery above.
func (r *NotifyRepository) DMScope(ctx context.Context, userID, channelID uuid.UUID) (notify.Scope, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT channel_id, override_level, mute_until, suppress_everyone
		FROM notification_overrides
		WHERE user_id = $1
		  AND guild_id IS NULL AND room_id IS NULL
		  AND (channel_id = $2 OR channel_id IS NULL)
	`, userID, channelID)
	if err != nil {
		return notify.Scope{}, err
	}
	defer rows.Close()

	scope := notify.Scope{GuildDefault: notify.LevelAll}
	for rows.Next() {
		var (
			scopedChannel *uuid.UUID
			level         *string
			mute          *time.Time
			suppress      *bool
		)
		if err := rows.Scan(&scopedChannel, &level, &mute, &suppress); err != nil {
			return scope, err
		}
		o := newOverride(level, mute, suppress)
		if scopedChannel == nil {
			scope.UserDefault = o
		} else {
			scope.Channel = o
		}
	}
	return scope, rows.Err()
}

// newOverride builds an Override from three nullable columns, returning nil when
// the LEFT JOIN found no row at all.
//
// The all-nil case has to be distinguished from a present-but-empty row: a row
// that exists with override_level NULL still contributes its mute_until, and
// collapsing the two would drop that mute.
func newOverride(level *string, mute *time.Time, suppress *bool) *notify.Override {
	if level == nil && mute == nil && suppress == nil {
		return nil
	}
	o := &notify.Override{MuteUntil: mute}
	if level != nil {
		o.Level = notify.ParseLevel(*level)
	}
	if suppress != nil {
		o.SuppressEveryone = *suppress
	}
	return o
}
