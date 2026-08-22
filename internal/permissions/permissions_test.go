package permissions

import (
	"math/bits"
	"testing"
)

// allocated is an independent, hand-written enumeration of every permission the
// package is supposed to define, with the bit index from migration
// 028_permissions_backfill.sql. It is written out longhand on purpose: comparing
// the catalog against itself would prove nothing, so this list is the second
// opinion that catches a mistyped shift or a duplicated bit.
var allocated = []struct {
	bit   Bits
	index int
	name  string
	group string
}{
	{ViewChannel, 0, "VIEW_CHANNEL", GroupGeneral},
	{CreateInvite, 1, "CREATE_INVITE", GroupGeneral},
	{ChangeNickname, 2, "CHANGE_NICKNAME", GroupGeneral},
	{ManageNicknames, 3, "MANAGE_NICKNAMES", GroupGeneral},
	{ManageChannels, 4, "MANAGE_CHANNELS", GroupGeneral},
	{ManageGuild, 5, "MANAGE_GUILD", GroupGeneral},
	{ManageRoles, 6, "MANAGE_ROLES", GroupGeneral},
	{ViewAuditLog, 7, "VIEW_AUDIT_LOG", GroupGeneral},
	{ManageExpressions, 8, "MANAGE_EXPRESSIONS", GroupGeneral},
	{Administrator, 9, "ADMINISTRATOR", GroupGeneral},

	{SendMessages, 10, "SEND_MESSAGES", GroupText},
	{EmbedLinks, 11, "EMBED_LINKS", GroupText},
	{AttachFiles, 12, "ATTACH_FILES", GroupText},
	{AddReactions, 13, "ADD_REACTIONS", GroupText},
	{UseExternalEmoji, 14, "USE_EXTERNAL_EMOJI", GroupText},
	{MentionEveryone, 15, "MENTION_EVERYONE", GroupText},
	{ReadMessageHistory, 16, "READ_MESSAGE_HISTORY", GroupText},
	{ManageMessages, 17, "MANAGE_MESSAGES", GroupText},
	{PinMessages, 18, "PIN_MESSAGES", GroupText},
	{CreatePolls, 19, "CREATE_POLLS", GroupText},

	{Connect, 22, "CONNECT", GroupVoice},
	{Speak, 23, "SPEAK", GroupVoice},
	{UseVoiceActivity, 24, "USE_VOICE_ACTIVITY", GroupVoice},
	{PrioritySpeaker, 25, "PRIORITY_SPEAKER", GroupVoice},
	{MuteMembers, 26, "MUTE_MEMBERS", GroupVoice},
	{DeafenMembers, 27, "DEAFEN_MEMBERS", GroupVoice},
	{MoveMembers, 28, "MOVE_MEMBERS", GroupVoice},
	{ManageVoiceServer, 29, "MANAGE_VOICE_SERVER", GroupVoice},

	{SendVideo, 30, "SEND_VIDEO", GroupVideo},
	{SendScreenshare, 31, "SEND_SCREENSHARE", GroupVideo},
	{RequestToSpeak, 32, "REQUEST_TO_SPEAK", GroupVideo},

	{KickMembers, 34, "KICK_MEMBERS", GroupModeration},
	{BanMembers, 35, "BAN_MEMBERS", GroupModeration},
	{ModerateMembers, 36, "MODERATE_MEMBERS", GroupModeration},
	{BypassSlowMode, 37, "BYPASS_SLOW_MODE", GroupModeration},

	{ViewTasks, 40, "VIEW_TASKS", GroupTasks},
	{CreateTasks, 41, "CREATE_TASKS", GroupTasks},
	{ManageTasks, 42, "MANAGE_TASKS", GroupTasks},
	{AssignTasks, 43, "ASSIGN_TASKS", GroupTasks},

	{ViewEvents, 46, "VIEW_EVENTS", GroupCalendar},
	{CreateEvents, 47, "CREATE_EVENTS", GroupCalendar},
	{ManageEvents, 48, "MANAGE_EVENTS", GroupCalendar},
}

// TestBitIndexesMatchMigration pins every constant to the bit number used by
// migration 028. A shift changed here without changing the migration silently
// re-labels every permission already stored in the database.
func TestBitIndexesMatchMigration(t *testing.T) {
	for _, a := range allocated {
		if got := Bits(1) << a.index; got != a.bit {
			t.Errorf("%s = %d, want 1<<%d = %d", a.name, a.bit, a.index, got)
		}
		if bits.OnesCount64(uint64(a.bit)) != 1 {
			t.Errorf("%s is not a single bit: %d", a.name, a.bit)
		}
	}
}

// TestNoBitAtOrAboveSignBit guards the reserved sign bit. A permission at bit 63
// makes the stored BIGINT negative, breaking `permissions > 0` filters.
func TestNoBitAtOrAboveSignBit(t *testing.T) {
	for _, a := range allocated {
		if a.index >= 63 {
			t.Errorf("%s allocated at bit %d; bit 63 is permanently reserved", a.name, a.index)
		}
	}
	if All < 0 {
		t.Errorf("All is negative (%d): the sign bit is set", All)
	}
	if All&(Bits(-1)<<63) != 0 {
		t.Error("All has bit 63 set")
	}
}

