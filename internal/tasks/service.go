package tasks

import (
	"context"
	stderrors "errors"
	"strings"
	"time"

	tasksv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/tasks/v1"
	"github.com/Alexander-D-Karpov/concord/internal/auth/interceptor"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/Alexander-D-Karpov/concord/internal/permissions"
	"github.com/Alexander-D-Karpov/concord/internal/perms"
	"github.com/google/uuid"
)

// EventSink delivers one task event to one user's live stream.
//
// It exists because this package must not import internal/stream's generated
// ServerEvent oneof. A task event is a task-shaped fact; wrapping it in the
// stream envelope is the stream service's business, and the composition root
// supplies a five-line adapter that does exactly that. The indirection also makes
// the event contract testable without a Hub: a test installs a recording sink and
// asserts on what a mutation announced, which is otherwise only observable by
// standing up a subscriber.
//
// Fan-out is this package's job, not the sink's: see Service.broadcast.
// Implementations must not block — they are called once per guild member from a
// detached goroutine.
type EventSink interface {
	PublishToUser(ctx context.Context, userID uuid.UUID, ev *tasksv1.TaskEvent)
}

// Service holds the task-board business logic and every authorization decision
// in this package. Handlers do input validation only.
//
// events may be nil, disabling real-time fan-out — which keeps the service usable
// from concord-cli and from tests that do not care about it.
//
// perms is the one dependency that is not optional: with no checker installed
// every gated call is refused. See checker.
type Service struct {
	repo   *Repository
	events EventSink
	perms  perms.Checker
}

// NewService assembles the tasks Service. A nil sink disables event emission.
//
// The permission checker is installed separately, with SetPermissionChecker, and
// until it is the service denies everything.
func NewService(repo *Repository, sink EventSink) *Service {
	return &Service{repo: repo, events: sink}
}

// SetPermissionChecker installs the permission checker every authorization
// decision in this package runs through. The composition root must call it.
func (s *Service) SetPermissionChecker(c perms.Checker) { s.perms = c }

// checker returns the installed permission checker, or an error if there is none.
//
// An unwired checker denies everything, exactly as in guilds, channels and chat.
// The other direction — treating "no checker" as "no restrictions" — turns one
// missing line in the composition root into a total authorization bypass, and a
// task board that everyone can quietly rewrite is not a failure anybody would
// notice. A board that refuses to open is.
func (s *Service) checker() (perms.Checker, error) {
	if s.perms == nil {
		return nil, errors.Internal("permission checker not configured", nil)
	}
	return s.perms, nil
}

// Limits on user-supplied content. The database enforces the same bounds (see
// migration 038); these exist so a client gets a specific, actionable message
// instead of a constraint name.
const (
	maxBoardName        = 100
	maxBoardDescription = 1000
	maxColumnName       = 100
	maxCardTitle        = 200
	maxCardDescription  = 8000
	maxLabels           = 20
	maxLabelLength      = 32
	maxAssigneesPerCard = 25
	// maxColumnsPerBoard keeps a board renderable and bounds the fan-out of a
	// column-list event.
	maxColumnsPerBoard = 40
	// maxCardsPerBoard bounds the unpaginated board read. A board is loaded
	// whole, so the cap has to live somewhere; here is better than discovering it
	// as a slow query.
	maxCardsPerBoard = 5000
)

// maxPriority is the highest valid TaskPriority, mirroring the CHECK on
// task_cards.priority.
const maxPriority = int16(4)

// ---------------------------------------------------------------------------
// Boards
// ---------------------------------------------------------------------------

