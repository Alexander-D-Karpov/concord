// Package permissions defines Concord's permission bitfield and the pure
// functions that resolve it. It is the single source of truth for what every
// permission bit means and how guild-wide and per-channel grants combine.
//
// The package is a deliberate leaf: it imports nothing from internal/, so every
// domain package (rooms, chat, membership, admin, voice, …) can depend on it
// without creating a cycle. Keep it that way — an import of another internal
// package here would force callers into an import graph they cannot escape.
//
// It performs no I/O. Resolution operates on a Snapshot of already-loaded data
// (see resolve.go), which makes the rules exhaustively testable and lets callers
// choose their own caching strategy.
package permissions

import (
	"fmt"
	"strconv"
)

// Bits is a set of permissions held as a 63-bit field.
//
// # Bit 63 is permanently reserved and must never be allocated
//
// Bits is stored as a Go int64 and, in Postgres, as a BIGINT. Both are signed,
// so a value with bit 63 set is negative. That would break `permissions > 0`
// filters, ORDER BY on the column, and any client that decodes the field as a
// signed integer — silently, and only for guilds unlucky enough to hold the
// top bit. Allocations therefore stop at bit 62; see migration
// 027_permissions_v2.sql, which states the same rule on the schema side. A test
// asserts no allocated bit is >= 63.
type Bits int64

// General permissions (bits 0-9): guild-level structure and identity.
const (
	// ViewChannel gates visibility of a channel. Without it every other
	// channel-scoped bit is stripped during resolution (see channelScoped).
	ViewChannel Bits = 1 << 0
	// CreateInvite allows generating invites to the guild.
	CreateInvite Bits = 1 << 1
	// ChangeNickname allows changing one's own nickname.
	ChangeNickname Bits = 1 << 2
	// ManageNicknames allows changing other members' nicknames.
	ManageNicknames Bits = 1 << 3
	// ManageChannels allows creating, editing and deleting channels.
	ManageChannels Bits = 1 << 4
	// ManageGuild allows editing guild settings.
	ManageGuild Bits = 1 << 5
	// ManageRoles allows creating and editing roles and channel overwrites,
	// bounded by the actor's own hierarchy position (see TopPosition).
	ManageRoles Bits = 1 << 6
	// ViewAuditLog allows reading the guild audit log.
	ViewAuditLog Bits = 1 << 7
	// ManageExpressions allows managing custom emoji and stickers.
	ManageExpressions Bits = 1 << 8
	// Administrator implies every other permission and bypasses all channel
	// overwrites. It is expanded to All by the resolver rather than stored
	// expanded, so a role keeps meaning "admin" as new bits are allocated.
	Administrator Bits = 1 << 9
)

// Text permissions (bits 10-19): messaging inside a channel.
const (
	// SendMessages allows posting messages in a channel.
	SendMessages Bits = 1 << 10
	// EmbedLinks allows the server to unfurl links posted by this member.
	EmbedLinks Bits = 1 << 11
	// AttachFiles allows uploading attachments.
	AttachFiles Bits = 1 << 12
	// AddReactions allows adding a new reaction emoji to a message.
	AddReactions Bits = 1 << 13
	// UseExternalEmoji allows using emoji from other guilds.
	UseExternalEmoji Bits = 1 << 14
	// MentionEveryone allows @everyone, @here and mentioning roles that are
	// not marked mentionable.
	MentionEveryone Bits = 1 << 15
	// ReadMessageHistory allows reading messages posted before joining or
	// before opening the channel.
	ReadMessageHistory Bits = 1 << 16
	// ManageMessages allows deleting others' messages.
	ManageMessages Bits = 1 << 17
	// PinMessages allows pinning and unpinning messages.
	PinMessages Bits = 1 << 18
	// CreatePolls allows starting a poll.
	CreatePolls Bits = 1 << 19
)

