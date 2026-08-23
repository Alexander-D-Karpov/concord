// Package blocks exposes the user-to-user block relation as a symmetric,
// cacheable set so that other packages can enforce it.
//
// It exists as its own leaf package for a dependency reason, not a stylistic one.
// The blocked_users table belongs to internal/social/friends, but friends imports
// internal/users, so users cannot import friends back, and internal/dm would
// acquire friends' whole transitive surface just to ask one boolean. This package
// imports only errors and the cache wrapper, so anything may depend on it.
//
// The relation is deliberately symmetric at the enforcement layer: if either party
// has blocked the other, they cannot interact. Direction is still carried on
// Relation because the two cases warrant different error messages -- "I blocked
// them" can be reported honestly, while "they blocked me" must be indistinguishable
// from the target not existing.
package blocks