// CreateBoard creates a board in a guild, pre-populated with the default
// columns.
//
// Creating a board is structural, not day-to-day task work, so it needs
// MANAGE_TASKS rather than CREATE_TASKS. CREATE_TASKS is on the default
// @everyone role: if it also let anyone add boards, every member could reshape
// the guild's task workspace, which is the thing MANAGE_TASKS exists to hold.
func (s *Service) CreateBoard(ctx context.Context, guildIDRaw, name, description string) (*Board, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	name, err = requireText(name, "name", maxBoardName)
	if err != nil {
		return nil, err
	}
	if len(description) > maxBoardDescription {
		return nil, errors.BadRequest("description is too long")
	}

	pc, err := s.checker()
	if err != nil {
		return nil, err
	}
	if err := pc.RequireGuild(ctx, guildID, caller, permissions.ViewTasks|permissions.ManageTasks); err != nil {
		return nil, err
	}

	board, columns, err := s.repo.CreateBoard(ctx, &Board{
		GuildID:     guildID,
		Name:        name,
		Description: description,
		CreatedBy:   caller,
	}, DefaultColumnNames)
	if err != nil {
		return nil, errors.Internal("failed to create task board", err)
	}

	s.broadcast(ctx, guildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_ColumnsUpdated{ColumnsUpdated: &tasksv1.TaskColumnsUpdated{
			BoardId: board.ID.String(),
			Columns: toProtoColumns(columns),
		}},
	})
	return board, nil
}

// BoardView is a board with its columns and cards, the shape a client renders.
type BoardView struct {
	Board   *Board
	Columns []*Column
	Cards   []*Card
}

// GetBoard returns a board whole: its columns in order and every card in
// (column, rank) order.
//
// The three reads are not in a transaction, and that is a deliberate trade rather
// than an oversight. A repeatable-read snapshot would cost a transaction on the
// hottest read in the package to close a window that a client already has to
// tolerate — the board can change the instant after the response is sent, which
// is why the stream events exist. The worst inconsistency is a card that appears
// in a column the column list already shows as renamed; the events reconcile it.
func (s *Service) GetBoard(ctx context.Context, boardIDRaw string) (*BoardView, error) {
	board, _, err := s.boardWithAccess(ctx, boardIDRaw, permissions.ViewTasks)
	if err != nil {
		return nil, err
	}

	columns, err := s.repo.ListColumns(ctx, board.ID)
	if err != nil {
		return nil, errors.Internal("failed to list task columns", err)
	}
	cards, err := s.repo.ListCards(ctx, board.ID)
	if err != nil {
		return nil, errors.Internal("failed to list task cards", err)
	}
	return &BoardView{Board: board, Columns: columns, Cards: cards}, nil
}

// ListBoards returns the guild's boards.
func (s *Service) ListBoards(ctx context.Context, guildIDRaw string) ([]*Board, error) {
	guildID, err := parseUUID(guildIDRaw, "guild_id")
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	pc, err := s.checker()
	if err != nil {
		return nil, err
	}
	if err := pc.RequireGuild(ctx, guildID, caller, permissions.ViewTasks); err != nil {
		return nil, err
	}

	boards, err := s.repo.ListBoards(ctx, guildID)
	if err != nil {
		return nil, errors.Internal("failed to list task boards", err)
	}
	return boards, nil
}

// UpdateBoard renames or re-describes a board. Board structure is MANAGE_TASKS.
func (s *Service) UpdateBoard(ctx context.Context, boardIDRaw string, name, description *string) (*Board, error) {
	board, _, err := s.boardWithAccess(ctx, boardIDRaw, permissions.ViewTasks|permissions.ManageTasks)
	if err != nil {
		return nil, err
	}
	if name != nil {
		v, err := requireText(*name, "name", maxBoardName)
		if err != nil {
			return nil, err
		}
		name = &v
	}
	if description != nil && len(*description) > maxBoardDescription {
		return nil, errors.BadRequest("description is too long")
	}

	updated, err := s.repo.UpdateBoard(ctx, board.ID, name, description)
	if err != nil {
		return nil, wrap(err, "failed to update task board")
	}

	s.broadcast(ctx, updated.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_BoardUpdated{BoardUpdated: &tasksv1.TaskBoardUpdated{
			Board: toProtoBoard(updated),
		}},
	})
	return updated, nil
}

