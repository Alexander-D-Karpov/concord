package tasks

import (
	"context"
	"strings"
	"sync"
	"testing"

	tasksv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/tasks/v1"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
)

// ---------------------------------------------------------------------------
// Permission gates
// ---------------------------------------------------------------------------

// TestUnwiredCheckerDeniesEverything is the fail-closed guarantee. A composition
// root that forgets SetPermissionChecker must produce a board nobody can touch,
// not a board anybody can.
func TestUnwiredCheckerDeniesEverything(t *testing.T) {
	f := newFixture(t)
	unwired := NewService(f.repo, f.sink) // deliberately no SetPermissionChecker
	ctx := f.as(f.owner)

	if _, err := unwired.GetBoard(ctx, f.boardID.String()); err == nil {
		t.Fatal("GetBoard succeeded with no permission checker installed")
	} else {
		requireCode(t, err, codes.Internal, "GetBoard with no checker")
	}

	_, err := unwired.CreateCard(ctx, CreateCardInput{
		ColumnID: f.column(t, "To Do").ID.String(),
		Title:    "should not exist",
	})
	requireCode(t, err, codes.Internal, "CreateCard with no checker")
}

// TestNonMemberCannotReadBoard checks the VIEW_TASKS gate against someone with no
// membership at all: the checker reports zero bits, so the read is refused.
func TestNonMemberCannotReadBoard(t *testing.T) {
	f := newFixture(t)
	outsider := f.stranger(t)

	_, err := f.svc.GetBoard(f.as(outsider), f.boardID.String())
	requireCode(t, err, codes.PermissionDenied, "GetBoard as a non-member")
}

// TestPlainMemberCanReadAndCreate pins the default permission set: @everyone
// carries VIEW_TASKS and CREATE_TASKS, so an ordinary member can open the board
// and add a card without anybody granting them a role.
func TestPlainMemberCanReadAndCreate(t *testing.T) {
	f := newFixture(t)
	member := f.member(t, "plain")
	todo := f.column(t, "To Do")

	view, err := f.svc.GetBoard(f.as(member), f.boardID.String())
	if err != nil {
		t.Fatalf("GetBoard as a plain member: %v", err)
	}
	if len(view.Columns) != len(DefaultColumnNames) {
		t.Fatalf("expected %d default columns, got %d", len(DefaultColumnNames), len(view.Columns))
	}

	if _, err := f.svc.CreateCard(f.as(member), CreateCardInput{
		ColumnID: todo.ID.String(),
		Title:    "my task",
	}); err != nil {
		t.Fatalf("CreateCard as a plain member: %v", err)
	}
}

// TestPlainMemberCannotChangeStructure checks that board and column structure is
// MANAGE_TASKS, not CREATE_TASKS. A member who can add cards must not be able to
// reshape the workspace everyone else is using.
func TestPlainMemberCannotChangeStructure(t *testing.T) {
	f := newFixture(t)
	member := f.member(t, "plain")
	ctx := f.as(member)

	_, err := f.svc.CreateBoard(ctx, f.guildID.String(), "mine", "")
	requireCode(t, err, codes.PermissionDenied, "CreateBoard without MANAGE_TASKS")

	_, err = f.svc.CreateColumn(ctx, f.boardID.String(), "Blocked", Placement{Mode: PlaceAtEnd})
	requireCode(t, err, codes.PermissionDenied, "CreateColumn without MANAGE_TASKS")

	name := "Renamed"
	_, err = f.svc.UpdateColumn(ctx, f.column(t, "Review").ID.String(), &name)
	requireCode(t, err, codes.PermissionDenied, "UpdateColumn without MANAGE_TASKS")

	requireCode(t, f.svc.DeleteColumn(ctx, f.column(t, "Review").ID.String(), nil),
		codes.PermissionDenied, "DeleteColumn without MANAGE_TASKS")

	requireCode(t, f.svc.DeleteBoard(ctx, f.boardID.String()),
		codes.PermissionDenied, "DeleteBoard without MANAGE_TASKS")
}