// Voice permissions (bits 22-29). Bits 20 and 21 are intentionally left
// unallocated as headroom for the text group, so future text bits stay
// contiguous with their neighbours.
const (
	// Connect allows joining a voice channel.
	Connect Bits = 1 << 22
	// Speak allows transmitting audio once connected.
	Speak Bits = 1 << 23
	// UseVoiceActivity allows open-mic transmission; without it the client is
	// restricted to push-to-talk.
	UseVoiceActivity Bits = 1 << 24
	// PrioritySpeaker allows attenuating other speakers while talking.
	PrioritySpeaker Bits = 1 << 25
	// MuteMembers allows server-muting other members.
	MuteMembers Bits = 1 << 26
	// DeafenMembers allows server-deafening other members.
	DeafenMembers Bits = 1 << 27
	// MoveMembers allows moving or disconnecting members from voice channels.
	MoveMembers Bits = 1 << 28
	// ManageVoiceServer allows administering voice-server assignment for the
	// guild (which concord-voice node its channels are pinned to).
	ManageVoiceServer Bits = 1 << 29
)

// Video permissions (bits 30-32).
const (
	// SendVideo allows publishing a camera stream.
	SendVideo Bits = 1 << 30
	// SendScreenshare allows publishing a screen share.
	SendScreenshare Bits = 1 << 31
	// RequestToSpeak allows raising a hand in a stage-style channel.
	RequestToSpeak Bits = 1 << 32
)

// Moderation permissions (bits 34-37). Bit 33 is unallocated headroom for the
// video group.
const (
	// KickMembers allows removing members from the guild.
	KickMembers Bits = 1 << 34
	// BanMembers allows banning and unbanning.
	BanMembers Bits = 1 << 35
	// ModerateMembers allows timing out members.
	ModerateMembers Bits = 1 << 36
	// BypassSlowMode exempts the holder from per-channel slow mode.
	BypassSlowMode Bits = 1 << 37
)

// Task permissions (bits 40-43). Bits 38-39 are unallocated headroom for the
// moderation group.
const (
	// ViewTasks allows reading the guild's task board.
	ViewTasks Bits = 1 << 40
	// CreateTasks allows creating tasks.
	CreateTasks Bits = 1 << 41
	// ManageTasks allows editing and deleting any task.
	ManageTasks Bits = 1 << 42
	// AssignTasks allows assigning tasks to other members.
	AssignTasks Bits = 1 << 43
)

// Calendar permissions (bits 46-48). Bits 44-45 are unallocated headroom for
// the tasks group.
const (
	// ViewEvents allows reading the guild calendar.
	ViewEvents Bits = 1 << 46
	// CreateEvents allows scheduling events.
	CreateEvents Bits = 1 << 47
	// ManageEvents allows editing and cancelling any event.
	ManageEvents Bits = 1 << 48
)

// Permission group names, returned by Group. They are stable wire values used
// to section the permission editor in clients, so do not rename them.
const (
	GroupGeneral    = "general"
	GroupText       = "text"
	GroupVoice      = "voice"
	GroupVideo      = "video"
	GroupModeration = "moderation"
	GroupTasks      = "tasks"
	GroupCalendar   = "calendar"
)

// definition is one catalog entry. Name and Group live next to the bit in a
// single table so a new permission cannot be added with a name but no group (or
// vice versa) — the compiler requires all three fields.
type definition struct {
	bit   Bits
	name  string
	group string
}