// TestNamedCoversExactlyAllocatedBits checks the catalog in both directions:
// every declared permission has a name, and no name exists for a bit that is not
// declared.
func TestNamedCoversExactlyAllocatedBits(t *testing.T) {
	if len(Named) != len(allocated) {
		t.Errorf("Named has %d entries, want %d", len(Named), len(allocated))
	}
	for _, a := range allocated {
		got, ok := Named[a.bit]
		if !ok {
			t.Errorf("Named is missing %s (bit %d)", a.name, a.index)
			continue
		}
		if got != a.name {
			t.Errorf("Named[%s] = %q, want %q", a.name, got, a.name)
		}
	}

	want := make(map[Bits]bool, len(allocated))
	for _, a := range allocated {
		want[a.bit] = true
	}
	for b, n := range Named {
		if !want[b] {
			t.Errorf("Named contains unallocated bit %d (%q)", b, n)
		}
	}
}

// TestNamesAreUnique catches a copy-paste in the catalog that would make two
// permissions indistinguishable in audit metadata and CLI output.
func TestNamesAreUnique(t *testing.T) {
	seen := make(map[string]Bits, len(Named))
	for b, n := range Named {
		if prev, dup := seen[n]; dup {
			t.Errorf("name %q used by bits %d and %d", n, prev, b)
		}
		seen[n] = b
	}
}

// TestAllIsUnionOfNamed proves All was derived from the catalog rather than
// maintained by hand — a stale All means administrators silently lack a bit.
func TestAllIsUnionOfNamed(t *testing.T) {
	var want Bits
	for b := range Named {
		want |= b
	}
	if All != want {
		t.Errorf("All = %d, want %d (missing: %v, extra: %v)",
			All, want, Missing(All, want).Names(), Missing(want, All).Names())
	}
	if bits.OnesCount64(uint64(All)) != len(allocated) {
		t.Errorf("All has %d bits set, want %d", bits.OnesCount64(uint64(All)), len(allocated))
	}
}

func TestGroupOfEveryBit(t *testing.T) {
	for _, a := range allocated {
		if got := Group(a.bit); got != a.group {
			t.Errorf("Group(%s) = %q, want %q", a.name, got, a.group)
		}
	}
	// Unallocated and multi-bit values have no group.
	for _, b := range []Bits{0, 1 << 20, 1 << 21, 1 << 33, 1 << 62, ViewChannel | SendMessages} {
		if got := Group(b); got != "" {
			t.Errorf("Group(%d) = %q, want empty", b, got)
		}
	}
}

// TestDefaultEveryoneMatchesMigration pins the @everyone default to the exact
// bit list inserted by migration 028, so new guilds and migrated guilds cannot
// end up with different baselines.
func TestDefaultEveryoneMatchesMigration(t *testing.T) {
	migration028 := []int{0, 1, 2, 10, 11, 12, 13, 14, 16, 19, 22, 23, 24, 30, 31, 40, 41, 46}
	var want Bits
	for _, i := range migration028 {
		want |= Bits(1) << i
	}
	if DefaultEveryone != want {
		t.Errorf("DefaultEveryone = %d %v, want %d %v",
			DefaultEveryone, DefaultEveryone.Names(), want, want.Names())
	}
	if DefaultEveryone&^All != 0 {
		t.Errorf("DefaultEveryone contains unallocated bits: %d", DefaultEveryone&^All)
	}
	if !DefaultEveryone.Has(ViewChannel) {
		t.Error("DefaultEveryone must grant ViewChannel or members see nothing")
	}
	// The baseline must not hand out authority.
	for _, p := range []Bits{Administrator, ManageGuild, ManageRoles, ManageChannels,
		KickMembers, BanMembers, ModerateMembers, MentionEveryone, ManageMessages} {
		if DefaultEveryone&p != 0 {
			t.Errorf("DefaultEveryone must not include %s", Named[p])
		}
	}
}

// TestHasIsAllOf is the important one: Has must require every requested bit.
// The any-of form (b&p != 0) would over-grant on a multi-bit argument.
func TestHasIsAllOf(t *testing.T) {
	tests := []struct {
		name string
		have Bits
		want Bits
		ok   bool
	}{
		{"single bit held", SendMessages, SendMessages, true},
		{"single bit absent", SendMessages, ManageGuild, false},
		{"all of two held", SendMessages | ManageGuild, SendMessages | ManageGuild, true},
		{"only one of two held is NOT enough", ManageChannels, ManageChannels | ManageRoles, false},
		{"only the other of two held", ManageRoles, ManageChannels | ManageRoles, false},
		{"empty requirement always satisfied", 0, 0, true},
		{"empty requirement satisfied by empty set", 0, 0, true},
		{"nothing held, something wanted", 0, ViewChannel, false},
		{"All satisfies everything", All, All, true},
		{"All satisfies a subset", All, DefaultEveryone, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.have.Has(tt.want); got != tt.ok {
				t.Errorf("Bits(%d).Has(%d) = %v, want %v", tt.have, tt.want, got, tt.ok)
			}
			// Missing is the exact complement of Has.
			if gotMissing := Missing(tt.have, tt.want) == 0; gotMissing != tt.ok {
				t.Errorf("Missing(%d, %d) == 0 is %v, want %v", tt.have, tt.want, gotMissing, tt.ok)
			}
		})
	}
}

