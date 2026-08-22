package permissions

import (
	"math"
	"testing"

	"github.com/google/uuid"
)

// Fixed ids so failures are readable and reproducible; uuid.New() would make a
// failing case impossible to re-run.
var (
	ownerID     = uuid.MustParse("00000000-0000-0000-0000-0000000000a1")
	memberID    = uuid.MustParse("00000000-0000-0000-0000-0000000000b2")
	strangerID  = uuid.MustParse("00000000-0000-0000-0000-0000000000c3")
	everyoneRID = uuid.MustParse("00000000-0000-0000-0000-0000000000e0")
	modRID      = uuid.MustParse("00000000-0000-0000-0000-0000000000e1")
	adminRID    = uuid.MustParse("00000000-0000-0000-0000-0000000000e2")
	botRID      = uuid.MustParse("00000000-0000-0000-0000-0000000000e3")
)

func roleOW(id uuid.UUID) OverwriteKey   { return OverwriteKey{TargetID: id, TargetType: TargetRole} }
func memberOW(id uuid.UUID) OverwriteKey { return OverwriteKey{TargetID: id, TargetType: TargetMember} }

// member builds a Snapshot for an ordinary member of a guild owned by ownerID.
func member(everyone Bits, roles []uuid.UUID, perms []Bits) Snapshot {
	return Snapshot{
		GuildOwnerID: ownerID,
		UserID:       memberID,
		IsMember:     true,
		EveryoneRole: everyoneRID,
		Everyone:     everyone,
		RoleIDs:      roles,
		RolePerms:    perms,
	}
}

func TestBase(t *testing.T) {
	tests := []struct {
		name string
		snap Snapshot
		want Bits
	}{
		{
			name: "owner gets everything regardless of roles",
			snap: Snapshot{GuildOwnerID: ownerID, UserID: ownerID, IsMember: true, EveryoneRole: everyoneRID},
			want: All,
		},
		{
			name: "non-member gets nothing even with roles",
			snap: Snapshot{
				GuildOwnerID: ownerID, UserID: strangerID, IsMember: false,
				EveryoneRole: everyoneRID, Everyone: DefaultEveryone,
				RoleIDs: []uuid.UUID{adminRID}, RolePerms: []Bits{Administrator},
			},
			want: 0,
		},
		{
			name: "plain member gets @everyone",
			snap: member(DefaultEveryone, nil, nil),
			want: DefaultEveryone,
		},
		{
			name: "roles union with @everyone",
			snap: member(DefaultEveryone, []uuid.UUID{modRID, botRID},
				[]Bits{ManageMessages | PinMessages, KickMembers}),
			want: DefaultEveryone | ManageMessages | PinMessages | KickMembers,
		},
		{
			name: "Administrator expands to All",
			snap: member(0, []uuid.UUID{adminRID}, []Bits{Administrator}),
			want: All,
		},
		{
			name: "member with no permissions at all",
			snap: member(0, nil, nil),
			want: 0,
		},
		{
			name: "@everyone in RoleIDs is ignored, not double counted",
			snap: member(DefaultEveryone, []uuid.UUID{everyoneRID}, []Bits{Administrator}),
			want: DefaultEveryone,
		},
		{
			name: "short RolePerms contributes nothing for the trailing role",
			snap: member(ViewChannel, []uuid.UUID{modRID, botRID}, []Bits{ManageMessages}),
			want: ViewChannel | ManageMessages,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Base(tt.snap); got != tt.want {
				t.Errorf("Base = %d %v, want %d %v", got, got.Names(), tt.want, tt.want.Names())
			}
		})
	}
}

