package notify

import (
	"time"

	"github.com/google/uuid"
)

// Level is a notification level. The string values are a storage contract: they
// are the values the CHECK on notification_overrides.override_level (migration
// 013) and on guild_settings.default_notification_level (migration 037) allow.
type Level string

const (
	// LevelDefault means "no opinion at this layer" -- defer to the next one.
	LevelDefault Level = "default"
	// LevelAll notifies on every message.
	LevelAll Level = "all"
	// LevelMentions notifies only when the message mentions the recipient.
	LevelMentions Level = "mentions"
	// LevelNothing never notifies.
	LevelNothing Level = "nothing"
)

// ParseLevel maps a stored string to a Level, treating anything unrecognized --
// including the empty string a NULL column scans to -- as LevelDefault.
//
// Falling back to LevelDefault rather than LevelAll matters: a corrupt or
// unknown value should defer to the rest of the chain, not override it.
func ParseLevel(s string) Level {
	switch Level(s) {
	case LevelAll:
		return LevelAll
	case LevelMentions:
		return LevelMentions
	case LevelNothing:
		return LevelNothing
	default:
		return LevelDefault
	}
}

// Override is one layer of the precedence chain: a notification_overrides row
// with its scope columns stripped, since the scope is implied by which field of
// Scope it lands in.
type Override struct {
	// Level is the level this layer asserts; LevelDefault means "no opinion".
	Level Level
	// MuteUntil is a hard silence window; nil means not muted at this layer.
	MuteUntil *time.Time
	// SuppressEveryone drops @everyone/@here pings for this recipient.
	SuppressEveryone bool
}

// Scope is the full override chain for one recipient in one channel. Any layer
// may be nil, meaning the recipient has no row at that scope.
type Scope struct {
	// Channel is the recipient's override for this specific channel.
	Channel *Override
	// Guild is the recipient's override for the guild that owns the channel.
	Guild *Override
	// UserDefault is the recipient's global default (the row with every scope
	// column NULL).
	UserDefault *Override
	// GuildDefault is guild_settings.default_notification_level. It is the
	// weakest layer and is never allowed to be LevelNothing -- a guild may not
	// silence its members by default.
	GuildDefault Level
}

// Signal describes what one message did to one recipient. Every field is a fact
// about the (message, recipient) pair, already computed by the fan-out query.
type Signal struct {
	// AuthorID is who sent the message; a recipient equal to it never notifies.
	AuthorID uuid.UUID
	// MentionsUser is true when the recipient is directly @mentioned (including
	// a reply-mention of them).
	MentionsUser bool
	// MentionsRole is true when the message mentions a role the recipient holds.
	MentionsRole bool
	// MentionsHere is true when the message carries @here.
	MentionsHere bool
	// MentionsEveryone is true when the message carries @everyone.
	MentionsEveryone bool
	// AuthorBlocked is true when a block exists between recipient and author.
	AuthorBlocked bool
	// RecipientOnline gates @here, which by definition only reaches online
	// members.
	RecipientOnline bool
}

// Reason explains a Decide outcome. It is logged on every drop and asserted in
// the table tests, so that "nobody got notified" is always attributable to a
// named rule rather than to an unexplained false.
type Reason string

const (
	// ReasonSelf: the recipient wrote the message.
	ReasonSelf Reason = "self"
	// ReasonBlocked: a block exists between recipient and author.
	ReasonBlocked Reason = "blocked"
	// ReasonMuted: a mute window is open for this recipient.
	ReasonMuted Reason = "muted"
	// ReasonLevelNothing: the effective level is "nothing".
	ReasonLevelNothing Reason = "level_nothing"
	// ReasonNotMentioned: the effective level is "mentions" and this message
	// does not mention the recipient.
	ReasonNotMentioned Reason = "level_mentions_no_mention"
	// ReasonSuppressEveryone: the only thing that would have notified the
	// recipient was an @everyone/@here they suppressed.
	ReasonSuppressEveryone Reason = "suppress_everyone"
	// ReasonMention: the message mentions the recipient.
	ReasonMention Reason = "mention"
	// ReasonAll: the effective level is "all".
	ReasonAll Reason = "level_all"
)