// DeleteBoard removes a board and everything on it.
//
// Unlike a column delete, this one is not guarded by a "still has cards" check.
// Deleting a board is an unambiguous statement about the whole workspace, and it
// is reached through MANAGE_TASKS; deleting a column is a layout change that
// happens to have contents in the way.
func (s *Service) DeleteBoard(ctx context.Context, boardIDRaw string) error {
	board, _, err := s.boardWithAccess(ctx, boardIDRaw, permissions.ViewTasks|permissions.ManageTasks)
	if err != nil {
		return err
	}
	if err := s.repo.DeleteBoard(ctx, board.ID); err != nil {
		return wrap(err, "failed to delete task board")
	}

	s.broadcast(ctx, board.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_BoardDeleted{BoardDeleted: &tasksv1.TaskBoardDeleted{
			GuildId: board.GuildID.String(),
			BoardId: board.ID.String(),
		}},
	})
	return nil
}

// ---------------------------------------------------------------------------
// Columns
// ---------------------------------------------------------------------------

// ListColumns returns a board's columns in order.
func (s *Service) ListColumns(ctx context.Context, boardIDRaw string) ([]*Column, error) {
	board, _, err := s.boardWithAccess(ctx, boardIDRaw, permissions.ViewTasks)
	if err != nil {
		return nil, err
	}
	columns, err := s.repo.ListColumns(ctx, board.ID)
	if err != nil {
		return nil, errors.Internal("failed to list task columns", err)
	}
	return columns, nil
}

// CreateColumn adds a column to a board.
func (s *Service) CreateColumn(ctx context.Context, boardIDRaw, name string, p Placement) (*Column, error) {
	board, _, err := s.boardWithAccess(ctx, boardIDRaw, permissions.ViewTasks|permissions.ManageTasks)
	if err != nil {
		return nil, err
	}
	name, err = requireText(name, "name", maxColumnName)
	if err != nil {
		return nil, err
	}

	existing, err := s.repo.ListColumns(ctx, board.ID)
	if err != nil {
		return nil, errors.Internal("failed to list task columns", err)
	}
	if len(existing) >= maxColumnsPerBoard {
		return nil, errors.BadRequest("board already has the maximum number of columns")
	}

	col, err := s.repo.CreateColumn(ctx, board.ID, name, p)
	if err != nil {
		return nil, wrap(err, "failed to create task column")
	}

	s.announceColumns(ctx, board.GuildID, board.ID)
	return col, nil
}

// UpdateColumn renames a column.
func (s *Service) UpdateColumn(ctx context.Context, columnIDRaw string, name *string) (*Column, error) {
	col, err := s.columnWithAccess(ctx, columnIDRaw, permissions.ViewTasks|permissions.ManageTasks)
	if err != nil {
		return nil, err
	}
	if name == nil {
		return col, nil
	}
	v, err := requireText(*name, "name", maxColumnName)
	if err != nil {
		return nil, err
	}

	updated, err := s.repo.RenameColumn(ctx, col.ID, v)
	if err != nil {
		return nil, wrap(err, "failed to update task column")
	}

	s.announceColumns(ctx, col.GuildID, col.BoardID)
	return updated, nil
}

// MoveColumn reorders a column within its board.
func (s *Service) MoveColumn(ctx context.Context, columnIDRaw string, p Placement) (*Column, error) {
	col, err := s.columnWithAccess(ctx, columnIDRaw, permissions.ViewTasks|permissions.ManageTasks)
	if err != nil {
		return nil, err
	}

	moved, err := s.repo.MoveColumn(ctx, col.ID, p)
	if err != nil {
		return nil, wrap(err, "failed to move task column")
	}

	s.announceColumns(ctx, col.GuildID, col.BoardID)
	return moved, nil
}