// TestOwnerAndAdminIgnoreOverwrites: the short-circuit happens before the
// overwrite layers so nobody with real authority can be locked out of a channel
// (which would leave the misconfiguration unfixable from inside the app).
func TestOwnerAndAdminIgnoreOverwrites(t *testing.T) {
	denyAll := map[OverwriteKey]Overwrite{
		roleOW(everyoneRID): {Deny: All},
		roleOW(adminRID):    {Deny: All},
		memberOW(ownerID):   {Deny: All},
		memberOW(memberID):  {Deny: All},
	}

	owner := Snapshot{
		GuildOwnerID: ownerID, UserID: ownerID, IsMember: true,
		EveryoneRole: everyoneRID, Everyone: DefaultEveryone, Overwrites: denyAll,
	}
	if got := InChannel(owner); got != All {
		t.Errorf("owner denied in channel: got %d, want All (%d)", got, All)
	}

	admin := member(DefaultEveryone, []uuid.UUID{adminRID}, []Bits{Administrator})
	admin.Overwrites = denyAll
	if got := InChannel(admin); got != All {
		t.Errorf("administrator denied in channel: got %d, want All (%d)", got, All)
	}

	// The same overwrite set must still bite an ordinary member, otherwise the
	// assertions above prove nothing.
	plain := member(DefaultEveryone, nil, nil)
	plain.Overwrites = denyAll
	if got := InChannel(plain); got != 0 {
		t.Errorf("ordinary member should have been denied everything, got %v", got.Names())
	}
}

// TestNonMemberIgnoresAllowOverwrite: leaving the guild revokes access even if a
// member-specific ALLOW row for that channel still exists.
func TestNonMemberIgnoresAllowOverwrite(t *testing.T) {
	s := Snapshot{
		GuildOwnerID: ownerID, UserID: strangerID, IsMember: false,
		EveryoneRole: everyoneRID, Everyone: DefaultEveryone,
		Overwrites: map[OverwriteKey]Overwrite{
			memberOW(strangerID): {Allow: All},
		},
	}
	if got := InChannel(s); got != 0 {
		t.Errorf("non-member resolved to %v, want 0", got.Names())
	}
}

// TestZeroBasePermissionsStillReceiveAllowOverwrite is the short-circuit trap.
// A resolver that returned early on `p == 0` would deny this member, breaking
// the core use case of a private channel that grants access to one person.
func TestZeroBasePermissionsStillReceiveAllowOverwrite(t *testing.T) {
	s := member(0, []uuid.UUID{botRID}, []Bits{0})
	s.Overwrites = map[OverwriteKey]Overwrite{
		memberOW(memberID): {Allow: ViewChannel | SendMessages | ReadMessageHistory},
	}
	want := ViewChannel | SendMessages | ReadMessageHistory

	if got := Base(s); got != 0 {
		t.Errorf("Base = %v, want 0 (overwrites must not affect guild-wide perms)", got.Names())
	}
	if got := InChannel(s); got != want {
		t.Errorf("InChannel = %v, want %v", got.Names(), want.Names())
	}
}

// TestFullBasePermissionsAreStillOverwritable is the mirror trap: a member who
// happens to hold every bit is not an administrator and must remain subject to
// channel denials. A short-circuit on `p == All` would wrongly exempt them.
func TestFullBasePermissionsAreStillOverwritable(t *testing.T) {
	everything := All &^ Administrator
	s := member(everything, []uuid.UUID{modRID}, []Bits{everything})
	s.Overwrites = map[OverwriteKey]Overwrite{
		roleOW(everyoneRID): {Deny: SendMessages},
	}
	got := InChannel(s)
	if got.Has(SendMessages) {
		t.Error("a non-administrator holding every bit escaped a channel deny")
	}
	if !got.Has(ManageGuild) {
		t.Error("the deny leaked into unrelated bits")
	}
}

