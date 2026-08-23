package automod

import (
	"time"

	"github.com/google/uuid"
)

// TriggerKind names what a rule looks at. The numeric values are stored in
// automod_rules.trigger_kind, so they may never be renumbered.
//
// A rule has exactly one trigger. Composition is expressed by writing several
// rules, not by nesting conditions: every rule in a guild is compiled together
// into one snapshot on a path that runs for every message, and a condition tree
// would make both the load and the compile recursive to buy expressive power
// nobody has asked for.
type TriggerKind int16

const (
	// TriggerKeyword matches literal words and phrases, with `*` and `?`
	// wildcards, guarded by the rule's allow-list. This is the trigger that
	// replaces the guild word filter's blunt masking.
	TriggerKeyword TriggerKind = 1
	// TriggerRegex matches raw RE2 patterns. It is strictly more powerful than
	// TriggerKeyword and strictly harder to get right; the keyword form exists so
	// that the common case does not require an operator to write a regex.
	TriggerRegex TriggerKind = 2
	// TriggerLink matches URLs by host. With an allow-list it becomes
	// "only these domains are permitted"; with a deny-list, "these are not".
	TriggerLink TriggerKind = 3
	// TriggerMentionSpam trips on a message carrying more than MentionLimit
	// distinct mentions.
	TriggerMentionSpam TriggerKind = 4
	// TriggerSpamRepeat trips when the same content is posted Threshold times
	// within WindowSecs.
	TriggerSpamRepeat TriggerKind = 5
	// TriggerSpamRate trips when an author posts Threshold messages within
	// WindowSecs, regardless of content.
	TriggerSpamRate TriggerKind = 6
)

// Valid reports whether k is an allocated trigger kind. Anything else is either a
// row written by a newer binary or corruption, and is skipped rather than
// evaluated — see compileRule.
func (k TriggerKind) Valid() bool { return k >= TriggerKeyword && k <= TriggerSpamRate }

// String renders k as its stable wire name, used in audit metadata and flags.
func (k TriggerKind) String() string {
	switch k {
	case TriggerKeyword:
		return "KEYWORD"
	case TriggerRegex:
		return "REGEX"
	case TriggerLink:
		return "LINK"
	case TriggerMentionSpam:
		return "MENTION_SPAM"
	case TriggerSpamRepeat:
		return "SPAM_REPEAT"
	case TriggerSpamRate:
		return "SPAM_RATE"
	default:
		return "UNKNOWN"
	}
}

// NeedsCounter reports whether evaluating k requires the Redis window counter.
//
// The evaluator uses this to split a guild's rules into the part that works from
// the in-process compiled snapshot alone and the part that needs Redis. When
// Redis is unreachable the second part is skipped and the first still runs, so a
// cache outage degrades automod to content filtering instead of disabling it.
func (k TriggerKind) NeedsCounter() bool {
	return k == TriggerSpamRepeat || k == TriggerSpamRate
}

// ActionSet is the set of things a rule does when it trips, held as a bitmask
// because actions compose: "block it, time them out and record it" is one rule,
// not three. The values are stored in automod_rules.actions.
type ActionSet int32

const (
	// ActionLog records the hit and does nothing else. It is the trial-run
	// action: an operator turns a new rule on with ActionLog only, watches the
	// audit trail for a day, and promotes it once it stops catching innocents.
	ActionLog ActionSet = 1 << 0
	// ActionFlag files the message into the guild's review queue
	// (automod_flags). It composes with ActionBlock, in which case the flag is
	// the only surviving record of a message that was never persisted.
	ActionFlag ActionSet = 1 << 1
	// ActionBlock rejects the send. The author is told their message was blocked
	// and by which rule; see Decision.
	ActionBlock ActionSet = 1 << 2
	// ActionTimeout silences the author for the rule's TimeoutSecs, through the
	// same guild_members.timeout_until the manual TimeoutMember RPC writes.
	ActionTimeout ActionSet = 1 << 3
)

// allActions is the union of allocated action bits, used to reject stored values
// carrying bits this binary does not understand.
const allActions = ActionLog | ActionFlag | ActionBlock | ActionTimeout

// Has reports whether a contains every bit of p. Like permissions.Bits.Has this
// is all-of rather than any-of, so a mistyped multi-bit argument under-matches
// instead of over-matching.
func (a ActionSet) Has(p ActionSet) bool { return a&p == p }

// Names returns the stable wire names of the set bits, in bit order, for audit
// metadata and flag records.
func (a ActionSet) Names() []string {
	out := make([]string, 0, 4)
	for _, e := range []struct {
		bit  ActionSet
		name string
	}{
		{ActionLog, "LOG"},
		{ActionFlag, "FLAG"},
		{ActionBlock, "BLOCK"},
		{ActionTimeout, "TIMEOUT"},
	} {
		if a&e.bit != 0 {
			out = append(out, e.name)
		}
	}
	return out
}