// DeleteColumn removes a column.
//
// moveCardsTo names where the column's cards go. Without it, a column that still
// holds cards is refused rather than emptied: the cards are somebody's work, and
// a layout change must not be able to destroy them. The destination must be
// another column of the same board; the cards are appended to its end in their
// existing order.
func (s *Service) DeleteColumn(ctx context.Context, columnIDRaw string, moveCardsToRaw *string) error {
	col, err := s.columnWithAccess(ctx, columnIDRaw, permissions.ViewTasks|permissions.ManageTasks)
	if err != nil {
		return err
	}

	var moveCardsTo *uuid.UUID
	if moveCardsToRaw != nil && *moveCardsToRaw != "" {
		id, err := parseUUID(*moveCardsToRaw, "move_cards_to")
		if err != nil {
			return err
		}
		moveCardsTo = &id
	}

	// A board with no columns has nowhere to put a card, so the last column of a
	// board cannot be removed; delete the board instead.
	columns, err := s.repo.ListColumns(ctx, col.BoardID)
	if err != nil {
		return errors.Internal("failed to list task columns", err)
	}
	if len(columns) <= 1 {
		return errors.BadRequest("a board must keep at least one column; delete the board instead")
	}

	if moveCardsTo == nil {
		n, err := s.repo.CountCardsInColumn(ctx, col.ID)
		if err != nil {
			return errors.Internal("failed to count task cards", err)
		}
		if n > 0 {
			return errors.Conflict("column still holds cards; name a column to move them to")
		}
	}

	moved, err := s.repo.DeleteColumn(ctx, col.ID, moveCardsTo)
	if err != nil {
		return wrap(err, "failed to delete task column")
	}

	// The cards moved out are announced individually, because a client tracking
	// cards by id needs to know each one's new column; the column list follows so
	// the lane itself disappears.
	for _, card := range moved {
		s.broadcast(ctx, col.GuildID, &tasksv1.TaskEvent{
			Payload: &tasksv1.TaskEvent_CardMoved{CardMoved: &tasksv1.TaskCardMoved{
				BoardId:      col.BoardID.String(),
				FromColumnId: col.ID.String(),
				Card:         toProtoCard(card),
			}},
		})
	}
	s.announceColumns(ctx, col.GuildID, col.BoardID)
	return nil
}

// ---------------------------------------------------------------------------
// Cards
// ---------------------------------------------------------------------------

// CreateCardInput is the service-level input to CreateCard.
type CreateCardInput struct {
	ColumnID    string
	Title       string
	Description string
	Priority    int16
	DueAt       *time.Time
	Labels      []string
	AssigneeIDs []string
	Placement   Placement
}

// CreateCard adds a card to a column.
//
// Assigning others at creation time is held to the same rule as assigning them
// later: it needs ASSIGN_TASKS. Naming only yourself does not, so the ordinary
// "add a task I am picking up" flow works on the default permission set.
func (s *Service) CreateCard(ctx context.Context, in CreateCardInput) (*Card, error) {
	col, err := s.columnWithAccess(ctx, in.ColumnID, permissions.ViewTasks|permissions.CreateTasks)
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	title, err := requireText(in.Title, "title", maxCardTitle)
	if err != nil {
		return nil, err
	}
	if len(in.Description) > maxCardDescription {
		return nil, errors.BadRequest("description is too long")
	}
	if err := validatePriority(in.Priority); err != nil {
		return nil, err
	}
	labels, err := validateLabels(in.Labels)
	if err != nil {
		return nil, err
	}
	assignees, err := s.resolveAssignees(ctx, col.GuildID, caller, in.AssigneeIDs)
	if err != nil {
		return nil, err
	}

	n, err := s.repo.CountCards(ctx, col.BoardID)
	if err != nil {
		return nil, errors.Internal("failed to count task cards", err)
	}
	if n >= maxCardsPerBoard {
		return nil, errors.BadRequest("board already has the maximum number of cards")
	}

	card, err := s.repo.CreateCard(ctx, CreateCardParams{
		ColumnID:    col.ID,
		Title:       title,
		Description: in.Description,
		Priority:    in.Priority,
		DueAt:       in.DueAt,
		Labels:      labels,
		Assignees:   assignees,
		CreatedBy:   caller,
		Placement:   in.Placement,
	})
	if err != nil {
		return nil, wrap(err, "failed to create task card")
	}

	s.broadcast(ctx, col.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_CardCreated{CardCreated: &tasksv1.TaskCardCreated{
			BoardId: card.BoardID.String(),
			Card:    toProtoCard(card),
		}},
	})
	return card, nil
}

// GetCard returns one card.
func (s *Service) GetCard(ctx context.Context, cardIDRaw string) (*Card, error) {
	card, _, err := s.cardWithAccess(ctx, cardIDRaw, permissions.ViewTasks)
	if err != nil {
		return nil, err
	}
	return card, nil
}