func TestInChannelLayering(t *testing.T) {
	base := DefaultEveryone

	tests := []struct {
		name       string
		roles      []uuid.UUID
		rolePerms  []Bits
		overwrites map[OverwriteKey]Overwrite
		want       Bits
	}{
		{
			name: "no overwrites leaves base untouched",
			want: base,
		},
		{
			name: "@everyone deny removes a bit",
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(everyoneRID): {Deny: SendMessages},
			},
			want: base &^ SendMessages,
		},
		{
			name: "@everyone allow adds a bit not held guild-wide",
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(everyoneRID): {Allow: MentionEveryone},
			},
			want: base | MentionEveryone,
		},
		{
			name:      "role allow re-grants what @everyone denied",
			roles:     []uuid.UUID{modRID},
			rolePerms: []Bits{0},
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(everyoneRID): {Deny: SendMessages},
				roleOW(modRID):      {Allow: SendMessages},
			},
			want: base,
		},
		{
			name:      "role deny beats the @everyone allow of the same bit",
			roles:     []uuid.UUID{modRID},
			rolePerms: []Bits{0},
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(everyoneRID): {Allow: MentionEveryone},
				roleOW(modRID):      {Deny: MentionEveryone},
			},
			want: base,
		},
		{
			// The extra PrioritySpeaker allow makes the expected value differ
			// from base, so an implementation that ignored overwrites entirely
			// cannot pass this case by accident.
			name:      "within the role layer, allow beats deny",
			roles:     []uuid.UUID{modRID, botRID},
			rolePerms: []Bits{0, 0},
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(modRID): {Deny: MentionEveryone},
				roleOW(botRID): {Allow: MentionEveryone | PrioritySpeaker},
			},
			want: base | MentionEveryone | PrioritySpeaker,
		},
		{
			name:      "member overwrite beats a role deny",
			roles:     []uuid.UUID{modRID},
			rolePerms: []Bits{0},
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(modRID):     {Deny: SendMessages},
				memberOW(memberID): {Allow: SendMessages | MentionEveryone},
			},
			want: base | MentionEveryone,
		},
		{
			name:      "member overwrite beats a role allow",
			roles:     []uuid.UUID{modRID},
			rolePerms: []Bits{0},
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(modRID):     {Allow: MentionEveryone | PrioritySpeaker},
				memberOW(memberID): {Deny: MentionEveryone},
			},
			want: base | PrioritySpeaker,
		},
		{
			name: "an overwrite targeting another member is ignored",
			overwrites: map[OverwriteKey]Overwrite{
				memberOW(strangerID): {Deny: All},
			},
			want: base,
		},
		{
			name:      "an overwrite for a role the member lacks is ignored",
			roles:     []uuid.UUID{modRID},
			rolePerms: []Bits{0},
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(botRID): {Deny: SendMessages},
			},
			want: base,
		},
		{
			name: "a role-typed overwrite does not match a member id",
			overwrites: map[OverwriteKey]Overwrite{
				roleOW(memberID): {Deny: All},
			},
			want: base,
		},
		{
			name: "a member-typed overwrite does not match a role id",
			overwrites: map[OverwriteKey]Overwrite{
				memberOW(everyoneRID): {Deny: All},
			},
			want: base,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := member(base, tt.roles, tt.rolePerms)
			s.Overwrites = tt.overwrites
			if got := InChannel(s); got != tt.want {
				t.Errorf("InChannel = %v\nwant %v\n(unexpected: %v, missing: %v)",
					got.Names(), tt.want.Names(),
					Missing(tt.want, got).Names(), Missing(got, tt.want).Names())
			}
		})
	}
}

