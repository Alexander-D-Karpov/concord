package blocks

import (
	"context"
	"fmt"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/infra/cache"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// relationCacheTTL bounds how stale a block decision may be.
//
// Five minutes is the same order as the other membership-ish caches in this
// codebase, and the write paths call Invalidate, so the TTL only matters when an
// invalidation is lost (a Redis blip, or another replica). Erring long would let a
// freshly blocked user keep messaging; erring short would put a query in front of
// every presence broadcast.
const relationCacheTTL = 5 * time.Minute

// Service answers block questions, backed by Repository and an optional Redis
// cache. A nil cache is supported and simply means every lookup hits the database.
type Service struct {
	repo  *Repository
	cache *cache.Cache
}

// NewService returns a Service over pool. c may be nil, which disables caching;
// correctness never depends on the cache being present.
func NewService(pool *pgxpool.Pool, c *cache.Cache) *Service {
	return &Service{repo: NewRepository(pool), cache: c}
}

// Relation is one user's complete block relation, resolved into sets for O(1)
// membership tests.
//
// Outgoing is "users I have blocked"; Incoming is "users who have blocked me".
// Both matter, because enforcement is symmetric, but they are kept apart so a
// caller can be honest about its own block and deniable about someone else's.
type Relation struct {
	Outgoing map[uuid.UUID]struct{}
	Incoming map[uuid.UUID]struct{}
}

// relationDTO is the wire shape written to Redis.
//
// Relation itself is deliberately not serialised: map[uuid.UUID]struct{} round-trips
// as an object of empty objects, which is both larger and ambiguous. Two string
// slices are compact and unambiguous, and the maps are rebuilt on load.
type relationDTO struct {
	Outgoing []string `json:"out"`
	Incoming []string `json:"in"`
}

// Blocks reports whether the relation covers other in either direction.
//
// This is the question almost every caller actually has: enforcement is symmetric,
// so "they blocked me" and "I blocked them" both mean "no interaction".
func (r *Relation) Blocks(other uuid.UUID) bool {
	if r == nil {
		return false
	}
	if _, ok := r.Outgoing[other]; ok {
		return true
	}
	_, ok := r.Incoming[other]
	return ok
}

// Any reports whether the user has any block edge at all, letting a fan-out skip
// the exclusion work entirely for the overwhelmingly common case.
func (r *Relation) Any() bool {
	return r != nil && (len(r.Outgoing) > 0 || len(r.Incoming) > 0)
}

// ExcludedIDs returns the union of both directions as a set of stringified UUIDs,
// which is the shape the events hub keys clients by.
func (r *Relation) ExcludedIDs() map[string]struct{} {
	if !r.Any() {
		return nil
	}
	out := make(map[string]struct{}, len(r.Outgoing)+len(r.Incoming))
	for id := range r.Outgoing {
		out[id.String()] = struct{}{}
	}
	for id := range r.Incoming {
		out[id.String()] = struct{}{}
	}
	return out
}

// relationCacheKey returns the Redis key holding userID's relation.
func relationCacheKey(userID uuid.UUID) string {
	return fmt.Sprintf("blocks:rel:%s", userID.String())
}

// RelationFor returns userID's full block relation, read through the cache.
//
// It uses cache.Cache's typed Get/Set rather than AsidePattern.GetOrLoad on
// purpose. GetOrLoad unmarshals into an interface{}, so a cached struct comes back
// as map[string]interface{}, the caller's type assertion fails, and every cache
// *hit* silently degrades into a repository query -- a cache that costs a round
// trip and buys nothing. Decoding into a concrete relationDTO avoids that.
func (s *Service) RelationFor(ctx context.Context, userID uuid.UUID) (*Relation, error) {
	if s == nil {
		return &Relation{}, nil
	}

	if s.cache != nil {
		var dto relationDTO
		if err := s.cache.Get(ctx, relationCacheKey(userID), &dto); err == nil {
			return dto.toRelation(), nil
		}
	}

	edges, err := s.repo.LoadRelation(ctx, userID)
	if err != nil {
		return nil, err
	}

	rel := &Relation{
		Outgoing: make(map[uuid.UUID]struct{}),
		Incoming: make(map[uuid.UUID]struct{}),
	}
	dto := relationDTO{}
	for _, e := range edges {
		if e.Outgoing {
			rel.Outgoing[e.Other] = struct{}{}
			dto.Outgoing = append(dto.Outgoing, e.Other.String())
		} else {
			rel.Incoming[e.Other] = struct{}{}
			dto.Incoming = append(dto.Incoming, e.Other.String())
		}
	}

	if s.cache != nil {
		_ = s.cache.Set(ctx, relationCacheKey(userID), dto, relationCacheTTL)
	}
	return rel, nil
}

// toRelation rebuilds the lookup maps from the cached DTO, skipping any id that
// no longer parses (which would mean a corrupted entry, not a real block).
func (d relationDTO) toRelation() *Relation {
	rel := &Relation{
		Outgoing: make(map[uuid.UUID]struct{}, len(d.Outgoing)),
		Incoming: make(map[uuid.UUID]struct{}, len(d.Incoming)),
	}
	for _, s := range d.Outgoing {
		if id, err := uuid.Parse(s); err == nil {
			rel.Outgoing[id] = struct{}{}
		}
	}
	for _, s := range d.Incoming {
		if id, err := uuid.Parse(s); err == nil {
			rel.Incoming[id] = struct{}{}
		}
	}
	return rel
}

// Check reports the block state between a and b from a's point of view:
// outgoing is "a blocked b", incoming is "b blocked a".
//
// It loads a's relation (one query at worst, usually a cache hit) and filters in
// memory. Never call it in a loop: for a fan-out, call RelationFor once and use
// Relation.Blocks per recipient.
func (s *Service) Check(ctx context.Context, a, b uuid.UUID) (outgoing, incoming bool, err error) {
	if s == nil {
		return false, false, nil
	}
	rel, err := s.RelationFor(ctx, a)
	if err != nil {
		return false, false, err
	}
	_, outgoing = rel.Outgoing[b]
	_, incoming = rel.Incoming[b]
	return outgoing, incoming, nil
}

// IsBlocked is the symmetric convenience form of Check: true when either party has
// blocked the other. Most enforcement points want exactly this.
func (s *Service) IsBlocked(ctx context.Context, a, b uuid.UUID) (bool, error) {
	out, in, err := s.Check(ctx, a, b)
	if err != nil {
		return false, err
	}
	return out || in, nil
}

// Invalidate drops both users' cached relations after a block or unblock.
//
// Both keys, always: a single block edge appears in the blocker's Outgoing and the
// blocked user's Incoming, so evicting one side would leave the other enforcing
// (or failing to enforce) a stale decision for the rest of the TTL.
func (s *Service) Invalidate(ctx context.Context, a, b uuid.UUID) {
	if s == nil || s.cache == nil {
		return
	}
	_ = s.cache.Delete(ctx, relationCacheKey(a), relationCacheKey(b))
}