// UpdateCard edits a card's content.
//
// Editing your own card needs only VIEW_TASKS; editing anybody else's needs
// MANAGE_TASKS. "Own" means created it — not assigned to it. Assignment is
// something another member can do to you, so treating it as authorship would let
// anyone with ASSIGN_TASKS hand out edit rights over a card by naming its target.
func (s *Service) UpdateCard(ctx context.Context, cardIDRaw string, in UpdateCardParams) (*Card, error) {
	card, _, err := s.cardWithAccess(ctx, cardIDRaw, permissions.ViewTasks)
	if err != nil {
		return nil, err
	}
	if err := s.requireCardWrite(ctx, card); err != nil {
		return nil, err
	}

	if in.Title != nil {
		v, err := requireText(*in.Title, "title", maxCardTitle)
		if err != nil {
			return nil, err
		}
		in.Title = &v
	}
	if in.Description != nil && len(*in.Description) > maxCardDescription {
		return nil, errors.BadRequest("description is too long")
	}
	if in.Priority != nil {
		if err := validatePriority(*in.Priority); err != nil {
			return nil, err
		}
	}
	if in.Labels != nil {
		labels, err := validateLabels(*in.Labels)
		if err != nil {
			return nil, err
		}
		in.Labels = &labels
	}

	updated, err := s.repo.UpdateCard(ctx, card.ID, in)
	if err != nil {
		return nil, wrap(err, "failed to update task card")
	}

	s.broadcast(ctx, card.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_CardUpdated{CardUpdated: &tasksv1.TaskCardUpdated{
			BoardId: updated.BoardID.String(),
			Card:    toProtoCard(updated),
		}},
	})
	return updated, nil
}

// MoveCard moves a card to another column, or to another position within its
// own. It is gated like an edit: your own card needs only VIEW_TASKS, anyone
// else's needs MANAGE_TASKS.
func (s *Service) MoveCard(ctx context.Context, cardIDRaw, toColumnIDRaw string, p Placement) (*Card, error) {
	card, _, err := s.cardWithAccess(ctx, cardIDRaw, permissions.ViewTasks)
	if err != nil {
		return nil, err
	}
	if err := s.requireCardWrite(ctx, card); err != nil {
		return nil, err
	}
	toColumnID, err := parseUUID(toColumnIDRaw, "to_column_id")
	if err != nil {
		return nil, err
	}

	moved, from, err := s.repo.MoveCard(ctx, card.ID, toColumnID, p)
	if err != nil {
		return nil, wrap(err, "failed to move task card")
	}

	s.broadcast(ctx, card.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_CardMoved{CardMoved: &tasksv1.TaskCardMoved{
			BoardId:      moved.BoardID.String(),
			FromColumnId: from.String(),
			Card:         toProtoCard(moved),
		}},
	})
	return moved, nil
}

// DeleteCard removes a card. Your own card needs only VIEW_TASKS; anyone else's
// needs MANAGE_TASKS.
func (s *Service) DeleteCard(ctx context.Context, cardIDRaw string) error {
	card, _, err := s.cardWithAccess(ctx, cardIDRaw, permissions.ViewTasks)
	if err != nil {
		return err
	}
	if err := s.requireCardWrite(ctx, card); err != nil {
		return err
	}

	if err := s.repo.DeleteCard(ctx, card.ID); err != nil {
		return wrap(err, "failed to delete task card")
	}

	s.broadcast(ctx, card.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_CardDeleted{CardDeleted: &tasksv1.TaskCardDeleted{
			BoardId:  card.BoardID.String(),
			ColumnId: card.ColumnID.String(),
			CardId:   card.ID.String(),
		}},
	})
	return nil
}