// TestRoleOverwriteOrderIndependence: role overwrites must union all denies and
// all allows before applying either, so the order roles come back from the
// database cannot change an authorization decision.
func TestRoleOverwriteOrderIndependence(t *testing.T) {
	ows := map[OverwriteKey]Overwrite{
		roleOW(modRID):   {Deny: SendMessages | AttachFiles},
		roleOW(botRID):   {Allow: SendMessages, Deny: EmbedLinks},
		roleOW(adminRID): {Allow: AttachFiles | MentionEveryone},
	}
	orders := [][]uuid.UUID{
		{modRID, botRID, adminRID},
		{adminRID, botRID, modRID},
		{botRID, adminRID, modRID},
		{modRID, adminRID, botRID},
		{adminRID, modRID, botRID},
		{botRID, modRID, adminRID},
		// @everyone mixed in must also make no difference.
		{everyoneRID, botRID, modRID, adminRID},
		{modRID, everyoneRID, adminRID, botRID},
	}

	var first Bits
	for i, order := range orders {
		perms := make([]Bits, len(order))
		s := member(DefaultEveryone, order, perms)
		s.Overwrites = ows
		got := InChannel(s)
		if i == 0 {
			first = got
			continue
		}
		if got != first {
			t.Fatalf("order %v resolved to %v, but %v resolved to %v",
				order, got.Names(), orders[0], first.Names())
		}
	}

	// Pin the actual value too, so "consistent" cannot mean "consistently wrong".
	want := DefaultEveryone&^EmbedLinks | MentionEveryone
	if first != want {
		t.Errorf("InChannel = %v, want %v", first.Names(), want.Names())
	}
}

// TestEveryoneRoleInRoleIDsChangesNothing: @everyone is implied by membership,
// so a caller that also lists it must get the same answer.
func TestEveryoneRoleInRoleIDsChangesNothing(t *testing.T) {
	ows := map[OverwriteKey]Overwrite{
		roleOW(everyoneRID): {Deny: SendMessages},
		roleOW(modRID):      {Allow: ManageMessages},
	}

	without := member(DefaultEveryone, []uuid.UUID{modRID}, []Bits{PinMessages})
	without.Overwrites = ows

	// The @everyone entry carries Administrator here to prove it is skipped
	// rather than unioned in.
	with := member(DefaultEveryone,
		[]uuid.UUID{everyoneRID, modRID}, []Bits{Administrator, PinMessages})
	with.Overwrites = ows

	if a, b := Base(without), Base(with); a != b {
		t.Errorf("Base differed: %v vs %v", a.Names(), b.Names())
	}
	if a, b := InChannel(without), InChannel(with); a != b {
		t.Errorf("InChannel differed: %v vs %v", a.Names(), b.Names())
	}
}

// TestLosingViewChannelClearsChannelScopedBits: a member who cannot open a
// channel must not be reported as able to act in it, but guild-wide authority is
// unaffected.
func TestLosingViewChannelClearsChannelScopedBits(t *testing.T) {
	guildWide := ManageGuild | ManageRoles | KickMembers | BanMembers |
		ViewAuditLog | ManageChannels | CreateInvite | ChangeNickname |
		BypassSlowMode | ViewTasks | CreateTasks | ViewEvents | ManageVoiceServer
	base := DefaultEveryone | guildWide | ManageMessages | MentionEveryone

	s := member(base, nil, nil)
	s.Overwrites = map[OverwriteKey]Overwrite{
		roleOW(everyoneRID): {Deny: ViewChannel},
	}
	got := InChannel(s)

	if got.Has(ViewChannel) {
		t.Fatal("ViewChannel should have been denied")
	}
	for _, p := range []Bits{SendMessages, EmbedLinks, AttachFiles, AddReactions,
		UseExternalEmoji, MentionEveryone, ReadMessageHistory, ManageMessages,
		PinMessages, CreatePolls, Connect, Speak, UseVoiceActivity,
		SendVideo, SendScreenshare} {
		if got&p != 0 {
			t.Errorf("channel-scoped %s survived the loss of ViewChannel", Named[p])
		}
	}
	if !got.Has(guildWide) {
		t.Errorf("guild-scoped bits were stripped: missing %v", Missing(got, guildWide).Names())
	}
	if got != guildWide {
		t.Errorf("InChannel = %v, want exactly the guild-scoped set %v",
			got.Names(), guildWide.Names())
	}
}