// Decide reports whether a message should notify a recipient, and why.
//
// It is pure: no I/O, no clock read, no allocation. now is passed so tests can
// pin the mute window and so every recipient in one fan-out is evaluated against
// the same instant.
//
// The order of the gates is the specification, and each one is there for a
// reason:
//
//  1. Self. You are not notified about your own message, at any level.
//  2. Block. Evaluated before every level rule, so a blocked user's @mention,
//     @everyone and @here are all inert -- a block that a direct mention could
//     punch through would not be a block.
//  3. Mute window. A live mute_until outranks every level, including an
//     explicit "all" and including a direct @mention. That is the point of a
//     mute: it is a time-boxed hard silence, not a level.
//  4. Level, after suppress_everyone has downgraded any broad mention.
//
// suppress_everyone downgrades rather than silences. The earlier draft of this
// rule returned false outright when a suppressed recipient got a broad-only
// ping; that is wrong for a recipient on LevelAll, who receives every message in
// the channel anyway and would suddenly lose exactly the ones containing an
// @everyone. Here the broad flag is simply cleared and the level is evaluated
// normally, so the setting means "@everyone does not add a ping for me" -- which
// is what the name says.
func Decide(now time.Time, recipient uuid.UUID, s Scope, sig Signal) (bool, Reason) {
	if recipient == sig.AuthorID {
		return false, ReasonSelf
	}
	if sig.AuthorBlocked {
		return false, ReasonBlocked
	}

	level, mute, suppress := Resolve(s)

	if mute != nil && mute.After(now) {
		return false, ReasonMuted
	}

	// @here only reaches members who are actually online; that is its entire
	// difference from @everyone.
	broad := sig.MentionsEveryone || (sig.MentionsHere && sig.RecipientOnline)
	suppressed := suppress && broad
	if suppressed {
		broad = false
	}

	mentioned := sig.MentionsUser || sig.MentionsRole || broad

	switch level {
	case LevelNothing:
		return false, ReasonLevelNothing
	case LevelMentions:
		if mentioned {
			return true, ReasonMention
		}
		if suppressed {
			return false, ReasonSuppressEveryone
		}
		return false, ReasonNotMentioned
	default:
		// LevelAll, and any value that fell through Resolve's normalization.
		if mentioned {
			return true, ReasonMention
		}
		return true, ReasonAll
	}
}

// Resolve walks the precedence chain and returns the effective level, the
// furthest-out mute deadline, and whether any layer suppresses broad mentions.
//
// The level is fixed by the first layer that names something other than
// LevelDefault, walking channel -> guild -> user default, then falling back to
// the guild default and finally to LevelAll. mute and suppress are folded across
// *all* layers instead, because they are opt-in silencing: taking only the most
// specific layer's value would let a channel row that merely sets a level cancel
// a guild-wide mute the user deliberately set.
//
// A GuildDefault of LevelNothing is ignored (treated as LevelAll). The column's
// CHECK already forbids it, and honouring it here would let a guild silence
// every member who never touched their settings.
func Resolve(s Scope) (Level, *time.Time, bool) {
	level := LevelDefault
	var mute *time.Time
	suppress := false

	for _, o := range []*Override{s.Channel, s.Guild, s.UserDefault} {
		if o == nil {
			continue
		}
		if level == LevelDefault && o.Level != LevelDefault && o.Level != "" {
			level = o.Level
		}
		if o.MuteUntil != nil && (mute == nil || o.MuteUntil.After(*mute)) {
			mute = o.MuteUntil
		}
		suppress = suppress || o.SuppressEveryone
	}

	if level == LevelDefault {
		switch s.GuildDefault {
		case LevelAll, LevelMentions:
			level = s.GuildDefault
		}
	}
	if level == LevelDefault || level == "" {
		level = LevelAll
	}
	return level, mute, suppress
}