// Rule is one configured automod rule, as stored. It is the write-side shape;
// the evaluator never sees it, only the compiled form (see compiledRule).
//
// Which payload fields are meaningful depends on Trigger. The database enforces
// that with a CHECK per kind (migration 040), so a Rule read back from storage is
// always internally consistent; Validate applies the same rules on the way in so
// a client gets a specific message instead of a constraint name.
type Rule struct {
	ID      uuid.UUID
	GuildID uuid.UUID
	Name    string
	Enabled bool
	Trigger TriggerKind
	Actions ActionSet

	// Terms are the patterns for TriggerKeyword/TriggerRegex, or the denied
	// domains for TriggerLink.
	Terms []string
	// AllowTerms suppress a keyword hit that falls inside one of them — the
	// Scunthorpe guard. For TriggerLink a non-empty AllowTerms switches the rule
	// into allow-list mode.
	AllowTerms []string

	// MentionLimit is the distinct-mention count that trips TriggerMentionSpam.
	MentionLimit int
	// Threshold and WindowSecs parameterize the two spam triggers.
	Threshold  int
	WindowSecs int
	// TimeoutSecs is how long ActionTimeout silences the author.
	TimeoutSecs int

	ExemptRoleIDs    []uuid.UUID
	ExemptChannelIDs []uuid.UUID

	CreatedBy *uuid.UUID
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Config is a guild's automod configuration: the master switch plus the anti-raid
// parameters. A guild with no row has DefaultConfig, which is off.
type Config struct {
	GuildID uuid.UUID
	Enabled bool

	RaidEnabled            bool
	RaidJoinWindowSecs     int
	RaidJoinThreshold      int
	RaidMinAccountAgeHours int
	// RaidLockdownSecs is how long an automatically engaged lockdown lasts.
	// Zero means it holds until a moderator releases it; see raid.go for why the
	// default is a timed release.
	RaidLockdownSecs int
	// RaidQueueJoins decides whether joins during a lockdown are admitted and
	// queued for review, or refused outright.
	RaidQueueJoins bool

	// Version is the monotonic counter bumped by every config or rule write. It
	// is what makes a snapshot refresh a single integer read rather than a
	// recompile; see cache.go.
	Version   int64
	UpdatedAt time.Time
}

// DefaultConfig is the configuration of a guild that has never been configured:
// automod on, anti-raid off.
//
// The asymmetry is deliberate. Content rules do nothing until an operator writes
// one, so leaving the master switch on costs a guild with no rules exactly
// nothing and removes a "why is my rule not firing" failure mode. Anti-raid, by
// contrast, acts on join velocity with thresholds that are only right for a
// guild of a particular size — a default-on detector would lock down a guild
// that got linked on social media, which is a self-inflicted outage.
func DefaultConfig(guildID uuid.UUID) Config {
	return Config{
		GuildID:                guildID,
		Enabled:                true,
		RaidEnabled:            false,
		RaidJoinWindowSecs:     60,
		RaidJoinThreshold:      10,
		RaidMinAccountAgeHours: 0,
		RaidLockdownSecs:       600,
		RaidQueueJoins:         true,
		Version:                0,
	}
}

// Lockdown is an engaged anti-raid lockdown. Its absence is the normal state:
// releasing deletes the row, so a lockdown that exists is a lockdown in force,
// subject to Expired.
type Lockdown struct {
	GuildID   uuid.UUID
	EngagedAt time.Time
	// ExpiresAt is nil for a lockdown that holds until explicitly released.
	ExpiresAt *time.Time
	// EngagedBy is nil when the raid detector engaged it rather than a person.
	EngagedBy *uuid.UUID
	Reason    string
	JoinCount int
}

// Expired reports whether a timed lockdown's deadline has passed. A lockdown with
// no deadline never expires.
//
// Expiry is evaluated on read rather than swept by a background job, for the same
// reason guild timeouts are: the only moment the answer matters is the moment
// somebody asks, and a sweeper adds a second source of truth that can lag.
func (l *Lockdown) Expired(now time.Time) bool {
	return l != nil && l.ExpiresAt != nil && !l.ExpiresAt.After(now)
}

// JoinQueueEntry is one joiner held for moderator review because they arrived
// during a lockdown.
type JoinQueueEntry struct {
	GuildID        uuid.UUID
	UserID         uuid.UUID
	QueuedAt       time.Time
	AccountAgeSecs int64
	Reason         string
	ResolvedAt     *time.Time
	ResolvedBy     *uuid.UUID
	// Approved is nil until resolved, then true for keep and false for remove.
	Approved *bool
}

// Flag is one entry in a guild's review queue, raised by ActionFlag.
type Flag struct {
	ID        uuid.UUID
	GuildID   uuid.UUID
	ChannelID uuid.UUID
	// RuleID is nil once the rule that raised the flag has been deleted; RuleName
	// is denormalized so the flag stays reviewable regardless.
	RuleID   *uuid.UUID
	RuleName string
	AuthorID uuid.UUID
	// MessageID is nil when the same rule also blocked the send, because a
	// blocked message is never persisted and there is nothing to point at.
	MessageID      *int64
	ContentExcerpt string
	Matched        string
	Actions        ActionSet
	CreatedAt      time.Time
	ResolvedAt     *time.Time
	ResolvedBy     *uuid.UUID
}

// Message is the input to Evaluate: everything the rules can look at, and
// nothing else.
//
// It is a value type carrying already-known ids rather than a reference to the
// chat message, so the evaluator cannot accidentally issue a query the caller did
// not budget for. MessageID is zero on the send path (the message does not exist
// yet) and set on the edit path.
type Message struct {
	GuildID   uuid.UUID
	ChannelID uuid.UUID
	AuthorID  uuid.UUID
	Content   string
	// MessageID is zero for a send, non-zero for an edit of an existing message.
	MessageID int64
}

// Decision is the evaluator's answer for one message: the union of what the
// rules that tripped want done.
//
// The zero Decision is "nothing matched", which is the overwhelmingly common
// case and costs no allocation.
type Decision struct {
	// Actions is the union of the ActionSets of every rule that tripped.
	Actions ActionSet
	// Hits are the rules that tripped, in rule order. Empty for the zero value.
	Hits []Hit
	// Degraded is true when at least one rule could not be evaluated because a
	// dependency was unreachable. It does not change the outcome — automod fails
	// open, see the package doc — but it is recorded so an operator can tell
	// "nothing matched" from "we could not look".
	Degraded bool
	// FlagIDs are the review-queue entries this decision raised. They are
	// returned so a caller that goes on to persist the message can link them to
	// it with Service.LinkFlags; a caller that does not is still left with a
	// complete, reviewable flag.
	FlagIDs []uuid.UUID
}

// Hit is one rule tripping on one message.
type Hit struct {
	RuleID   uuid.UUID
	RuleName string
	Trigger  TriggerKind
	Actions  ActionSet
	// Matched is the offending fragment — the matched word, the denied host, the
	// mention count. It is bounded by maxMatchedLength and is what an audit
	// record and a review queue entry show.
	Matched string
	// TimeoutSecs is the rule's configured timeout, carried so the caller does
	// not have to look the rule back up.
	TimeoutSecs int
}

// Blocked reports whether the decision rejects the send.
func (d Decision) Blocked() bool { return d.Actions.Has(ActionBlock) }

// Empty reports whether nothing tripped.
func (d Decision) Empty() bool { return len(d.Hits) == 0 }

// BlockReason returns a short, client-safe explanation naming the first blocking
// rule, or "" when nothing blocked.
//
// It names the rule but never the pattern. Echoing the matched pattern back
// would turn the send endpoint into an oracle a spammer can use to reverse the
// guild's whole word list one probe at a time; the rule's own name is what a
// confused member needs in order to ask a moderator about it.
func (d Decision) BlockReason() string {
	for _, h := range d.Hits {
		if h.Actions.Has(ActionBlock) {
			return h.RuleName
		}
	}
	return ""
}

// BlockReasonOrFirst returns the blocking rule's name, falling back to the first
// rule that tripped. It is used for audit metadata, where "which rule caused
// this" must always have an answer — a timeout can be applied by a rule that
// does not also block.
func (d Decision) BlockReasonOrFirst() string {
	if r := d.BlockReason(); r != "" {
		return r
	}
	if len(d.Hits) > 0 {
		return d.Hits[0].RuleName
	}
	return ""
}

// TimeoutDuration returns the longest timeout any tripped rule asks for, or zero
// when none does.
//
// Longest rather than first or shortest: when two rules both fire on one message
// the guild has expressed two opinions about how serious it is, and honouring
// the milder one would make the stricter rule unreachable whenever it overlaps.
func (d Decision) TimeoutDuration() time.Duration {
	var max int
	for _, h := range d.Hits {
		if h.Actions.Has(ActionTimeout) && h.TimeoutSecs > max {
			max = h.TimeoutSecs
		}
	}
	return time.Duration(max) * time.Second
}