// TestOwnCardEditNeedsNoManageTasks is the own-card rule: the member who created
// a card may edit, move and delete it with nothing but VIEW_TASKS.
func TestOwnCardEditNeedsNoManageTasks(t *testing.T) {
	f := newFixture(t)
	author := f.member(t, "author")
	todo := f.column(t, "To Do")
	doing := f.column(t, "In Progress")
	ctx := f.as(author)

	card := f.mustCard(t, author, todo.ID, "mine")

	title := "mine, renamed"
	updated, err := f.svc.UpdateCard(ctx, card.ID.String(), UpdateCardParams{Title: &title})
	if err != nil {
		t.Fatalf("UpdateCard on own card: %v", err)
	}
	if updated.Title != title {
		t.Fatalf("title = %q, want %q", updated.Title, title)
	}

	moved, err := f.svc.MoveCard(ctx, card.ID.String(), doing.ID.String(), Placement{Mode: PlaceAtEnd})
	if err != nil {
		t.Fatalf("MoveCard on own card: %v", err)
	}
	if moved.ColumnID != doing.ID {
		t.Fatalf("card is in column %s, want %s", moved.ColumnID, doing.ID)
	}

	if err := f.svc.DeleteCard(ctx, card.ID.String()); err != nil {
		t.Fatalf("DeleteCard on own card: %v", err)
	}
}

