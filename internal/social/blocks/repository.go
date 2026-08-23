package blocks

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository reads the blocked_users table. It never writes: creating and lifting
// blocks stays with internal/social/friends, which owns the table, the RPCs and the
// friendship side effects. This package only answers "is this pair blocked".
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository returns a Repository backed by pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// Edge is one row of a user's block relation: the other party, and whether this
// user is the one who did the blocking.
type Edge struct {
	Other    uuid.UUID
	Outgoing bool
}

// LoadRelation returns every block edge touching userID, in one round trip.
//
// The UNION ALL is the point: both blocked_users columns are indexed
// (003_friends_system.sql:36,37), so this is two index scans and no join, and it
// answers the whole relation at once. Callers must load a relation once and filter
// in memory rather than asking per pair -- a per-recipient query would turn a
// presence fan-out into N round trips.
func (r *Repository) LoadRelation(ctx context.Context, userID uuid.UUID) ([]Edge, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT blocked_id AS other, TRUE  AS outgoing FROM blocked_users WHERE blocker_id = $1
		UNION ALL
		SELECT blocker_id AS other, FALSE AS outgoing FROM blocked_users WHERE blocked_id = $1
	`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var edges []Edge
	for rows.Next() {
		var e Edge
		if err := rows.Scan(&e.Other, &e.Outgoing); err != nil {
			return nil, err
		}
		edges = append(edges, e)
	}
	return edges, rows.Err()
}
