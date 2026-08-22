package permissions

import (
	"math"

	"github.com/google/uuid"
)

// Channel-overwrite target types. These match the CHECK constraint on
// channel_overwrites.target_type in migration 027_permissions_v2.sql; use the
// constants rather than string literals so a typo is a compile error instead of
// an overwrite that silently never matches.
const (
	TargetRole   = "role"
	TargetMember = "member"
)

// channelScoped is the set of permissions that only mean something inside a
// channel the member can actually see. When resolution ends without
// ViewChannel, every one of these is cleared: a member who cannot open a channel
// must not be reported as able to speak or post in it, or callers that check a
// single bit (say SendMessages) would authorize an action in a hidden channel.
//
// Guild-scoped bits (ManageGuild, KickMembers, ViewAuditLog, …) are deliberately
// absent — they are not about this channel and losing sight of one channel must
// not strip them.
const channelScoped = SendMessages | EmbedLinks | AttachFiles | AddReactions |
	UseExternalEmoji | MentionEveryone | ReadMessageHistory | ManageMessages |
	PinMessages | CreatePolls |
	Connect | Speak | UseVoiceActivity | PrioritySpeaker |
	SendVideo | SendScreenshare | RequestToSpeak

// OverwriteKey identifies the subject of a channel overwrite: either a role or
// an individual member. TargetType is TargetRole or TargetMember.
type OverwriteKey struct {
	TargetID   uuid.UUID
	TargetType string
}

// Overwrite is a per-channel adjustment to a subject's permissions. Allow and
// Deny are disjoint — the database enforces `allow & deny = 0` — so the resolver
// never has to define what an overlapping bit would mean.
type Overwrite struct {
	Allow Bits
	Deny  Bits
}

// Snapshot is everything the resolver needs about one (user, guild[, channel])
// triple, loaded by the caller in advance. The resolver performs no I/O, so all
// data must be present and consistent; a Snapshot assembled from several
// non-atomic reads resolves whatever it was given.
type Snapshot struct {
	// GuildOwnerID is the guild owner. The owner always resolves to All.
	GuildOwnerID uuid.UUID
	// UserID is the subject being resolved.
	UserID uuid.UUID
	// IsMember reports whether UserID is currently in the guild. Non-members
	// resolve to 0 regardless of any role or overwrite rows that may linger.
	IsMember bool
	// EveryoneRole is the guild's @everyone role id. Its permissions arrive in
	// Everyone, not RolePerms, and the resolver skips it if it also appears in
	// RoleIDs.
	EveryoneRole uuid.UUID
	// Everyone is the @everyone role's permission bits — the guild-wide floor
	// for every member.
	Everyone Bits
	// RoleIDs are the roles held by the member. Order is irrelevant to the
	// result (see InChannel).
	RoleIDs []uuid.UUID
	// RolePerms are the permission bits of RoleIDs, positionally aligned. A
	// short RolePerms contributes no bits for the trailing roles, but those
	// roles still take part in overwrite resolution.
	RolePerms []Bits
	// Overwrites are the channel's overwrites keyed by subject. Nil for
	// guild-level resolution; Base ignores it entirely.
	Overwrites map[OverwriteKey]Overwrite
}