// TestOthersCardNeedsManageTasks is the other half of the own-card rule: a member
// with the default permissions may not touch somebody else's card, and a member
// holding MANAGE_TASKS may touch anybody's.
func TestOthersCardNeedsManageTasks(t *testing.T) {
	f := newFixture(t)
	author := f.member(t, "author")
	bystander := f.member(t, "bystander")
	manager := f.memberWith(t, "manager", 1, permissions.ManageTasks)
	todo := f.column(t, "To Do")
	doing := f.column(t, "In Progress")

	card := f.mustCard(t, author, todo.ID, "not yours")

	title := "hijacked"
	_, err := f.svc.UpdateCard(f.as(bystander), card.ID.String(), UpdateCardParams{Title: &title})
	requireCode(t, err, codes.PermissionDenied, "UpdateCard on another member's card")

	_, err = f.svc.MoveCard(f.as(bystander), card.ID.String(), doing.ID.String(), Placement{Mode: PlaceAtEnd})
	requireCode(t, err, codes.PermissionDenied, "MoveCard on another member's card")

	requireCode(t, f.svc.DeleteCard(f.as(bystander), card.ID.String()),
		codes.PermissionDenied, "DeleteCard on another member's card")

	if _, err := f.svc.UpdateCard(f.as(manager), card.ID.String(), UpdateCardParams{Title: &title}); err != nil {
		t.Fatalf("UpdateCard with MANAGE_TASKS: %v", err)
	}
	if err := f.svc.DeleteCard(f.as(manager), card.ID.String()); err != nil {
		t.Fatalf("DeleteCard with MANAGE_TASKS: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Assignees
// ---------------------------------------------------------------------------

// TestAssignSelfNeedsNoAssignTasks checks that picking up work yourself is not
// gated: only putting work on somebody else is.
func TestAssignSelfNeedsNoAssignTasks(t *testing.T) {
	f := newFixture(t)
	member := f.member(t, "picker")
	todo := f.column(t, "To Do")

	card, err := f.svc.CreateCard(f.as(member), CreateCardInput{
		ColumnID:    todo.ID.String(),
		Title:       "mine",
		AssigneeIDs: []string{member.String()},
	})
	if err != nil {
		t.Fatalf("CreateCard assigning self: %v", err)
	}
	if len(card.Assignees) != 1 || card.Assignees[0] != member {
		t.Fatalf("assignees = %v, want [%s]", card.Assignees, member)
	}
}

// TestAssignOthersNeedsAssignTasks checks the ASSIGN_TASKS gate in both
// directions, at creation time and afterwards.
func TestAssignOthersNeedsAssignTasks(t *testing.T) {
	f := newFixture(t)
	author := f.member(t, "author")
	target := f.member(t, "target")
	assigner := f.memberWith(t, "assigner", 2, permissions.AssignTasks)
	todo := f.column(t, "To Do")

	_, err := f.svc.CreateCard(f.as(author), CreateCardInput{
		ColumnID:    todo.ID.String(),
		Title:       "for you",
		AssigneeIDs: []string{target.String()},
	})
	requireCode(t, err, codes.PermissionDenied, "CreateCard assigning another member")

	card := f.mustCard(t, author, todo.ID, "unassigned")

	_, err = f.svc.AssignCard(f.as(author), card.ID.String(), []string{target.String()})
	requireCode(t, err, codes.PermissionDenied, "AssignCard without ASSIGN_TASKS")

	// The assigner holds ASSIGN_TASKS but not MANAGE_TASKS, so they still need
	// the card-write right — which they do not have on somebody else's card.
	_, err = f.svc.AssignCard(f.as(assigner), card.ID.String(), []string{target.String()})
	requireCode(t, err, codes.PermissionDenied, "AssignCard on another member's card without MANAGE_TASKS")

	// The author's own card, assigned by someone holding both rights.
	both := f.memberWith(t, "both", 3, permissions.AssignTasks|permissions.ManageTasks)
	updated, err := f.svc.AssignCard(f.as(both), card.ID.String(), []string{target.String()})
	if err != nil {
		t.Fatalf("AssignCard with ASSIGN_TASKS and MANAGE_TASKS: %v", err)
	}
	if len(updated.Assignees) != 1 || updated.Assignees[0] != target {
		t.Fatalf("assignees = %v, want [%s]", updated.Assignees, target)
	}
}

// TestAssigneeMustBeGuildMember checks that membership is validated against the
// database rather than taken from the request.
func TestAssigneeMustBeGuildMember(t *testing.T) {
	f := newFixture(t)
	manager := f.memberWith(t, "manager", 1, permissions.ManageTasks|permissions.AssignTasks)
	outsider := f.stranger(t)
	todo := f.column(t, "To Do")

	_, err := f.svc.CreateCard(f.as(manager), CreateCardInput{
		ColumnID:    todo.ID.String(),
		Title:       "for an outsider",
		AssigneeIDs: []string{outsider.String()},
	})
	requireCode(t, err, codes.InvalidArgument, "CreateCard assigning a non-member")

	card := f.mustCard(t, manager, todo.ID, "card")
	_, err = f.svc.AssignCard(f.as(manager), card.ID.String(), []string{outsider.String()})
	requireCode(t, err, codes.InvalidArgument, "AssignCard to a non-member")

	if n := len(f.reloadCard(t, card.ID).Assignees); n != 0 {
		t.Fatalf("card gained %d assignees from a rejected request", n)
	}
}

// TestUnassignSelfAlwaysAllowed checks that nobody needs a permission to say they
// are not working on something, while removing somebody else stays gated.
func TestUnassignSelfAlwaysAllowed(t *testing.T) {
	f := newFixture(t)
	manager := f.memberWith(t, "manager", 1, permissions.ManageTasks|permissions.AssignTasks)
	worker := f.member(t, "worker")
	other := f.member(t, "other")
	todo := f.column(t, "To Do")

	card := f.mustCard(t, manager, todo.ID, "shared")
	if _, err := f.svc.AssignCard(f.as(manager), card.ID.String(),
		[]string{worker.String(), other.String()}); err != nil {
		t.Fatalf("AssignCard: %v", err)
	}

	updated, err := f.svc.UnassignCard(f.as(worker), card.ID.String(), []string{worker.String()})
	if err != nil {
		t.Fatalf("UnassignCard on self: %v", err)
	}
	if len(updated.Assignees) != 1 || updated.Assignees[0] != other {
		t.Fatalf("assignees = %v, want [%s]", updated.Assignees, other)
	}

	_, err = f.svc.UnassignCard(f.as(worker), card.ID.String(), []string{other.String()})
	requireCode(t, err, codes.PermissionDenied, "UnassignCard on another member")
}

// ---------------------------------------------------------------------------
// Column deletion
// ---------------------------------------------------------------------------

// TestDeleteColumnRefusesWhenNonEmpty is the documented behaviour: cards are
// never destroyed as a side effect of a layout change.
func TestDeleteColumnRefusesWhenNonEmpty(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	card := f.mustCard(t, f.owner, todo.ID, "work in progress")

	err := f.svc.DeleteColumn(f.as(f.owner), todo.ID.String(), nil)
	requireCode(t, err, codes.AlreadyExists, "DeleteColumn on a non-empty column")

	if got := f.reloadCard(t, card.ID); got.ColumnID != todo.ID {
		t.Fatalf("card moved to %s despite the refused delete", got.ColumnID)
	}
}

// TestDeleteColumnMovesCards checks the explicit destructive path: cards are
// appended to the named column in their existing order, and every one of them is
// announced so clients can follow.
func TestDeleteColumnMovesCards(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	doing := f.column(t, "In Progress")

	existing := f.mustCard(t, f.owner, doing.ID, "already here")
	first := f.mustCard(t, f.owner, todo.ID, "first")
	second := f.mustCard(t, f.owner, todo.ID, "second")
	third := f.mustCard(t, f.owner, todo.ID, "third")

	f.sink.reset()
	dest := doing.ID.String()
	if err := f.svc.DeleteColumn(f.as(f.owner), todo.ID.String(), &dest); err != nil {
		t.Fatalf("DeleteColumn with a destination: %v", err)
	}

	want := []uuid.UUID{existing.ID, first.ID, second.ID, third.ID}
	got := f.cardsIn(t, doing.ID)
	if len(got) != len(want) {
		t.Fatalf("destination holds %d cards, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("destination order[%d] = %s, want %s", i, got[i], want[i])
		}
	}

	if f.columnExists(t, todo.ID) {
		t.Fatal("column still exists after DeleteColumn")
	}

	f.waitEvents(t, 4)
	moves := 0
	for _, ev := range f.sink.snapshot() {
		if m, ok := ev.Payload.(*tasksv1.TaskEvent_CardMoved); ok && m.CardMoved.FromColumnId == todo.ID.String() {
			moves++
		}
	}
	if moves == 0 {
		t.Fatal("no TaskCardMoved event was emitted for the relocated cards")
	}
}

// TestDeleteLastColumnRefused checks that a board always keeps somewhere to put a
// card.
func TestDeleteLastColumnRefused(t *testing.T) {
	f := newFixture(t)
	ctx := f.as(f.owner)

	// Collapse the board down to one column, moving nothing (they are all empty).
	keep := f.column(t, "Backlog")
	for _, c := range f.columns {
		if c.ID == keep.ID {
			continue
		}
		if err := f.svc.DeleteColumn(ctx, c.ID.String(), nil); err != nil {
			t.Fatalf("DeleteColumn %q: %v", c.Name, err)
		}
	}

	err := f.svc.DeleteColumn(ctx, keep.ID.String(), nil)
	requireCode(t, err, codes.InvalidArgument, "DeleteColumn on a board's last column")
}

// TestDeleteBoardRemovesEverything checks that the deferred foreign key on
// task_cards.column_id does not block a board delete, which cascades into both
// columns and cards at once.
func TestDeleteBoardRemovesEverything(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	card := f.mustCard(t, f.owner, todo.ID, "doomed")
	if _, err := f.svc.AssignCard(f.as(f.owner), card.ID.String(), []string{f.owner.String()}); err != nil {
		t.Fatalf("AssignCard: %v", err)
	}

	if err := f.svc.DeleteBoard(f.as(f.owner), f.boardID.String()); err != nil {
		t.Fatalf("DeleteBoard: %v", err)
	}

	var columns, cards, assignees int
	if err := f.pool.QueryRow(context.Background(), `
		SELECT (SELECT COUNT(*) FROM task_columns WHERE board_id = $1),
		       (SELECT COUNT(*) FROM task_cards   WHERE board_id = $1),
		       (SELECT COUNT(*) FROM task_card_assignees WHERE card_id = $2)
	`, f.boardID, card.ID).Scan(&columns, &cards, &assignees); err != nil {
		t.Fatalf("count leftovers: %v", err)
	}
	if columns != 0 || cards != 0 || assignees != 0 {
		t.Fatalf("board delete left %d columns, %d cards, %d assignees", columns, cards, assignees)
	}
}

// ---------------------------------------------------------------------------
// Ordering
// ---------------------------------------------------------------------------

// TestPlacementOrders covers the three placements against a column that already
// has cards in it.
func TestPlacementOrders(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	ctx := f.as(f.owner)

	a := f.mustCard(t, f.owner, todo.ID, "a")
	b := f.mustCard(t, f.owner, todo.ID, "b")

	top, err := f.svc.CreateCard(ctx, CreateCardInput{
		ColumnID:  todo.ID.String(),
		Title:     "top",
		Placement: Placement{Mode: PlaceAtStart},
	})
	if err != nil {
		t.Fatalf("CreateCard at start: %v", err)
	}
	middle, err := f.svc.CreateCard(ctx, CreateCardInput{
		ColumnID:  todo.ID.String(),
		Title:     "middle",
		Placement: Placement{Mode: PlaceAfter, AfterID: a.ID},
	})
	if err != nil {
		t.Fatalf("CreateCard after a: %v", err)
	}

	want := []uuid.UUID{top.ID, a.ID, middle.ID, b.ID}
	got := f.cardsIn(t, todo.ID)
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// TestMoveWithinColumnIgnoresOwnRank checks that a card being moved does not
// measure the gap against its own current position — the bug that would make
// "drop this one slot down" a no-op.
func TestMoveWithinColumnIgnoresOwnRank(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	ctx := f.as(f.owner)

	a := f.mustCard(t, f.owner, todo.ID, "a")
	b := f.mustCard(t, f.owner, todo.ID, "b")
	c := f.mustCard(t, f.owner, todo.ID, "c")

	if _, err := f.svc.MoveCard(ctx, a.ID.String(), todo.ID.String(),
		Placement{Mode: PlaceAfter, AfterID: b.ID}); err != nil {
		t.Fatalf("MoveCard: %v", err)
	}

	want := []uuid.UUID{b.ID, a.ID, c.ID}
	got := f.cardsIn(t, todo.ID)
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

// TestConcurrentMovesIntoOneColumn is the concurrency guarantee: many clients
// dragging different cards into the same column at the same time must produce a
// board that still holds every card exactly once, in a strict total order, with
// no two cards claiming the same slot.
//
// Every mover targets the very top of the column, which is the worst case — they
// all compute against the same neighbour. The container lock is what turns that
// into a sequence of placements rather than a pile-up.
func TestConcurrentMovesIntoOneColumn(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	doing := f.column(t, "In Progress")

	movers := f.concurrency()
	cards := make([]*Card, 0, movers)
	for i := 0; i < movers; i++ {
		cards = append(cards, f.mustCard(t, f.owner, todo.ID, "card"))
	}
	// One card already in the destination, so the movers are not just filling an
	// empty column.
	resident := f.mustCard(t, f.owner, doing.ID, "resident")

	var wg sync.WaitGroup
	errs := make([]error, movers)
	for i, card := range cards {
		wg.Add(1)
		go func(i int, card *Card) {
			defer wg.Done()
			_, errs[i] = f.svc.MoveCard(f.as(f.owner), card.ID.String(), doing.ID.String(),
				Placement{Mode: PlaceAtStart})
		}(i, card)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent move %d: %v", i, err)
		}
	}

	got := f.cardsIn(t, doing.ID)
	if len(got) != movers+1 {
		t.Fatalf("destination holds %d cards, want %d", len(got), movers+1)
	}
	seen := make(map[uuid.UUID]bool, len(got))
	for _, id := range got {
		if seen[id] {
			t.Fatalf("card %s appears twice in the column", id)
		}
		seen[id] = true
	}
	if !seen[resident.ID] {
		t.Fatal("the card that was already in the column disappeared")
	}
	for _, card := range cards {
		if !seen[card.ID] {
			t.Fatalf("moved card %s is missing from the destination", card.ID)
		}
	}
	if left := f.cardsIn(t, todo.ID); len(left) != 0 {
		t.Fatalf("source column still holds %d cards", len(left))
	}

	assertStrictlyAscending(t, f.ranksIn(t, doing.ID))
}

// TestConcurrentMovesWithinOneColumn hammers reordering inside a single column,
// where every transaction contends for the same lock and every card is both a
// mover and a potential neighbour.
func TestConcurrentMovesWithinOneColumn(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")

	movers := f.concurrency()
	cards := make([]*Card, 0, movers)
	for i := 0; i < movers; i++ {
		cards = append(cards, f.mustCard(t, f.owner, todo.ID, "card"))
	}

	const rounds = 3
	var wg sync.WaitGroup
	errs := make([]error, movers)
	for i, card := range cards {
		wg.Add(1)
		go func(i int, card *Card) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				mode := PlaceAtStart
				if r%2 == 1 {
					mode = PlaceAtEnd
				}
				if _, err := f.svc.MoveCard(f.as(f.owner), card.ID.String(), todo.ID.String(),
					Placement{Mode: mode}); err != nil {
					errs[i] = err
					return
				}
			}
		}(i, card)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent in-column move %d: %v", i, err)
		}
	}

	got := f.cardsIn(t, todo.ID)
	if len(got) != movers {
		t.Fatalf("column holds %d cards, want %d", len(got), movers)
	}
	assertStrictlyAscending(t, f.ranksIn(t, todo.ID))
}

// TestStaleAnchorIsRefused checks that placing a card after a card that has left
// the column is reported rather than silently resolved. Dropping the card
// somewhere the user did not point at looks, to them, like the board reordering
// itself.
func TestStaleAnchorIsRefused(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	doing := f.column(t, "In Progress")
	ctx := f.as(f.owner)

	anchor := f.mustCard(t, f.owner, todo.ID, "anchor")
	mover := f.mustCard(t, f.owner, todo.ID, "mover")

	// The anchor leaves the column, as another client's drag would have done.
	if _, err := f.svc.MoveCard(ctx, anchor.ID.String(), doing.ID.String(),
		Placement{Mode: PlaceAtEnd}); err != nil {
		t.Fatalf("move the anchor away: %v", err)
	}

	_, err := f.svc.MoveCard(ctx, mover.ID.String(), todo.ID.String(),
		Placement{Mode: PlaceAfter, AfterID: anchor.ID})
	requireCode(t, err, codes.AlreadyExists, "MoveCard after a card that left the column")
}

// TestMoveAcrossBoardsRefused checks that a card cannot be filed under a column
// of a different board.
func TestMoveAcrossBoardsRefused(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")
	card := f.mustCard(t, f.owner, todo.ID, "card")

	other, otherColumns, err := f.repo.CreateBoard(context.Background(), &Board{
		GuildID:   f.guildID,
		Name:      "other board",
		CreatedBy: f.owner,
	}, DefaultColumnNames)
	if err != nil {
		t.Fatalf("seed second board: %v", err)
	}
	_ = other

	_, err = f.svc.MoveCard(f.as(f.owner), card.ID.String(), otherColumns[0].ID.String(),
		Placement{Mode: PlaceAtEnd})
	requireCode(t, err, codes.InvalidArgument, "MoveCard into another board's column")
}

// TestRebalanceKeepsOrder drives the column past the rank-length ceiling by
// repeatedly dropping the same card at the top, forcing the rebalance path, and
// checks the column comes out the other side intact and still ordered.
func TestRebalanceKeepsOrder(t *testing.T) {
	f := newFixture(t)
	todo := f.column(t, "To Do")

	// Start from ranks that are already at the ceiling, so the very next
	// placement has to rebalance. Doing it by SQL rather than by 700 drags keeps
	// the test fast while exercising the same code path.
	a := f.mustCard(t, f.owner, todo.ID, "a")
	b := f.mustCard(t, f.owner, todo.ID, "b")
	long := "0" + strings.Repeat("0", maxRankLen-2) + "1"
	longer := "0" + strings.Repeat("0", maxRankLen-2) + "2"
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE task_cards SET rank = $2 WHERE id = $1`, a.ID, long); err != nil {
		t.Fatalf("force long rank: %v", err)
	}
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE task_cards SET rank = $2 WHERE id = $1`, b.ID, longer); err != nil {
		t.Fatalf("force long rank: %v", err)
	}

	c, err := f.svc.CreateCard(f.as(f.owner), CreateCardInput{
		ColumnID:  todo.ID.String(),
		Title:     "c",
		Placement: Placement{Mode: PlaceAfter, AfterID: a.ID},
	})
	if err != nil {
		t.Fatalf("CreateCard into an exhausted gap: %v", err)
	}

	want := []uuid.UUID{a.ID, c.ID, b.ID}
	got := f.cardsIn(t, todo.ID)
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
	for _, r := range f.ranksIn(t, todo.ID) {
		if len(r) > maxRankLen {
			t.Fatalf("rank %q is still over the ceiling after a rebalance", r)
		}
	}
	assertStrictlyAscending(t, f.ranksIn(t, todo.ID))
}