func TestAddSub(t *testing.T) {
	p := DefaultEveryone
	p = p.Add(ManageMessages | PinMessages)
	if !p.Has(ManageMessages | PinMessages) {
		t.Error("Add did not set both bits")
	}
	if !p.Has(DefaultEveryone) {
		t.Error("Add dropped pre-existing bits")
	}
	p = p.Sub(ManageMessages)
	if p.Has(ManageMessages) {
		t.Error("Sub did not clear the bit")
	}
	if !p.Has(PinMessages) {
		t.Error("Sub cleared a bit it was not given")
	}
	// Sub of an absent bit is a no-op.
	if got := DefaultEveryone.Sub(Administrator); got != DefaultEveryone {
		t.Errorf("Sub of an unheld bit changed the value: %d", got)
	}
	// Add is idempotent.
	if got := DefaultEveryone.Add(ViewChannel); got != DefaultEveryone {
		t.Errorf("Add of a held bit changed the value: %d", got)
	}
}

func TestMissingReturnsOnlyTheShortfall(t *testing.T) {
	have := ViewChannel | SendMessages
	want := ViewChannel | SendMessages | AttachFiles | EmbedLinks
	got := Missing(have, want)
	if got != AttachFiles|EmbedLinks {
		t.Errorf("Missing = %v, want [ATTACH_FILES EMBED_LINKS]", got.Names())
	}
	// Bits held but not wanted never appear.
	if Missing(All, ViewChannel) != 0 {
		t.Error("Missing reported a shortfall against a full permission set")
	}
	if Missing(0, 0) != 0 {
		t.Error("Missing(0, 0) should be 0")
	}
}

func TestStringParseRoundTrip(t *testing.T) {
	for _, b := range []Bits{0, All, DefaultEveryone, ViewChannel, ManageEvents,
		Bits(1) << 62, All &^ Administrator} {
		got, err := Parse(b.String())
		if err != nil {
			t.Errorf("Parse(%q): %v", b.String(), err)
			continue
		}
		if got != b {
			t.Errorf("round trip of %d gave %d", b, got)
		}
	}
	// String is the decimal form used by BIGINT columns and the wire, not a
	// name list.
	if got := (ViewChannel | SendMessages).String(); got != "1025" {
		t.Errorf("String() = %q, want %q", got, "1025")
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	bad := []string{
		"", "abc", "1.5", "0x10", " 12", "12 ", "+", "-",
		"-1",                   // negative: bit 63 leaked in somewhere upstream
		"-9223372036854775808", // int64 min
		"9223372036854775808",  // int64 max + 1
		"18446744073709551615", // uint64 max
	}
	for _, s := range bad {
		if got, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) = %d, want error", s, got)
		}
	}
}

// TestParsePreservesUnknownBits: a node running an older binary must not destroy
// permissions granted by a newer one when it reads and rewrites a value.
func TestParsePreservesUnknownBits(t *testing.T) {
	future := All | Bits(1)<<62
	got, err := Parse(future.String())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got != future {
		t.Errorf("Parse dropped unknown bits: got %d, want %d", got, future)
	}
}

func TestNames(t *testing.T) {
	// Ordered by bit index, deterministic.
	got := (ManageGuild | ViewChannel | SendVideo | AddReactions).Names()
	want := []string{"VIEW_CHANNEL", "MANAGE_GUILD", "ADD_REACTIONS", "SEND_VIDEO"}
	if len(got) != len(want) {
		t.Fatalf("Names = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Names = %v, want %v", got, want)
		}
	}

	if n := Bits(0).Names(); n == nil || len(n) != 0 {
		t.Errorf("Bits(0).Names() = %v, want empty non-nil", n)
	}
	if n := All.Names(); len(n) != len(allocated) {
		t.Errorf("All.Names() has %d entries, want %d", len(n), len(allocated))
	}
	// Unallocated bits are skipped rather than rendered as a placeholder.
	if n := (ViewChannel | Bits(1)<<62).Names(); len(n) != 1 || n[0] != "VIEW_CHANNEL" {
		t.Errorf("Names of an unknown bit = %v, want [VIEW_CHANNEL]", n)
	}
}

func TestBitIndex(t *testing.T) {
	for _, a := range allocated {
		if got := bitIndex(a.bit); got != a.index {
			t.Errorf("bitIndex(%s) = %d, want %d", a.name, got, a.index)
		}
	}
	for _, b := range []Bits{0, ViewChannel | SendMessages, All} {
		if got := bitIndex(b); got != -1 {
			t.Errorf("bitIndex(%d) = %d, want -1", b, got)
		}
	}
}
