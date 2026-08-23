package mentions

import (
	"context"
	"fmt"
	"strings"

	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Scope tells the parser which surface a message was posted on and what its
// author is allowed to do there.
//
// ChannelID == uuid.Nil means a DM surface: role, @everyone and @here refs are
// dropped, because a two-party conversation has no roles and "everyone" is the
// person you are already talking to. There is exactly one *Parser in the
// process, shared by chat and dm, so the surface must travel with the call
// rather than live on the Parser.
type Scope struct {
	// ChannelID is the guild channel the message was posted in, or uuid.Nil for
	// a DM.
	ChannelID uuid.UUID

	// AuthorPerms is the author's already-resolved permission set for
	// ChannelID. It is passed in rather than looked up because every caller has
	// just resolved it to authorize the send; re-resolving would be a second
	// query that could disagree with the first.
	AuthorPerms permissions.Bits
}

// Result is the resolved, permission-filtered mention set for one message.
//
// Users is the same list the old []uuid.UUID return carried, so the generic
// message read path (which surfaces Message.Mentions) keeps meaning exactly
// "mentioned users". Broad and role mentions are separate fields rather than
// smuggled into Users, because they resolve to recipients at notify time, not
// at write time -- role membership changes, and a stored expansion would go
// stale.
type Result struct {
	// Users are the directly @mentioned user IDs, client hints included.
	Users []uuid.UUID
	// Roles are the mentioned role IDs the author was permitted to mention.
	Roles []uuid.UUID
	// Everyone is true when the message carries a permitted @everyone.
	Everyone bool
	// Here is true when the message carries a permitted @here.
	Here bool

	// DroppedBroad is true when an @everyone/@here was written but stripped for
	// lack of MENTION_EVERYONE. The message is still sent -- callers use this
	// only to log, never to reject: losing a message because it said "@everyone
	// lunch?" is worse than a downgraded ping, and rejecting leaks the
	// permission map.
	DroppedBroad bool
	// DroppedRoles counts role refs stripped because the role is not
	// mentionable and the author lacks MENTION_EVERYONE.
	DroppedRoles int
}

// Broad reports whether the message pings a whole guild or its online members.
// It is the flag the notification fan-out gates its member-count ceiling and
// rate limit on.
func (r Result) Broad() bool { return r.Everyone || r.Here }

// Empty reports whether nothing at all was mentioned.
func (r Result) Empty() bool {
	return len(r.Users) == 0 && len(r.Roles) == 0 && !r.Everyone && !r.Here
}

// Parser resolves the refs produced by Scan against the users and guild_roles
// tables.
type Parser struct {
	pool *pgxpool.Pool
}

// NewParser builds a Parser over the given connection pool.
func NewParser(pool *pgxpool.Pool) *Parser { return &Parser{pool: pool} }

// Parse extracts @handles from content and resolves them to user IDs, merging
// them with clientHints (deduplicated, hints kept first).
//
// Deprecated: it can only express user mentions. Use ParseMentions, which also
// returns roles, @everyone and @here and applies the permission gate. Parse is
// retained so existing call sites keep compiling during the notification
// rollout; it is implemented as ParseMentions on a DM scope, which means it now
// also correctly ignores handles inside code blocks.
func (p *Parser) Parse(ctx context.Context, content string, clientHints []uuid.UUID) ([]uuid.UUID, error) {
	res, err := p.ParseMentions(ctx, Scope{}, content, clientHints)
	return res.Users, err
}

// ParseMentions resolves every mention in content against scope.
//
// Resolution order matters and is fixed: refs are extracted from *masked* text
// (see Scan), so a mention quoted inside a code fence never reaches the
// database or the permission gate at all.
//
// The permission gate is applied here rather than at the call site so there is
// one place that can grant a broad ping:
//
//   - @everyone / @here require permissions.MentionEveryone in ChannelID.
//   - A role mention requires the role to be marked mentionable, OR the author
//     to hold MentionEveryone -- matching the documented meaning of that bit.
//
// A gate failure strips the ref and records it in Result.DroppedBroad /
// DroppedRoles; it is never an error, so the message still sends.
//
// On a query error ParseMentions returns whatever it resolved so far together
// with the error, so a caller can fall back to clientHints rather than losing
// the message.
func (p *Parser) ParseMentions(ctx context.Context, scope Scope, content string, clientHints []uuid.UUID) (Result, error) {
	res := Result{Users: dedupe(clientHints)}

	refs := Scan(content)
	if len(refs) == 0 {
		return res, nil
	}

	var handles []string
	var roleNames []string
	var roleIDs []uuid.UUID
	isDM := scope.ChannelID == uuid.Nil
	mayMentionAny := scope.AuthorPerms.Has(permissions.MentionEveryone)

	for _, ref := range refs {
		switch ref.Kind {
		case KindUser:
			handles = append(handles, strings.ToLower(ref.Handle))
		case KindRole:
			if isDM {
				continue
			}
			if id, err := uuid.Parse(ref.Handle); err == nil {
				roleIDs = append(roleIDs, id)
				continue
			}
			roleNames = append(roleNames, strings.ToLower(ref.Handle))
		case KindEveryone, KindHere:
			if isDM {
				continue
			}
			if !mayMentionAny {
				res.DroppedBroad = true
				continue
			}
			if ref.Kind == KindHere {
				res.Here = true
			} else {
				res.Everyone = true
			}
		}
	}

	if len(handles) > 0 {
		users, err := p.resolveUsers(ctx, handles)
		if err != nil {
			return res, fmt.Errorf("resolve user mentions: %w", err)
		}
		res.Users = mergeUnique(res.Users, users)
	}

	if len(roleNames) > 0 || len(roleIDs) > 0 {
		roles, dropped, err := p.resolveRoles(ctx, scope.ChannelID, roleNames, roleIDs, mayMentionAny)
		if err != nil {
			return res, fmt.Errorf("resolve role mentions: %w", err)
		}
		res.Roles = roles
		res.DroppedRoles = dropped
	}

	return res, nil
}

// resolveUsers maps lowercased handles to the IDs of live users. Handles that
// match nothing are simply absent from the result.
func (p *Parser) resolveUsers(ctx context.Context, handles []string) ([]uuid.UUID, error) {
	rows, err := p.pool.Query(ctx,
		`SELECT id FROM users WHERE lower(handle) = ANY($1) AND deleted_at IS NULL`, handles)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// resolveRoles maps role names and ids to the roles of the guild that owns
// channelID, dropping any the author may not mention.
//
// The guild is derived from the channel inside this query instead of being
// passed in, which keeps the caller from having to resolve it (and from being
// able to pass a guild that does not own the channel -- a cross-guild role
// mention would otherwise notify a guild the author is not even in).
func (p *Parser) resolveRoles(
	ctx context.Context,
	channelID uuid.UUID,
	names []string,
	ids []uuid.UUID,
	mayMentionAny bool,
) ([]uuid.UUID, int, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT r.id, r.mentionable
		FROM guild_roles r
		JOIN channels c ON c.guild_id = r.guild_id
		WHERE c.id = $1 AND c.deleted_at IS NULL
		  AND (lower(r.name) = ANY($2) OR r.id = ANY($3))
	`, channelID, names, ids)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []uuid.UUID
	dropped := 0
	for rows.Next() {
		var id uuid.UUID
		var mentionable bool
		if err := rows.Scan(&id, &mentionable); err != nil {
			return nil, dropped, err
		}
		if !mentionable && !mayMentionAny {
			dropped++
			continue
		}
		out = append(out, id)
	}
	return out, dropped, rows.Err()
}

// dedupe copies ids preserving order and dropping repeats and the nil UUID.
func dedupe(ids []uuid.UUID) []uuid.UUID {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[uuid.UUID]bool, len(ids))
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// mergeUnique appends the ids of add that base does not already contain,
// preserving base's ordering so client hints stay first.
func mergeUnique(base, add []uuid.UUID) []uuid.UUID {
	seen := make(map[uuid.UUID]bool, len(base)+len(add))
	for _, id := range base {
		seen[id] = true
	}
	for _, id := range add {
		if id == uuid.Nil || seen[id] {
			continue
		}
		seen[id] = true
		base = append(base, id)
	}
	return base
}