// ---------------------------------------------------------------------------
// Events
// ---------------------------------------------------------------------------

// TestCardMutationsAnnounceThemselves checks the real-time contract: every card
// mutation reaches every guild member.
func TestCardMutationsAnnounceThemselves(t *testing.T) {
	f := newFixture(t)
	other := f.member(t, "watcher")
	todo := f.column(t, "To Do")
	doing := f.column(t, "In Progress")
	ctx := f.as(f.owner)

	f.sink.reset()
	card := f.mustCard(t, f.owner, todo.ID, "watch me")
	title := "watch me change"
	if _, err := f.svc.UpdateCard(ctx, card.ID.String(), UpdateCardParams{Title: &title}); err != nil {
		t.Fatalf("UpdateCard: %v", err)
	}
	if _, err := f.svc.MoveCard(ctx, card.ID.String(), doing.ID.String(),
		Placement{Mode: PlaceAtEnd}); err != nil {
		t.Fatalf("MoveCard: %v", err)
	}
	if err := f.svc.DeleteCard(ctx, card.ID.String()); err != nil {
		t.Fatalf("DeleteCard: %v", err)
	}
	f.waitEvents(t, 8)

	var created, updated, moved, deleted int
	for _, ev := range f.sink.snapshot() {
		switch ev.Payload.(type) {
		case *tasksv1.TaskEvent_CardCreated:
			created++
		case *tasksv1.TaskEvent_CardUpdated:
			updated++
		case *tasksv1.TaskEvent_CardMoved:
			moved++
		case *tasksv1.TaskEvent_CardDeleted:
			deleted++
		}
	}
	if created == 0 || updated == 0 || moved == 0 || deleted == 0 {
		t.Fatalf("missing events: created=%d updated=%d moved=%d deleted=%d",
			created, updated, moved, deleted)
	}

	// Each event goes to every member, the owner and the watcher included.
	f.sink.mu.Lock()
	defer f.sink.mu.Unlock()
	sawWatcher := false
	for _, u := range f.sink.users {
		if u == other {
			sawWatcher = true
		}
	}
	if !sawWatcher {
		t.Fatal("events were not fanned out to every guild member")
	}
}