// TestViewChannelClearingSurvivesAnAllowOfChannelBits: a member granted
// SendMessages by an overwrite but never granted ViewChannel still ends with
// nothing channel-scoped — the visibility gate is applied last.
func TestViewChannelClearingSurvivesAnAllowOfChannelBits(t *testing.T) {
	s := member(0, nil, nil)
	s.Overwrites = map[OverwriteKey]Overwrite{
		memberOW(memberID): {Allow: SendMessages | Speak},
	}
	if got := InChannel(s); got != 0 {
		t.Errorf("InChannel = %v, want 0: allowed channel bits without VIEW_CHANNEL", got.Names())
	}
}

// TestChannelScopedIsASubsetOfAll guards against a bit being removed from the
// catalog while channelScoped keeps referencing it.
func TestChannelScopedIsASubsetOfAll(t *testing.T) {
	if channelScoped&^All != 0 {
		t.Errorf("channelScoped references unallocated bits: %d", channelScoped&^All)
	}
	if channelScoped&ViewChannel != 0 {
		t.Error("ViewChannel must not be in channelScoped: it is the gate, not the gated")
	}
	// Guild-wide authority must never be in the channel-scoped mask.
	for _, p := range []Bits{Administrator, ManageGuild, ManageRoles, ManageChannels,
		KickMembers, BanMembers, ModerateMembers, ViewAuditLog, CreateInvite} {
		if channelScoped&p != 0 {
			t.Errorf("%s is guild-scoped and must not be cleared with ViewChannel", Named[p])
		}
	}
}

func TestTopPosition(t *testing.T) {
	tests := []struct {
		name      string
		positions []int32
		isOwner   bool
		want      int32
	}{
		{"no roles", nil, false, 0},
		{"empty slice", []int32{}, false, 0},
		{"single role", []int32{3}, false, 3},
		{"max of several", []int32{1, 7, 4}, false, 7},
		{"max is first", []int32{9, 2, 5}, false, 9},
		{"only @everyone", []int32{0}, false, 0},
		{"owner with no roles outranks everything", nil, true, math.MaxInt32},
		{"owner outranks the top role", []int32{math.MaxInt32 - 1}, true, math.MaxInt32},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TopPosition(tt.positions, tt.isOwner); got != tt.want {
				t.Errorf("TopPosition(%v, %v) = %d, want %d", tt.positions, tt.isOwner, got, tt.want)
			}
		})
	}

	// The owner must strictly outrank an administrator sitting at the top of the
	// hierarchy, or an admin could edit the owner's roles.
	if TopPosition([]int32{math.MaxInt32}, true) <= TopPosition([]int32{math.MaxInt32 - 1}, false) {
		t.Error("owner does not outrank the highest non-owner role")
	}
}

// TestResolverDoesNotMutateSnapshot: callers cache Snapshots, so resolution must
// be free of side effects on the inputs.
func TestResolverDoesNotMutateSnapshot(t *testing.T) {
	roles := []uuid.UUID{modRID, botRID}
	perms := []Bits{ManageMessages, PinMessages}
	s := member(DefaultEveryone, roles, perms)
	s.Overwrites = map[OverwriteKey]Overwrite{
		roleOW(modRID):     {Deny: SendMessages},
		memberOW(memberID): {Allow: MentionEveryone},
	}
	owCount := len(s.Overwrites)

	before := Base(s)
	_ = InChannel(s)

	if got := Base(s); got != before {
		t.Errorf("Base changed after InChannel: %v then %v", before.Names(), got.Names())
	}
	if s.Everyone != DefaultEveryone {
		t.Error("Snapshot.Everyone was mutated")
	}
	if perms[0] != ManageMessages || perms[1] != PinMessages {
		t.Error("RolePerms was mutated")
	}
	if len(s.Overwrites) != owCount {
		t.Error("Overwrites map was mutated")
	}
}
