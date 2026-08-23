// Package notify holds the notification-level policy: given a recipient's
// override chain and what a message did to them, does it notify?
//
// The package is deliberately pure. It performs no I/O, opens no database
// connection, reads no clock (now is a parameter) and imports nothing from
// internal/ except uuid. That is what makes the predicate exhaustively
// table-testable, and it is the reason the rule lives here instead of inside the
// fan-out query or the push dispatcher: those are the two places it would be
// impossible to test and easy to get subtly wrong.
//
// The chain it resolves is, most specific first:
//
//	channel override -> guild override -> user default -> guild default
//
// The first layer that names a level other than "default" fixes the level.
// mute_until and suppress_everyone do NOT follow that rule: they are OR-folded
// (max, and logical-or respectively) across every layer, because both are opt-in
// silencing. A guild-wide mute must not be cancelled by a channel row that
// merely sets a level.
//
// See Decide for the predicate and Resolve for the chain walk.
package notify