// AssignCard adds assignees to a card.
//
// Two separate permissions apply and they are checked separately on purpose.
// Changing the card at all is the ordinary card-write rule (own card, or
// MANAGE_TASKS). Naming anybody other than yourself additionally needs
// ASSIGN_TASKS, because putting work on another person is a claim on their time
// rather than an edit to a document.
func (s *Service) AssignCard(ctx context.Context, cardIDRaw string, userIDsRaw []string) (*Card, error) {
	card, _, err := s.cardWithAccess(ctx, cardIDRaw, permissions.ViewTasks)
	if err != nil {
		return nil, err
	}
	if err := s.requireCardWrite(ctx, card); err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	userIDs, err := s.resolveAssignees(ctx, card.GuildID, caller, userIDsRaw)
	if err != nil {
		return nil, err
	}
	if len(userIDs) == 0 {
		return nil, errors.BadRequest("user_ids is required")
	}
	if len(card.Assignees)+len(userIDs) > maxAssigneesPerCard {
		return nil, errors.BadRequest("card already has the maximum number of assignees")
	}

	updated, err := s.repo.AssignCard(ctx, card.ID, card.GuildID, userIDs, caller)
	if err != nil {
		return nil, wrap(err, "failed to assign task card")
	}

	s.broadcast(ctx, card.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_CardUpdated{CardUpdated: &tasksv1.TaskCardUpdated{
			BoardId: updated.BoardID.String(),
			Card:    toProtoCard(updated),
		}},
	})
	return updated, nil
}

// UnassignCard removes assignees from a card.
//
// Dropping your own assignment is always allowed to anyone who can see the board:
// nobody should need a permission to say they are not working on something.
// Removing somebody else needs ASSIGN_TASKS and the card-write right, the same
// pair that adding them needed.
func (s *Service) UnassignCard(ctx context.Context, cardIDRaw string, userIDsRaw []string) (*Card, error) {
	card, _, err := s.cardWithAccess(ctx, cardIDRaw, permissions.ViewTasks)
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}

	userIDs, err := parseUUIDs(userIDsRaw, "user_ids")
	if err != nil {
		return nil, err
	}
	if len(userIDs) == 0 {
		return nil, errors.BadRequest("user_ids is required")
	}

	if others := excluding(userIDs, caller); len(others) > 0 {
		if err := s.requireCardWrite(ctx, card); err != nil {
			return nil, err
		}
		if err := s.requireGuild(ctx, card.GuildID, caller, permissions.AssignTasks); err != nil {
			return nil, err
		}
	}

	updated, err := s.repo.UnassignCard(ctx, card.ID, userIDs)
	if err != nil {
		return nil, wrap(err, "failed to unassign task card")
	}

	s.broadcast(ctx, card.GuildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_CardUpdated{CardUpdated: &tasksv1.TaskCardUpdated{
			BoardId: updated.BoardID.String(),
			Card:    toProtoCard(updated),
		}},
	})
	return updated, nil
}

// ---------------------------------------------------------------------------
// Authorization helpers
// ---------------------------------------------------------------------------

// boardWithAccess loads a board and enforces need against the caller's
// guild-wide permissions, returning the board and the caller's id.
func (s *Service) boardWithAccess(ctx context.Context, boardIDRaw string, need permissions.Bits) (*Board, uuid.UUID, error) {
	boardID, err := parseUUID(boardIDRaw, "board_id")
	if err != nil {
		return nil, uuid.Nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, uuid.Nil, err
	}
	board, err := s.repo.GetBoard(ctx, boardID)
	if err != nil {
		return nil, uuid.Nil, wrap(err, "failed to load task board")
	}
	if err := s.requireGuild(ctx, board.GuildID, caller, need); err != nil {
		return nil, uuid.Nil, err
	}
	return board, caller, nil
}

// columnWithAccess loads a column and enforces need against the caller's
// permissions in the column's guild.
func (s *Service) columnWithAccess(ctx context.Context, columnIDRaw string, need permissions.Bits) (*Column, error) {
	columnID, err := parseUUID(columnIDRaw, "column_id")
	if err != nil {
		return nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, err
	}
	col, err := s.repo.GetColumn(ctx, columnID)
	if err != nil {
		return nil, wrap(err, "failed to load task column")
	}
	if err := s.requireGuild(ctx, col.GuildID, caller, need); err != nil {
		return nil, err
	}
	return col, nil
}

