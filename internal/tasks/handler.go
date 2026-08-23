package tasks

import (
	"context"
	"time"

	tasksv1 "github.com/Alexander-D-Karpov/concord/api/gen/go/tasks/v1"
	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Handler is the TasksService gRPC server, a thin translation layer over the
// tasks Service. All authorization lives in the service.
type Handler struct {
	tasksv1.UnimplementedTasksServiceServer
	service *Service
}

// Compile-time proof that Handler implements every RPC. Without it a rename in
// the proto would only surface at server registration, at runtime.
var _ tasksv1.TasksServiceServer = (*Handler)(nil)

// NewHandler constructs the TasksService handler.
func NewHandler(service *Service) *Handler {
	return &Handler{service: service}
}

// ---------------------------------------------------------------------------
// Boards
// ---------------------------------------------------------------------------

// CreateBoard handles the CreateBoard RPC.
func (h *Handler) CreateBoard(ctx context.Context, req *tasksv1.CreateBoardRequest) (*tasksv1.TaskBoard, error) {
	board, err := h.service.CreateBoard(ctx, req.GuildId, req.Name, req.Description)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoBoard(board), nil
}

// GetBoard handles the GetBoard RPC, returning the board with its columns and
// cards.
func (h *Handler) GetBoard(ctx context.Context, req *tasksv1.GetBoardRequest) (*tasksv1.GetBoardResponse, error) {
	view, err := h.service.GetBoard(ctx, req.BoardId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &tasksv1.GetBoardResponse{
		Board:   toProtoBoard(view.Board),
		Columns: toProtoColumns(view.Columns),
		Cards:   toProtoCards(view.Cards),
	}, nil
}

// ListBoards handles the ListBoards RPC.
func (h *Handler) ListBoards(ctx context.Context, req *tasksv1.ListBoardsRequest) (*tasksv1.ListBoardsResponse, error) {
	boards, err := h.service.ListBoards(ctx, req.GuildId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	out := make([]*tasksv1.TaskBoard, 0, len(boards))
	for _, b := range boards {
		out = append(out, toProtoBoard(b))
	}
	return &tasksv1.ListBoardsResponse{Boards: out}, nil
}

// UpdateBoard handles the UpdateBoard RPC. Absent wrappers leave the field
// unchanged.
func (h *Handler) UpdateBoard(ctx context.Context, req *tasksv1.UpdateBoardRequest) (*tasksv1.TaskBoard, error) {
	board, err := h.service.UpdateBoard(ctx, req.BoardId, stringPtr(req.Name), stringPtr(req.Description))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoBoard(board), nil
}

// DeleteBoard handles the DeleteBoard RPC.
func (h *Handler) DeleteBoard(ctx context.Context, req *tasksv1.DeleteBoardRequest) (*tasksv1.EmptyResponse, error) {
	if err := h.service.DeleteBoard(ctx, req.BoardId); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &tasksv1.EmptyResponse{}, nil
}

// ---------------------------------------------------------------------------
// Columns
// ---------------------------------------------------------------------------

// ListColumns handles the ListColumns RPC.
func (h *Handler) ListColumns(ctx context.Context, req *tasksv1.ListColumnsRequest) (*tasksv1.ListColumnsResponse, error) {
	columns, err := h.service.ListColumns(ctx, req.BoardId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &tasksv1.ListColumnsResponse{Columns: toProtoColumns(columns)}, nil
}

// CreateColumn handles the CreateColumn RPC.
func (h *Handler) CreateColumn(ctx context.Context, req *tasksv1.CreateColumnRequest) (*tasksv1.TaskColumn, error) {
	p, err := placementFrom(req.AfterColumnId, "after_column_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	col, err := h.service.CreateColumn(ctx, req.BoardId, req.Name, p)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoColumn(col), nil
}

// UpdateColumn handles the UpdateColumn RPC.
func (h *Handler) UpdateColumn(ctx context.Context, req *tasksv1.UpdateColumnRequest) (*tasksv1.TaskColumn, error) {
	col, err := h.service.UpdateColumn(ctx, req.ColumnId, stringPtr(req.Name))
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoColumn(col), nil
}

// MoveColumn handles the MoveColumn RPC. Unlike CreateColumn, the anchor wrapper
// is required: a move has to say where to.
func (h *Handler) MoveColumn(ctx context.Context, req *tasksv1.MoveColumnRequest) (*tasksv1.TaskColumn, error) {
	if req.AfterColumnId == nil {
		return nil, errors.ToGRPCError(errors.BadRequest("after_column_id is required"))
	}
	p, err := placementFrom(req.AfterColumnId, "after_column_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	col, err := h.service.MoveColumn(ctx, req.ColumnId, p)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoColumn(col), nil
}

// DeleteColumn handles the DeleteColumn RPC.
func (h *Handler) DeleteColumn(ctx context.Context, req *tasksv1.DeleteColumnRequest) (*tasksv1.EmptyResponse, error) {
	if err := h.service.DeleteColumn(ctx, req.ColumnId, stringPtr(req.MoveCardsTo)); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &tasksv1.EmptyResponse{}, nil
}

// ---------------------------------------------------------------------------
// Cards
// ---------------------------------------------------------------------------

// CreateCard handles the CreateCard RPC.
func (h *Handler) CreateCard(ctx context.Context, req *tasksv1.CreateCardRequest) (*tasksv1.TaskCard, error) {
	p, err := placementFrom(req.AfterCardId, "after_card_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	card, err := h.service.CreateCard(ctx, CreateCardInput{
		ColumnID:    req.ColumnId,
		Title:       req.Title,
		Description: req.Description,
		Priority:    int16(req.Priority),
		DueAt:       timePtr(req.DueAt),
		Labels:      req.Labels,
		AssigneeIDs: req.AssigneeIds,
		Placement:   p,
	})
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoCard(card), nil
}

// GetCard handles the GetCard RPC.
func (h *Handler) GetCard(ctx context.Context, req *tasksv1.GetCardRequest) (*tasksv1.TaskCard, error) {
	card, err := h.service.GetCard(ctx, req.CardId)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoCard(card), nil
}

// UpdateCard handles the UpdateCard RPC. Absent wrappers leave a field unchanged;
// clear_due_at is the only way to remove a due date, because an absent timestamp
// already means "leave it alone".
func (h *Handler) UpdateCard(ctx context.Context, req *tasksv1.UpdateCardRequest) (*tasksv1.TaskCard, error) {
	in := UpdateCardParams{
		Title:       stringPtr(req.Title),
		Description: stringPtr(req.Description),
		DueAt:       timePtr(req.DueAt),
		ClearDueAt:  req.ClearDueAt,
	}
	if req.Priority != nil {
		p := int16(req.Priority.Value)
		in.Priority = &p
	}
	if req.Labels != nil {
		labels := req.Labels.Labels
		if labels == nil {
			labels = []string{}
		}
		in.Labels = &labels
	}

	card, err := h.service.UpdateCard(ctx, req.CardId, in)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoCard(card), nil
}

// MoveCard handles the MoveCard RPC.
func (h *Handler) MoveCard(ctx context.Context, req *tasksv1.MoveCardRequest) (*tasksv1.TaskCard, error) {
	p, err := placementFrom(req.AfterCardId, "after_card_id")
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	card, err := h.service.MoveCard(ctx, req.CardId, req.ToColumnId, p)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoCard(card), nil
}

// DeleteCard handles the DeleteCard RPC.
func (h *Handler) DeleteCard(ctx context.Context, req *tasksv1.DeleteCardRequest) (*tasksv1.EmptyResponse, error) {
	if err := h.service.DeleteCard(ctx, req.CardId); err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return &tasksv1.EmptyResponse{}, nil
}

// AssignCard handles the AssignCard RPC.
func (h *Handler) AssignCard(ctx context.Context, req *tasksv1.AssignCardRequest) (*tasksv1.TaskCard, error) {
	card, err := h.service.AssignCard(ctx, req.CardId, req.UserIds)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoCard(card), nil
}

// UnassignCard handles the UnassignCard RPC.
func (h *Handler) UnassignCard(ctx context.Context, req *tasksv1.UnassignCardRequest) (*tasksv1.TaskCard, error) {
	card, err := h.service.UnassignCard(ctx, req.CardId, req.UserIds)
	if err != nil {
		return nil, errors.ToGRPCError(err)
	}
	return toProtoCard(card), nil
}

// ---------------------------------------------------------------------------
// Wire conversion
// ---------------------------------------------------------------------------

// placementFrom reads an anchor wrapper into a Placement.
//
// The three states of the wrapper are the three placements, which is why it is a
// wrapper rather than a plain string: absent appends to the end, present-and-empty
// goes to the top, and present-with-an-id goes after that item. A plain string
// could not distinguish "no opinion" from "the very top", and picking either as
// the meaning of "" makes the other one unreachable.
func placementFrom(anchor *wrapperspb.StringValue, field string) (Placement, error) {
	if anchor == nil {
		return Placement{Mode: PlaceAtEnd}, nil
	}
	if anchor.Value == "" {
		return Placement{Mode: PlaceAtStart}, nil
	}
	id, err := parseUUID(anchor.Value, field)
	if err != nil {
		return Placement{}, err
	}
	return Placement{Mode: PlaceAfter, AfterID: id}, nil
}

// stringPtr unwraps an optional string, yielding nil for an absent wrapper.
func stringPtr(v *wrapperspb.StringValue) *string {
	if v == nil {
		return nil
	}
	s := v.Value
	return &s
}

// timePtr unwraps an optional timestamp, yielding nil for an absent one.
func timePtr(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}
	t := ts.AsTime()
	return &t
}

// toProtoBoard converts a domain Board to the wire type.
func toProtoBoard(b *Board) *tasksv1.TaskBoard {
	if b == nil {
		return nil
	}
	return &tasksv1.TaskBoard{
		Id:          b.ID.String(),
		GuildId:     b.GuildID.String(),
		Name:        b.Name,
		Description: b.Description,
		CreatedBy:   b.CreatedBy.String(),
		CreatedAt:   timestamppb.New(b.CreatedAt),
		UpdatedAt:   timestamppb.New(b.UpdatedAt),
	}
}

// toProtoColumn converts a domain Column to the wire type.
func toProtoColumn(c *Column) *tasksv1.TaskColumn {
	if c == nil {
		return nil
	}
	return &tasksv1.TaskColumn{
		Id:        c.ID.String(),
		BoardId:   c.BoardID.String(),
		Name:      c.Name,
		Rank:      c.Rank,
		CreatedAt: timestamppb.New(c.CreatedAt),
		UpdatedAt: timestamppb.New(c.UpdatedAt),
	}
}

// toProtoColumns maps a slice of columns, preserving order. It always returns a
// non-nil slice so an empty board serializes as [] rather than null.
func toProtoColumns(columns []*Column) []*tasksv1.TaskColumn {
	out := make([]*tasksv1.TaskColumn, 0, len(columns))
	for _, c := range columns {
		out = append(out, toProtoColumn(c))
	}
	return out
}

// toProtoCard converts a domain Card to the wire type.
//
// Every field is populated deliberately: a card returned with a field silently
// left at its zero value is indistinguishable from a card whose field really is
// empty, and clients then render stale data with no error anywhere. Any field
// added to Card must be added here too.
func toProtoCard(c *Card) *tasksv1.TaskCard {
	if c == nil {
		return nil
	}
	card := &tasksv1.TaskCard{
		Id:          c.ID.String(),
		BoardId:     c.BoardID.String(),
		GuildId:     c.GuildID.String(),
		ColumnId:    c.ColumnID.String(),
		Rank:        c.Rank,
		Title:       c.Title,
		Description: c.Description,
		Priority:    tasksv1.TaskPriority(c.Priority),
		Labels:      append([]string{}, c.Labels...),
		AssigneeIds: uuidStrings(c.Assignees),
		CreatedBy:   c.CreatedBy.String(),
		CreatedAt:   timestamppb.New(c.CreatedAt),
		UpdatedAt:   timestamppb.New(c.UpdatedAt),
	}
	if c.DueAt != nil {
		card.DueAt = timestamppb.New(*c.DueAt)
	}
	return card
}

// toProtoCards maps a slice of cards, preserving order.
func toProtoCards(cards []*Card) []*tasksv1.TaskCard {
	out := make([]*tasksv1.TaskCard, 0, len(cards))
	for _, c := range cards {
		out = append(out, toProtoCard(c))
	}
	return out
}

// uuidStrings renders a list of ids, always non-nil so an unassigned card
// serializes as [] rather than null.
func uuidStrings(ids []uuid.UUID) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, id.String())
	}
	return out
}
