// Package tasks owns the guild Kanban board: boards, their ordered columns, and
// the cards in them.
//
// It owns the task_boards, task_columns, task_cards and task_card_assignees
// tables (migration 038) and nothing else. A board belongs to a guild, not to a
// channel: task work is a property of the community, and pinning boards to a
// channel would mean losing them when the channel is archived.
//
// # Ordering
//
// Ordering is the reason this package looks the way it does, so it is documented
// here rather than left to be inferred.
//
// A card carries a `rank`: a base-62 string compared as bytes (COLLATE "C", which
// the migration explains at length). To move a card, the server generates a rank
// strictly between its two new neighbours and writes that one row. Nothing else
// moves. The alternative — an integer position plus a renumber of the column —
// writes O(n) rows per drag and, worse, is not concurrency-safe in a way that
// shows: two clients each renumber from the state they read, and the second write
// overwrites the first, leaving the board in an order neither user asked for.
//
// Concurrency is handled by a row lock on the container — the destination column
// for a card, the board for a column — taken before the neighbouring ranks are
// read and held until the new rank is written. Two drags into one column
// therefore become two consecutive placements, each computed against what the
// other actually did. Drags into different columns never contend at all. There
// is a deferrable unique constraint on (column, rank) underneath as a backstop:
// if a future code path forgets the lock, the second writer gets a retryable
// conflict rather than a board with two cards claiming one slot.
//
// Clients name only the *preceding* neighbour when they place something. The
// following one is derived server-side under the lock, so a client working from a
// board that is a few seconds stale cannot ask for a slot "between A and B" that
// no longer exists.
//
// Ranks lengthen by roughly one character for every six drops into the same gap.
// When a placement would exceed 128 characters the container is renumbered onto
// short, evenly-spaced ranks inside the same transaction and under the same lock,
// and the placement is recomputed. That renumber is the only O(n) write in the
// package and is unreachable for any board a human has built.
//
// # Authorization
//
// Every decision goes through a perms.Checker installed with
// SetPermissionChecker. A Service with no checker installed denies every gated
// call rather than allowing it — see Service.checker for why that direction is
// not negotiable. There is no channel scope here; task permissions are guild-wide
// and resolved with Checker.RequireGuild.
//
//	read a board, its columns and cards        VIEW_TASKS
//	create / edit / move / delete a card       VIEW_TASKS, plus:
//	                                             own card    — nothing further
//	                                             other's card — MANAGE_TASKS
//	create a card                              VIEW_TASKS + CREATE_TASKS
//	board and column structure                 VIEW_TASKS + MANAGE_TASKS
//	assign or unassign another member          + ASSIGN_TASKS
//	unassign yourself                          VIEW_TASKS
//
// "Own" means created the card, not assigned to it. Treating assignment as
// authorship would let anyone holding ASSIGN_TASKS confer edit rights over a card
// simply by naming its target.
//
// Nothing here changes anybody's permissions, so no path bumps the permission
// epoch — unlike guilds and roles, where a join or a grant must.
//
// # Assignees
//
// An assignee must be a member of the card's guild. The service validates it so
// the error can name who was rejected, and task_card_assignees_member_fk enforces
// it so no future code path can bypass the validation. The same foreign key means
// a kick or a leave withdraws the person's assignments on the way out, rather
// than leaving a card owned by somebody who can no longer see it.
//
// # Deleting a column
//
// A column holding cards is never emptied implicitly. DeleteColumn either refuses
// (when told nothing) or appends the cards to a caller-named column of the same
// board first — the cards are somebody's work, and a layout change must not be
// able to destroy it. task_cards.column_id carries a foreign key that enforces
// the same rule underneath. A board's last column cannot be deleted at all: a
// board with no columns has nowhere to put a card.
//
// # Events
//
// Mutations announce themselves through an EventSink rather than by building
// stream ServerEvents directly, because this package deliberately does not import
// the stream wire types; the composition root adapts tasksv1.TaskEvent into the
// stream envelope. Fan-out is per guild member, the same workaround
// guilds.broadcastToGuild uses, because the events Hub has no guild topic.
//
// Card create, move, edit, assign and delete are announced individually. Every
// structural change to a board's columns instead announces the whole resulting
// column list, so a client that missed one event still converges on the next.
package tasks