// cardWithAccess loads a card and enforces need against the caller's permissions
// in the card's guild, returning the card and the caller's id.
func (s *Service) cardWithAccess(ctx context.Context, cardIDRaw string, need permissions.Bits) (*Card, uuid.UUID, error) {
	cardID, err := parseUUID(cardIDRaw, "card_id")
	if err != nil {
		return nil, uuid.Nil, err
	}
	caller, err := callerID(ctx)
	if err != nil {
		return nil, uuid.Nil, err
	}
	card, err := s.repo.GetCard(ctx, cardID)
	if err != nil {
		return nil, uuid.Nil, wrap(err, "failed to load task card")
	}
	if err := s.requireGuild(ctx, card.GuildID, caller, need); err != nil {
		return nil, uuid.Nil, err
	}
	return card, caller, nil
}

// requireGuild enforces need guild-wide through the installed checker, failing
// closed when there is none.
func (s *Service) requireGuild(ctx context.Context, guildID, userID uuid.UUID, need permissions.Bits) error {
	pc, err := s.checker()
	if err != nil {
		return err
	}
	return pc.RequireGuild(ctx, guildID, userID, need)
}

// requireCardWrite enforces the own-card rule: the member who created a card may
// always change it, and changing anybody else's needs MANAGE_TASKS.
//
// The caller is re-read from the context rather than passed in, so this cannot be
// invoked with the wrong identity by a caller that already had one to hand.
func (s *Service) requireCardWrite(ctx context.Context, card *Card) error {
	caller, err := callerID(ctx)
	if err != nil {
		return err
	}
	if card.CreatedBy == caller {
		return nil
	}
	return s.requireGuild(ctx, card.GuildID, caller, permissions.ManageTasks)
}

// resolveAssignees parses, de-duplicates and authorizes a list of assignee ids,
// and verifies every one of them is a member of the guild.
//
// Membership is checked against the database rather than taken from the request,
// because the request is exactly the thing that would name a non-member. The
// foreign key on task_card_assignees enforces the same rule at write time; this
// check exists to turn it into a message that names who was rejected.
func (s *Service) resolveAssignees(ctx context.Context, guildID, caller uuid.UUID, raw []string) ([]uuid.UUID, error) {
	ids, err := parseUUIDs(raw, "assignee_ids")
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > maxAssigneesPerCard {
		return nil, errors.BadRequest("too many assignees")
	}

	if others := excluding(ids, caller); len(others) > 0 {
		if err := s.requireGuild(ctx, guildID, caller, permissions.AssignTasks); err != nil {
			return nil, err
		}
	}

	missing, err := s.repo.NonMembers(ctx, guildID, ids)
	if err != nil {
		return nil, errors.Internal("failed to validate assignees", err)
	}
	if len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for _, id := range missing {
			names = append(names, id.String())
		}
		return nil, errors.BadRequest("not a member of this guild: " + strings.Join(names, ", "))
	}
	return ids, nil
}

// ---------------------------------------------------------------------------
// Events
// ---------------------------------------------------------------------------

// broadcast delivers ev to every member of the guild.
//
// The events Hub has no guild topic — it is keyed by channel id, because clients
// subscribe to the channels they can see — so a guild-scoped event is fanned out
// per member, the same workaround guilds.broadcastToGuild and
// roles.broadcastToGuild use. Replace all three once a guild topic exists.
//
// The fan-out is detached from the request context: it outlives the RPC, and
// inheriting a context cancelled when the handler returns would drop most events.
// It never fails the caller, whose mutation has already committed.
//
// Note that it fans out to every member, not only to those holding VIEW_TASKS.
// Per-recipient permission resolution would mean one checker round trip per
// member on every card drag, and a task board is not a secret from members of the
// guild it belongs to — VIEW_TASKS gates the API, and a client that cannot read
// the board has nothing to render the event into.
func (s *Service) broadcast(ctx context.Context, guildID uuid.UUID, ev *tasksv1.TaskEvent) {
	if s.events == nil {
		return
	}

	detached := context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(detached, 5*time.Second)
		defer cancel()

		ids, err := s.repo.ListGuildMemberIDs(ctx, guildID)
		if err != nil {
			return
		}
		for _, id := range ids {
			s.events.PublishToUser(ctx, id, ev)
		}
	}()
}