// catalog is the authoritative list of allocated bits. Named, All and Group are
// all derived from it at init, so there is exactly one place to edit when a
// permission is added. The bit numbers here are mirrored by
// internal/infra/migrations/028_permissions_backfill.sql; changing one without
// the other silently re-labels existing stored permissions.
var catalog = []definition{
	{ViewChannel, "VIEW_CHANNEL", GroupGeneral},
	{CreateInvite, "CREATE_INVITE", GroupGeneral},
	{ChangeNickname, "CHANGE_NICKNAME", GroupGeneral},
	{ManageNicknames, "MANAGE_NICKNAMES", GroupGeneral},
	{ManageChannels, "MANAGE_CHANNELS", GroupGeneral},
	{ManageGuild, "MANAGE_GUILD", GroupGeneral},
	{ManageRoles, "MANAGE_ROLES", GroupGeneral},
	{ViewAuditLog, "VIEW_AUDIT_LOG", GroupGeneral},
	{ManageExpressions, "MANAGE_EXPRESSIONS", GroupGeneral},
	{Administrator, "ADMINISTRATOR", GroupGeneral},

	{SendMessages, "SEND_MESSAGES", GroupText},
	{EmbedLinks, "EMBED_LINKS", GroupText},
	{AttachFiles, "ATTACH_FILES", GroupText},
	{AddReactions, "ADD_REACTIONS", GroupText},
	{UseExternalEmoji, "USE_EXTERNAL_EMOJI", GroupText},
	{MentionEveryone, "MENTION_EVERYONE", GroupText},
	{ReadMessageHistory, "READ_MESSAGE_HISTORY", GroupText},
	{ManageMessages, "MANAGE_MESSAGES", GroupText},
	{PinMessages, "PIN_MESSAGES", GroupText},
	{CreatePolls, "CREATE_POLLS", GroupText},

	{Connect, "CONNECT", GroupVoice},
	{Speak, "SPEAK", GroupVoice},
	{UseVoiceActivity, "USE_VOICE_ACTIVITY", GroupVoice},
	{PrioritySpeaker, "PRIORITY_SPEAKER", GroupVoice},
	{MuteMembers, "MUTE_MEMBERS", GroupVoice},
	{DeafenMembers, "DEAFEN_MEMBERS", GroupVoice},
	{MoveMembers, "MOVE_MEMBERS", GroupVoice},
	{ManageVoiceServer, "MANAGE_VOICE_SERVER", GroupVoice},

	{SendVideo, "SEND_VIDEO", GroupVideo},
	{SendScreenshare, "SEND_SCREENSHARE", GroupVideo},
	{RequestToSpeak, "REQUEST_TO_SPEAK", GroupVideo},

	{KickMembers, "KICK_MEMBERS", GroupModeration},
	{BanMembers, "BAN_MEMBERS", GroupModeration},
	{ModerateMembers, "MODERATE_MEMBERS", GroupModeration},
	{BypassSlowMode, "BYPASS_SLOW_MODE", GroupModeration},

	{ViewTasks, "VIEW_TASKS", GroupTasks},
	{CreateTasks, "CREATE_TASKS", GroupTasks},
	{ManageTasks, "MANAGE_TASKS", GroupTasks},
	{AssignTasks, "ASSIGN_TASKS", GroupTasks},

	{ViewEvents, "VIEW_EVENTS", GroupCalendar},
	{CreateEvents, "CREATE_EVENTS", GroupCalendar},
	{ManageEvents, "MANAGE_EVENTS", GroupCalendar},
}

// Named maps each allocated single-bit permission to its stable SCREAMING_SNAKE
// wire name. It drives concord-cli output, audit-log metadata and the
// permission-definitions RPC, so the names are part of the public contract:
// rename one and stored audit entries stop matching live ones.
//
// Treat this map as read-only. It is a package-level map (not a function) so
// lookups stay allocation-free on hot authorization paths; mutating it would
// desynchronize it from All and Group.
var Named = make(map[Bits]string, len(catalog))

// groups is the bit → group lookup backing Group, built alongside Named.
var groups = make(map[Bits]string, len(catalog))

// All is the union of every allocated bit. It is computed from the catalog at
// init rather than written out by hand, because a hand-maintained union drifts
// the moment someone adds a permission and forgets to extend it — and a missing
// bit in All means administrators silently lack that permission.
var All Bits

func init() {
	for _, d := range catalog {
		if prev, dup := Named[d.bit]; dup {
			panic(fmt.Sprintf("permissions: bit %d allocated twice (%s and %s)", bitIndex(d.bit), prev, d.name))
		}
		Named[d.bit] = d.name
		groups[d.bit] = d.group
		All |= d.bit
	}
}

// bitIndex returns the zero-based index of a single-bit value, or -1 if b does
// not have exactly one bit set. Used for panic messages and ordered iteration.
func bitIndex(b Bits) int {
	if b == 0 || b&(b-1) != 0 {
		return -1
	}
	i := 0
	for v := uint64(b); v > 1; v >>= 1 {
		i++
	}
	return i
}