// guildBase computes the guild-wide permissions and reports whether resolution
// is *final* — i.e. whether the subject's authority is settled by identity
// (owner), status (non-member) or the Administrator bit and must not be adjusted
// by channel overwrites.
//
// Base and InChannel share this one implementation on purpose. Two copies of the
// owner / union / Administrator prologue would eventually disagree, and a
// disagreement between "what can this member do in the guild" and "what can this
// member do here" is an authorization bug that only shows up for the one member
// who hits the divergent branch.
//
// The second return value is the *reason*, never the value. Deciding "final" by
// inspecting the result — `p == All` or `p == 0` — is wrong in both directions:
//   - `p == All` also fires for an ordinary member who happens to have been
//     granted every bit, wrongly making them immune to channel denials.
//   - `p == 0` would skip the overwrite layers for a member with no guild-wide
//     permissions, but a channel overwrite may ALLOW bits the member lacks
//     guild-wide — that is the entire point of a private channel that grants
//     access to a specific person. Such a member must fall through.
func guildBase(s Snapshot) (perms Bits, final bool) {
	// Owner first, and before overwrites: the owner cannot be locked out of
	// their own guild by an overwrite. uuid.Nil is excluded so an unpopulated
	// Snapshot (zero owner, zero user) does not accidentally resolve to owner.
	if s.GuildOwnerID != uuid.Nil && s.UserID == s.GuildOwnerID {
		return All, true
	}
	if !s.IsMember {
		return 0, true
	}

	p := s.Everyone
	for i, id := range s.RoleIDs {
		// @everyone is implied by membership and already folded in via
		// s.Everyone. Skipping it here (and in InChannel) keeps a caller that
		// includes it in RoleIDs from double-counting it or giving it a second
		// overwrite pass.
		if id == s.EveryoneRole {
			continue
		}
		if i < len(s.RolePerms) {
			p |= s.RolePerms[i]
		}
	}

	// Administrator is expanded here, before overwrites, so an administrator can
	// never be denied access to a channel. Recovering from a misconfigured
	// overwrite requires someone who can still open the channel to fix it.
	if p.Has(Administrator) {
		return All, true
	}
	return p, false
}

// Base resolves a member's guild-wide permissions: the @everyone role unioned
// with every role they hold. The guild owner and any holder of Administrator
// resolve to All. Non-members resolve to 0.
//
// Channel overwrites are not consulted; use InChannel for anything scoped to a
// channel.
func Base(s Snapshot) Bits {
	p, _ := guildBase(s)
	return p
}

// InChannel resolves a member's effective permissions inside one channel.
//
// After the guild-wide prologue (see guildBase) the layers are applied in
// increasing order of precedence, each as deny-then-allow so an explicit allow
// at a given layer beats a deny at the same layer:
//
//  1. the @everyone channel overwrite;
//  2. the member's role overwrites, with ALL denies and ALL allows unioned
//     across those roles *before* either is applied. Applying them role by role
//     would make the outcome depend on RoleIDs ordering — role A denying a bit
//     that role B allows would resolve differently depending on which came last,
//     which is a non-deterministic authorization result;
//  3. the member-specific overwrite, the highest precedence, which is how an
//     individual is granted or refused access regardless of their roles.
//
// Finally, if the result lacks ViewChannel every channel-scoped bit is cleared.
func InChannel(s Snapshot) Bits {
	p, final := guildBase(s)
	if final {
		return p
	}

	// Layer 1: @everyone.
	if s.EveryoneRole != uuid.Nil {
		if ow, ok := s.Overwrites[OverwriteKey{TargetID: s.EveryoneRole, TargetType: TargetRole}]; ok {
			p = (p &^ ow.Deny) | ow.Allow
		}
	}

	// Layer 2: roles, order-independent by construction.
	var allow, deny Bits
	for _, id := range s.RoleIDs {
		if id == s.EveryoneRole {
			continue // already applied as layer 1
		}
		if ow, ok := s.Overwrites[OverwriteKey{TargetID: id, TargetType: TargetRole}]; ok {
			deny |= ow.Deny
			allow |= ow.Allow
		}
	}
	p = (p &^ deny) | allow

	// Layer 3: the member overwrite.
	if ow, ok := s.Overwrites[OverwriteKey{TargetID: s.UserID, TargetType: TargetMember}]; ok {
		p = (p &^ ow.Deny) | ow.Allow
	}

	if !p.Has(ViewChannel) {
		p &^= channelScoped
	}
	return p
}

// TopPosition returns the highest role position in positions, or 0 when the
// member holds no roles — 0 being @everyone's fixed position, the floor of the
// hierarchy (see the guild_roles_default_at_zero constraint in migration 027).
//
// The owner is reported as math.MaxInt32 so they outrank every role, including
// one carrying Administrator. Without that, an administrator whose role sits at
// the top of the hierarchy could edit or delete the owner's roles.
//
// Hierarchy is a separate check from permissions: holding ManageRoles or
// KickMembers only authorizes acting on targets whose TopPosition is strictly
// below the actor's.
func TopPosition(positions []int32, isOwner bool) int32 {
	if isOwner {
		return math.MaxInt32
	}
	var top int32
	for _, p := range positions {
		if p > top {
			top = p
		}
	}
	return top
}