// announceColumns re-reads a board's columns and broadcasts the whole list.
//
// Every structural change to a board — create, rename, move, delete — announces
// the resulting list rather than a delta. Columns are few, one authoritative
// ordering is simpler for a client to apply than a stream of moves it has to
// reconcile, and it means a client that missed an event still converges on the
// next one.
func (s *Service) announceColumns(ctx context.Context, guildID, boardID uuid.UUID) {
	if s.events == nil {
		return
	}
	columns, err := s.repo.ListColumns(ctx, boardID)
	if err != nil {
		return
	}
	s.broadcast(ctx, guildID, &tasksv1.TaskEvent{
		Payload: &tasksv1.TaskEvent_ColumnsUpdated{ColumnsUpdated: &tasksv1.TaskColumnsUpdated{
			BoardId: boardID.String(),
			Columns: toProtoColumns(columns),
		}},
	})
}

// ---------------------------------------------------------------------------
// Parsing and validation
// ---------------------------------------------------------------------------

// callerID reads the authenticated user from the context. Every RPC in this
// package is authenticated, so an empty identity is Unauthorized rather than an
// anonymous read.
func callerID(ctx context.Context) (uuid.UUID, error) {
	raw := interceptor.GetUserID(ctx)
	if raw == "" {
		return uuid.Nil, errors.Unauthorized("user not authenticated")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid user id")
	}
	return id, nil
}

// parseUUID parses an id from the wire, naming the field in the error so a client
// with several ids in one request can tell which one was wrong.
func parseUUID(raw, field string) (uuid.UUID, error) {
	if raw == "" {
		return uuid.Nil, errors.BadRequest(field + " is required")
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, errors.BadRequest("invalid " + field)
	}
	return id, nil
}

// parseUUIDs parses a list of ids and removes duplicates, preserving order. A nil
// or empty input yields nil rather than an error; the caller decides whether an
// empty list is acceptable.
func parseUUIDs(raw []string, field string) ([]uuid.UUID, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[uuid.UUID]struct{}, len(raw))
	out := make([]uuid.UUID, 0, len(raw))
	for _, r := range raw {
		id, err := parseUUID(r, field)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// excluding returns the ids that are not self, used to decide whether an
// operation touches anybody but the caller.
func excluding(ids []uuid.UUID, self uuid.UUID) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if id != self {
			out = append(out, id)
		}
	}
	return out
}

// requireText trims a required free-text field and enforces its length,
// returning the trimmed value.
func requireText(v, field string, max int) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", errors.BadRequest(field + " is required")
	}
	if len(v) > max {
		return "", errors.BadRequest(field + " is too long")
	}
	return v, nil
}

// validatePriority rejects a priority outside the stored range.
func validatePriority(p int16) error {
	if p < 0 || p > maxPriority {
		return errors.BadRequest("invalid priority")
	}
	return nil
}

// validateLabels trims, de-duplicates and bounds a label set.
//
// The per-label length bound lives here rather than in the schema because a CHECK
// constraint may not contain a subquery or a set-returning function, so "every
// element is at most 32 characters" is not expressible in SQL. Migration 038 says
// the same thing from the other side.
func validateLabels(labels []string) ([]string, error) {
	out := make([]string, 0, len(labels))
	seen := make(map[string]struct{}, len(labels))
	for _, l := range labels {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if len(l) > maxLabelLength {
			return nil, errors.BadRequest("label is too long: " + l)
		}
		if _, dup := seen[l]; dup {
			continue
		}
		seen[l] = struct{}{}
		out = append(out, l)
	}
	if len(out) > maxLabels {
		return nil, errors.BadRequest("too many labels")
	}
	return out, nil
}

// wrap passes an AppError through untouched and turns anything else into an
// Internal carrying msg. Repository methods already return typed NotFound,
// Conflict and BadRequest errors for the cases a client can act on; re-wrapping
// those would flatten them all to Internal and hide the distinction.
func wrap(err error, msg string) error {
	var appErr *errors.AppError
	if stderrors.As(err, &appErr) {
		return err
	}
	return errors.Internal(msg, err)
}