// DefaultEveryone is the permission set granted to a new guild's @everyone role:
// the ordinary-participant baseline — read and post in visible channels, join
// and speak in voice, share video, invite friends, and use the task and calendar
// boards read/create-only.
//
// It deliberately excludes every management, moderation and mention-everyone
// bit. This value is mirrored by the @everyone insert in migration
// 028_permissions_backfill.sql (bits 0,1,2,10,11,12,13,14,16,19,22,23,24,30,31,
// 40,41,46); the two must stay identical or existing guilds and new guilds get
// different defaults.
const DefaultEveryone = ViewChannel | CreateInvite | ChangeNickname |
	SendMessages | EmbedLinks | AttachFiles | AddReactions | UseExternalEmoji |
	ReadMessageHistory | CreatePolls |
	Connect | Speak | UseVoiceActivity |
	SendVideo | SendScreenshare |
	ViewTasks | CreateTasks |
	ViewEvents

// Has reports whether b contains *every* bit of p.
//
// This is all-of, not any-of, and that choice is load-bearing. The any-of form
// (b&p != 0) reads identically at the call site but over-grants: a check written
// as Has(ManageChannels|ManageRoles) would pass for a member holding only one of
// them. All-of degrades safely — the worst case of a mistyped multi-bit argument
// is a denial, not an unauthorized action.
//
// Has(0) is true for every b, which is intentional: "requires no permissions".
func (b Bits) Has(p Bits) bool { return b&p == p }

// Add returns b with every bit of p set. Bits values are immutable; this returns
// a new value rather than mutating the receiver.
func (b Bits) Add(p Bits) Bits { return b | p }

// Sub returns b with every bit of p cleared.
func (b Bits) Sub(p Bits) Bits { return b &^ p }

// String renders b as a decimal signed 64-bit integer — the same text form used
// on the wire and in BIGINT columns, so String and Parse round-trip through
// storage. It is not a human-readable list; use Names for that.
func (b Bits) String() string { return strconv.FormatInt(int64(b), 10) }

// Parse decodes the decimal form produced by String.
//
// Negative values are rejected rather than accepted-and-masked: a negative
// permission field means bit 63 got set somewhere upstream, which is a bug worth
// surfacing at the boundary instead of silently reinterpreting. Unrecognized
// (unallocated) bits are preserved, so a node running an older binary does not
// destroy permissions granted by a newer one when it reads and rewrites a value.
func Parse(s string) (Bits, error) {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse permissions %q: %w", s, err)
	}
	if v < 0 {
		return 0, fmt.Errorf("parse permissions %q: negative value (bit 63 is reserved)", s)
	}
	return Bits(v), nil
}

// Names returns the wire names of the bits set in b, ordered by bit index so the
// output is deterministic for audit metadata and test assertions.
//
// Unallocated bits are skipped: they carry no meaning this binary can express,
// and emitting a placeholder would put an unstable string into audit records.
// Names never returns nil — an empty set yields an empty, non-nil slice.
func (b Bits) Names() []string {
	out := make([]string, 0, len(catalog))
	for _, d := range catalog {
		if b&d.bit != 0 {
			out = append(out, d.name)
		}
	}
	return out
}

// Group returns the catalog group of a single-bit permission ("general", "text",
// "voice", "video", "moderation", "tasks", "calendar"), or "" if b is not a
// single allocated bit. Groups exist to section the permission editor; they have
// no effect on resolution.
func Group(b Bits) string { return groups[b] }

// Missing returns the bits of want that have does not hold — that is, exactly
// what a denied request was short of. Callers use it to build actionable error
// messages ("missing MANAGE_MESSAGES") instead of a bare permission-denied, and
// to record the shortfall in audit metadata.
//
// Missing is the natural companion to Has: Missing(have, want) == 0 is
// equivalent to have.Has(want).
func Missing(have, want Bits) Bits { return want &^ have }
