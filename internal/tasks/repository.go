package tasks

import (
	"context"
	stderrors "errors"
	"strings"
	"time"

	"github.com/Alexander-D-Karpov/concord/internal/common/errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Board is a Kanban board. Boards belong to a guild and are the unit clients
// open; columns and cards hang off them.
type Board struct {
	ID          uuid.UUID
	GuildID     uuid.UUID
	Name        string
	Description string
	CreatedBy   uuid.UUID
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Column is one ordered lane of a board.
//
// GuildID is not a column of task_columns; it is joined in from the owning board
// on every read. Carrying it means a permission decision about a column needs one
// query rather than two, and the two can never disagree because there is only one
// stored copy.
//
// Rank orders the column within its board. It is opaque: compare it, never
// compute with it. See rank.go.
type Column struct {
	ID        uuid.UUID
	BoardID   uuid.UUID
	GuildID   uuid.UUID
	Name      string
	Rank      string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Card is one task. Rank orders it within its column, with the same opacity
// caveat as Column.Rank.
//
// Assignees is loaded on every read rather than lazily: a card is never rendered
// without it, and a card returned with an unloaded assignee list would be
// indistinguishable from a card with nobody on it.
type Card struct {
	ID          uuid.UUID
	BoardID     uuid.UUID
	GuildID     uuid.UUID
	ColumnID    uuid.UUID
	Rank        string
	Title       string
	Description string
	Priority    int16
	DueAt       *time.Time
	Labels      []string
	Assignees   []uuid.UUID
	CreatedBy   uuid.UUID
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// PlacementMode says how a Placement is to be interpreted.
type PlacementMode int

const (
	// PlaceAtEnd appends after everything already in the container. It is the
	// zero value because that is what "add a card" means when nobody says
	// otherwise, and because a caller who forgets to set a mode should get the
	// harmless answer rather than a silent jump to the top of somebody's board.
	PlaceAtEnd PlacementMode = iota
	// PlaceAtStart puts the item before everything else.
	PlaceAtStart
	// PlaceAfter puts the item immediately after AfterID.
	PlaceAfter
)

// Placement names where within its container an item is inserted or moved to.
//
// Only the preceding sibling is ever named. The following one is derived by the
// repository under the container lock, so a client working from a board that is
// a few seconds stale cannot ask for a slot "between A and B" that no longer
// exists — it asks for "after A", which is always answerable.
type Placement struct {
	Mode    PlacementMode
	AfterID uuid.UUID
}

// Repository owns the task_boards, task_columns, task_cards and
// task_card_assignees tables.
//
// It is deliberately uncached. A board is a live shared workspace whose whole
// point is that two people see the same thing while they drag cards around;
// serving it from a five-minute cache would show one of them a card in a column
// it left minutes ago.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository builds a tasks Repository over pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// DefaultColumnNames are the lanes a new board starts with, in order. A board
// created empty is a board nobody can use until they have built the same five
// columns by hand.
var DefaultColumnNames = []string{"Backlog", "To Do", "In Progress", "Review", "Done"}

// uniqueViolation is the Postgres SQLSTATE for a unique-constraint breach.
const uniqueViolation = "23505"

// foreignKeyViolation is the Postgres SQLSTATE for a foreign-key breach. It is
// how the guild-membership requirement on an assignee surfaces if a member is
// removed between validation and insert.
const foreignKeyViolation = "23503"

// ---------------------------------------------------------------------------
// Row scanning
// ---------------------------------------------------------------------------

// rowScanner is satisfied by both pgx.Row and pgx.Rows, so one scan helper serves
// single-row and multi-row queries.
type rowScanner interface {
	Scan(dest ...any) error
}

// boardColumns is the shared SELECT list for a board row.
const boardColumns = `
	b.id, b.guild_id, b.name, b.description, b.created_by, b.created_at, b.updated_at
`

// scanBoard reads one row selected with boardColumns.
func scanBoard(row rowScanner) (*Board, error) {
	b := &Board{}
	if err := row.Scan(&b.ID, &b.GuildID, &b.Name, &b.Description,
		&b.CreatedBy, &b.CreatedAt, &b.UpdatedAt); err != nil {
		return nil, err
	}
	return b, nil
}

// columnSelect is the shared SELECT list and FROM clause for a column row. The
// join to task_boards exists only to supply Column.GuildID.
const columnSelect = `
	SELECT c.id, c.board_id, b.guild_id, c.name, c.rank, c.created_at, c.updated_at
	FROM task_columns c
	JOIN task_boards b ON b.id = c.board_id
`

// scanColumn reads one row selected with columnSelect.
func scanColumn(row rowScanner) (*Column, error) {
	c := &Column{}
	if err := row.Scan(&c.ID, &c.BoardID, &c.GuildID, &c.Name, &c.Rank,
		&c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	return c, nil
}

// cardColumnsTemplate is the shared SELECT list for a card. {a} is the table
// alias, substituted by cardColumnsFor.
//
// The assignees arrive as a correlated ARRAY subquery rather than a join. A join
// would multiply the card row once per assignee and force every caller to
// de-duplicate — including the board read, which returns hundreds of cards.
const cardColumnsTemplate = `
	{a}.id, {a}.board_id, {a}.guild_id, {a}.column_id, {a}.rank,
	{a}.title, {a}.description, {a}.priority, {a}.due_at, {a}.labels,
	{a}.created_by, {a}.created_at, {a}.updated_at,
	ARRAY(SELECT ta.user_id FROM task_card_assignees ta
	      WHERE ta.card_id = {a}.id ORDER BY ta.user_id)
`

// cardColumnsFor renders the card SELECT list for a table alias.
func cardColumnsFor(alias string) string {
	return strings.ReplaceAll(cardColumnsTemplate, "{a}", alias)
}

// scanCard reads one row selected with cardColumnsFor.
func scanCard(row rowScanner) (*Card, error) {
	c := &Card{}
	if err := row.Scan(&c.ID, &c.BoardID, &c.GuildID, &c.ColumnID, &c.Rank,
		&c.Title, &c.Description, &c.Priority, &c.DueAt, &c.Labels,
		&c.CreatedBy, &c.CreatedAt, &c.UpdatedAt, &c.Assignees); err != nil {
		return nil, err
	}
	return c, nil
}

// ---------------------------------------------------------------------------
// Containers
// ---------------------------------------------------------------------------

// container describes one of the two ranked collections in this schema: cards
// within a column, and columns within a board.
//
// Every field is a compile-time constant chosen from the two values below and
// never derived from client input, so interpolating them into SQL carries no
// injection risk. The alternative — writing each of the placement, neighbour and
// rebalance queries twice — is where the two orderings would drift apart.
type container struct {
	table      string // table holding the ranked rows
	parentCol  string // column of table naming the container
	lockTable  string // table whose row is locked to serialize placement
	uniqueName string // name of the deferrable (parent, rank) unique constraint
}

var (
	// cardsIn is the container of cards inside one column.
	cardsIn = container{
		table:      "task_cards",
		parentCol:  "column_id",
		lockTable:  "task_columns",
		uniqueName: "task_cards_rank_uniq",
	}
	// columnsIn is the container of columns inside one board.
	columnsIn = container{
		table:      "task_columns",
		parentCol:  "board_id",
		lockTable:  "task_boards",
		uniqueName: "task_columns_rank_uniq",
	}
)

// lockContainer takes a row-level exclusive lock on the container's parent row
// and reports NotFound if it is gone.
//
// This lock is the entire concurrency story for ordering, so it is worth being
// precise about what it buys. Every insert into and move within a container goes
// through it, so the read of the neighbouring ranks and the write of the new rank
// happen with nobody else placing anything in the same container. Two clients
// dragging cards into one column therefore serialize into two consecutive
// placements, each computed against what the other actually did — instead of both
// computing against the same pre-drag state and producing two cards claiming the
// same slot.
//
// Cards in *other* columns are untouched and unblocked: the lock is per container,
// not per board.
//
// # Lock ordering
//
// Callers must acquire container locks before item row locks, and must acquire
// multiple locks of the same kind in ascending id order. DeleteColumn is the only
// operation that holds two container locks; MoveCard holds one container lock and
// one card lock. Keeping to that order is what makes a deadlock between them
// impossible rather than merely unlikely.
func lockContainer(ctx context.Context, tx pgx.Tx, c container, parentID uuid.UUID) error {
	var id uuid.UUID
	err := tx.QueryRow(ctx,
		`SELECT id FROM `+c.lockTable+` WHERE id = $1 FOR UPDATE`, parentID).Scan(&id)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return errors.NotFound(c.lockTable + " not found")
	}
	return err
}

// neighborRanks returns the ranks bracketing placement p within a container,
// where an empty string means "no neighbour on that side".
//
// exclude names an item whose own rank must be ignored — the card being moved.
// Without it, moving a card one slot down would measure the gap against the
// card's current position and generate a rank that leaves it where it was.
// uuid.Nil excludes nothing.
//
// It must be called with the container lock held; the ranks it returns are only
// meaningful for as long as nobody else can insert between them.
func neighborRanks(
	ctx context.Context,
	tx pgx.Tx,
	c container,
	parentID uuid.UUID,
	p Placement,
	exclude uuid.UUID,
) (prev, next string, err error) {
	switch p.Mode {
	case PlaceAtEnd:
		err = tx.QueryRow(ctx,
			`SELECT rank FROM `+c.table+` WHERE `+c.parentCol+` = $1 AND id <> $2
			 ORDER BY rank DESC LIMIT 1`, parentID, exclude).Scan(&prev)
		if stderrors.Is(err, pgx.ErrNoRows) {
			return "", "", nil // empty container
		}
		return prev, "", err

	case PlaceAtStart:
		err = tx.QueryRow(ctx,
			`SELECT rank FROM `+c.table+` WHERE `+c.parentCol+` = $1 AND id <> $2
			 ORDER BY rank ASC LIMIT 1`, parentID, exclude).Scan(&next)
		if stderrors.Is(err, pgx.ErrNoRows) {
			return "", "", nil
		}
		return "", next, err

	case PlaceAfter:
		if p.AfterID == exclude {
			return "", "", errors.BadRequest("cannot place an item after itself")
		}
		err = tx.QueryRow(ctx,
			`SELECT rank FROM `+c.table+` WHERE `+c.parentCol+` = $1 AND id = $2`,
			parentID, p.AfterID).Scan(&prev)
		if stderrors.Is(err, pgx.ErrNoRows) {
			// The anchor exists on the client's copy of the board but not here,
			// or not in this container. Refusing is deliberate: the alternative
			// is silently dropping the item somewhere the user did not point at,
			// which looks like the board reordering itself.
			return "", "", errors.Conflict("the item to place after is no longer in this container")
		}
		if err != nil {
			return "", "", err
		}
		err = tx.QueryRow(ctx,
			`SELECT rank FROM `+c.table+`
			 WHERE `+c.parentCol+` = $1 AND rank > $2 AND id <> $3
			 ORDER BY rank ASC LIMIT 1`, parentID, prev, exclude).Scan(&next)
		if stderrors.Is(err, pgx.ErrNoRows) {
			return prev, "", nil
		}
		return prev, next, err

	default:
		return "", "", errors.BadRequest("invalid placement")
	}
}

// place returns the rank an item should be given to satisfy p, rebalancing the
// container first if the natural answer would be too long.
//
// The rebalance is why this can be a single generation attempt in the common
// case and still never fail on a long-lived board. Repeatedly dropping cards into
// the same gap lengthens ranks by about a character every six drops; when that
// finally bumps into maxRankLen, the container is renumbered onto short,
// evenly-spaced ranks and the placement is recomputed. That renumber is the one
// O(n) write in this package, it happens inside the same transaction and under
// the same lock as the move that triggered it, and it is unreachable for any
// board a human has actually built.
//
// The container lock must already be held.
func place(
	ctx context.Context,
	tx pgx.Tx,
	c container,
	parentID uuid.UUID,
	p Placement,
	exclude uuid.UUID,
) (string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		prev, next, err := neighborRanks(ctx, tx, c, parentID, p, exclude)
		if err != nil {
			return "", err
		}

		rank, err := rankBetween(prev, next)
		if err == nil {
			return rank, nil
		}
		if attempt > 0 {
			return "", errors.Internal("failed to order task item", err)
		}
		if err := rebalance(ctx, tx, c, parentID); err != nil {
			return "", err
		}
	}
	return "", errors.Internal("failed to order task item", nil)
}

// rebalance rewrites every rank in a container onto short, evenly-spaced values,
// preserving the current order.
//
// The (parent, rank) unique constraint has to be deferred for the duration:
// Postgres checks it row by row, and a renumber necessarily passes through
// intermediate states where a row being moved down collides with one not yet
// moved. The final state is unique, which is what deferral checks. Deferral lasts
// to the end of the transaction, so ordinary writes in the same transaction are
// still constrained — just at commit rather than at the statement.
func rebalance(ctx context.Context, tx pgx.Tx, c container, parentID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SET CONSTRAINTS `+c.uniqueName+` DEFERRED`); err != nil {
		return err
	}

	rows, err := tx.Query(ctx,
		`SELECT id FROM `+c.table+` WHERE `+c.parentCol+` = $1 ORDER BY rank ASC, id ASC`, parentID)
	if err != nil {
		return err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	ranks, err := rankSpread(len(ids))
	if err != nil {
		return errors.Internal("failed to rebalance task ordering", err)
	}

	_, err = tx.Exec(ctx,
		`UPDATE `+c.table+` AS t SET rank = v.rank
		 FROM unnest($1::uuid[], $2::text[]) AS v(id, rank)
		 WHERE t.id = v.id`, ids, ranks)
	return err
}

// appendRanks returns n ascending ranks that all sort after last (which may be
// empty for an empty container), for moving a batch of items to the end of one.
func appendRanks(last string, n int) ([]string, error) {
	out := make([]string, 0, n)
	prev := last
	for i := 0; i < n; i++ {
		r, err := rankAfter(prev)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
		prev = r
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Boards
// ---------------------------------------------------------------------------

// CreateBoard inserts a board together with its default columns, in one
// transaction, and returns both.
//
// The columns are not optional decoration and that is why they share the
// transaction: a board with no columns has nowhere to put a card, so a board that
// briefly existed without them is a board the very next request would fail
// against. Their ranks are spread rather than chained so the gaps between them
// start wide.
func (r *Repository) CreateBoard(ctx context.Context, b *Board, columnNames []string) (*Board, []*Column, error) {
	if b.ID == uuid.Nil {
		b.ID = uuid.New()
	}

	ranks, err := rankSpread(len(columnNames))
	if err != nil {
		return nil, nil, errors.Internal("failed to order default task columns", err)
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := tx.QueryRow(ctx, `
		INSERT INTO task_boards (id, guild_id, name, description, created_by)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING created_at, updated_at
	`, b.ID, b.GuildID, b.Name, b.Description, b.CreatedBy).Scan(&b.CreatedAt, &b.UpdatedAt); err != nil {
		return nil, nil, err
	}

	columns := make([]*Column, 0, len(columnNames))
	for i, name := range columnNames {
		col := &Column{ID: uuid.New(), BoardID: b.ID, GuildID: b.GuildID, Name: name, Rank: ranks[i]}
		if err := tx.QueryRow(ctx, `
			INSERT INTO task_columns (id, board_id, name, rank)
			VALUES ($1, $2, $3, $4)
			RETURNING created_at, updated_at
		`, col.ID, col.BoardID, col.Name, col.Rank).Scan(&col.CreatedAt, &col.UpdatedAt); err != nil {
			return nil, nil, err
		}
		columns = append(columns, col)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return b, columns, nil
}

// GetBoard returns a board by id, or NotFound.
func (r *Repository) GetBoard(ctx context.Context, id uuid.UUID) (*Board, error) {
	b, err := scanBoard(r.pool.QueryRow(ctx,
		`SELECT `+boardColumns+` FROM task_boards b WHERE b.id = $1`, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task board not found")
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// ListBoards returns a guild's boards, oldest first, which is the order they
// were created in and therefore the order a sidebar should show them.
func (r *Repository) ListBoards(ctx context.Context, guildID uuid.UUID) ([]*Board, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT `+boardColumns+` FROM task_boards b WHERE b.guild_id = $1
		 ORDER BY b.created_at ASC, b.id ASC`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	boards := make([]*Board, 0)
	for rows.Next() {
		b, err := scanBoard(rows)
		if err != nil {
			return nil, err
		}
		boards = append(boards, b)
	}
	return boards, rows.Err()
}

// UpdateBoard writes the mutable board fields, leaving a nil argument unchanged,
// and returns the board as stored.
func (r *Repository) UpdateBoard(ctx context.Context, id uuid.UUID, name, description *string) (*Board, error) {
	b, err := scanBoard(r.pool.QueryRow(ctx, `
		UPDATE task_boards b SET
			name = COALESCE($2, b.name),
			description = COALESCE($3, b.description),
			updated_at = NOW()
		WHERE b.id = $1
		RETURNING `+boardColumns+`
	`, id, name, description))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task board not found")
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

// DeleteBoard removes a board and everything under it.
//
// This is a hard delete, unlike guilds and channels which are soft-deleted. Those
// are soft-deleted because their ids are referenced from places that outlive them
// (messages, tokens, read state); nothing outside these four tables references a
// board, so keeping a tombstone would only mean every read carrying a
// deleted_at IS NULL filter forever.
func (r *Repository) DeleteBoard(ctx context.Context, id uuid.UUID) error {
	result, err := r.pool.Exec(ctx, `DELETE FROM task_boards WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("task board not found")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Columns
// ---------------------------------------------------------------------------

// GetColumn returns one column, with its guild joined in, or NotFound.
func (r *Repository) GetColumn(ctx context.Context, id uuid.UUID) (*Column, error) {
	c, err := scanColumn(r.pool.QueryRow(ctx, columnSelect+` WHERE c.id = $1`, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task column not found")
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// ListColumns returns a board's columns in rank order. The id tiebreak keeps the
// result deterministic even if two ranks ever managed to collide, so a board with
// damaged data renders consistently rather than differently on each read.
func (r *Repository) ListColumns(ctx context.Context, boardID uuid.UUID) ([]*Column, error) {
	rows, err := r.pool.Query(ctx, columnSelect+`
		WHERE c.board_id = $1 ORDER BY c.rank ASC, c.id ASC`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns := make([]*Column, 0)
	for rows.Next() {
		c, err := scanColumn(rows)
		if err != nil {
			return nil, err
		}
		columns = append(columns, c)
	}
	return columns, rows.Err()
}

// CreateColumn inserts a column at the requested place in its board.
func (r *Repository) CreateColumn(ctx context.Context, boardID uuid.UUID, name string, p Placement) (*Column, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockContainer(ctx, tx, columnsIn, boardID); err != nil {
		if errors.IsNotFound(err) {
			return nil, errors.NotFound("task board not found")
		}
		return nil, err
	}

	rank, err := place(ctx, tx, columnsIn, boardID, p, uuid.Nil)
	if err != nil {
		return nil, err
	}

	col := &Column{ID: uuid.New(), BoardID: boardID, Name: name, Rank: rank}
	if err := tx.QueryRow(ctx, `
		INSERT INTO task_columns (id, board_id, name, rank)
		VALUES ($1, $2, $3, $4)
		RETURNING created_at, updated_at
	`, col.ID, col.BoardID, col.Name, col.Rank).Scan(&col.CreatedAt, &col.UpdatedAt); err != nil {
		return nil, mapRankConflict(err)
	}

	var guildID uuid.UUID
	if err := tx.QueryRow(ctx,
		`SELECT guild_id FROM task_boards WHERE id = $1`, boardID).Scan(&guildID); err != nil {
		return nil, err
	}
	col.GuildID = guildID

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return col, nil
}

// RenameColumn writes a column's name and returns the stored row.
func (r *Repository) RenameColumn(ctx context.Context, id uuid.UUID, name string) (*Column, error) {
	result, err := r.pool.Exec(ctx,
		`UPDATE task_columns SET name = $2, updated_at = NOW() WHERE id = $1`, id, name)
	if err != nil {
		return nil, err
	}
	if result.RowsAffected() == 0 {
		return nil, errors.NotFound("task column not found")
	}
	return r.GetColumn(ctx, id)
}

// MoveColumn re-ranks a column within its board and returns it.
func (r *Repository) MoveColumn(ctx context.Context, id uuid.UUID, p Placement) (*Column, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var boardID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT board_id FROM task_columns WHERE id = $1`, id).Scan(&boardID)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task column not found")
	}
	if err != nil {
		return nil, err
	}

	// Container lock first, then the row being moved — see lockContainer.
	if err := lockContainer(ctx, tx, columnsIn, boardID); err != nil {
		return nil, err
	}
	var locked uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM task_columns WHERE id = $1 FOR UPDATE`, id).Scan(&locked)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task column not found")
	}
	if err != nil {
		return nil, err
	}

	rank, err := place(ctx, tx, columnsIn, boardID, p, id)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE task_columns SET rank = $2, updated_at = NOW() WHERE id = $1`, id, rank); err != nil {
		return nil, mapRankConflict(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return r.GetColumn(ctx, id)
}

// CountCardsInColumn returns how many cards sit in a column, used to reject a
// destructive column delete before attempting it.
func (r *Repository) CountCardsInColumn(ctx context.Context, columnID uuid.UUID) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM task_cards WHERE column_id = $1`, columnID).Scan(&n)
	return n, err
}

// DeleteColumn removes a column, first appending its cards to moveCardsTo when
// one is named. It returns the moved cards so the caller can announce each one.
//
// A nil moveCardsTo deletes only an empty column; a column with cards in it is
// refused. Cards are work somebody did, and losing them as a side effect of a
// layout change is not a recoverable mistake — so the destructive reading of
// "delete this column" has to be asked for explicitly, and even then it is a move
// rather than a delete. The foreign key on task_cards.column_id enforces the same
// rule underneath, so a future code path cannot orphan cards by forgetting this.
//
// Both column rows are locked, in ascending id order, before any card is touched.
// That ordering is what stops this deadlocking against a concurrent MoveCard,
// which takes its destination column lock before the card it is moving.
func (r *Repository) DeleteColumn(ctx context.Context, id uuid.UUID, moveCardsTo *uuid.UUID) ([]*Card, error) {
	if moveCardsTo != nil && *moveCardsTo == id {
		return nil, errors.BadRequest("cannot move a column's cards into itself")
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var boardID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT board_id FROM task_columns WHERE id = $1`, id).Scan(&boardID)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task column not found")
	}
	if err != nil {
		return nil, err
	}

	locks := []uuid.UUID{id}
	if moveCardsTo != nil {
		locks = append(locks, *moveCardsTo)
		if locks[0].String() > locks[1].String() {
			locks[0], locks[1] = locks[1], locks[0]
		}
	}
	for _, l := range locks {
		if err := lockContainer(ctx, tx, cardsIn, l); err != nil {
			if errors.IsNotFound(err) {
				return nil, errors.NotFound("task column not found")
			}
			return nil, err
		}
	}

	var moved []*Card
	if moveCardsTo != nil {
		var destBoard uuid.UUID
		if err := tx.QueryRow(ctx,
			`SELECT board_id FROM task_columns WHERE id = $1`, *moveCardsTo).Scan(&destBoard); err != nil {
			if stderrors.Is(err, pgx.ErrNoRows) {
				return nil, errors.NotFound("destination task column not found")
			}
			return nil, err
		}
		if destBoard != boardID {
			return nil, errors.BadRequest("destination column belongs to a different board")
		}
		moved, err = moveAllCards(ctx, tx, id, *moveCardsTo)
		if err != nil {
			return nil, err
		}
	}

	result, err := tx.Exec(ctx, `DELETE FROM task_columns WHERE id = $1`, id)
	if err != nil {
		// The task_cards foreign key is DEFERRABLE INITIALLY DEFERRED, so a
		// non-empty column normally trips at commit rather than here; both paths
		// are mapped, because which one fires depends on constraint state the
		// caller has no reason to reason about.
		return nil, mapColumnInUse(err)
	}
	if result.RowsAffected() == 0 {
		return nil, errors.NotFound("task column not found")
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, mapColumnInUse(err)
	}
	return moved, nil
}

// moveAllCards appends every card of src to the end of dst, preserving their
// relative order, and returns them as stored. It assumes both column locks are
// held.
func moveAllCards(ctx context.Context, tx pgx.Tx, src, dst uuid.UUID) ([]*Card, error) {
	rows, err := tx.Query(ctx,
		`SELECT id FROM task_cards WHERE column_id = $1 ORDER BY rank ASC, id ASC`, src)
	if err != nil {
		return nil, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var cardID uuid.UUID
		if err := rows.Scan(&cardID); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, cardID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	ranks, err := appendRanksAfterTail(ctx, tx, dst, len(ids))
	if err != nil {
		return nil, err
	}

	moved := make([]*Card, 0, len(ids))
	for i, cardID := range ids {
		card, err := scanCard(tx.QueryRow(ctx, `
			UPDATE task_cards SET column_id = $2, rank = $3, updated_at = NOW()
			WHERE id = $1
			RETURNING `+cardColumnsFor("task_cards"), cardID, dst, ranks[i]))
		if err != nil {
			return nil, mapRankConflict(err)
		}
		moved = append(moved, card)
	}
	return moved, nil
}

// appendRanksAfterTail generates n ranks that follow everything currently in a
// column, rebalancing the column once if chaining ranks off its tail would
// overflow maxRankLen.
func appendRanksAfterTail(ctx context.Context, tx pgx.Tx, columnID uuid.UUID, n int) ([]string, error) {
	for attempt := 0; attempt < 2; attempt++ {
		var tail string
		err := tx.QueryRow(ctx,
			`SELECT rank FROM task_cards WHERE column_id = $1 ORDER BY rank DESC LIMIT 1`,
			columnID).Scan(&tail)
		if err != nil && !stderrors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}

		ranks, err := appendRanks(tail, n)
		if err == nil {
			return ranks, nil
		}
		if attempt > 0 {
			return nil, errors.Internal("failed to order moved task cards", err)
		}
		if err := rebalance(ctx, tx, cardsIn, columnID); err != nil {
			return nil, err
		}
	}
	return nil, errors.Internal("failed to order moved task cards", nil)
}

// ---------------------------------------------------------------------------
// Cards
// ---------------------------------------------------------------------------

// CreateCardParams is the input to CreateCard. ColumnID and Title are required;
// everything else is optional. Assignees must already have been validated as
// guild members — the repository re-checks against the database, but the caller
// owns the error message.
type CreateCardParams struct {
	ColumnID    uuid.UUID
	Title       string
	Description string
	Priority    int16
	DueAt       *time.Time
	Labels      []string
	Assignees   []uuid.UUID
	CreatedBy   uuid.UUID
	Placement   Placement
}

// CreateCard inserts a card at the requested place in its column, together with
// its assignees, in one transaction.
func (r *Repository) CreateCard(ctx context.Context, p CreateCardParams) (*Card, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockContainer(ctx, tx, cardsIn, p.ColumnID); err != nil {
		if errors.IsNotFound(err) {
			return nil, errors.NotFound("task column not found")
		}
		return nil, err
	}

	var boardID, guildID uuid.UUID
	if err := tx.QueryRow(ctx, `
		SELECT c.board_id, b.guild_id
		FROM task_columns c JOIN task_boards b ON b.id = c.board_id
		WHERE c.id = $1
	`, p.ColumnID).Scan(&boardID, &guildID); err != nil {
		return nil, err
	}

	rank, err := place(ctx, tx, cardsIn, p.ColumnID, p.Placement, uuid.Nil)
	if err != nil {
		return nil, err
	}

	cardID := uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_cards (
			id, board_id, guild_id, column_id, rank,
			title, description, priority, due_at, labels, created_by
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`, cardID, boardID, guildID, p.ColumnID, rank,
		p.Title, p.Description, p.Priority, p.DueAt, normalizeLabels(p.Labels), p.CreatedBy,
	); err != nil {
		return nil, mapRankConflict(err)
	}

	if err := addAssignees(ctx, tx, cardID, guildID, p.Assignees, p.CreatedBy); err != nil {
		return nil, err
	}

	card, err := readCard(ctx, tx, cardID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return card, nil
}

// GetCard returns one card with its assignees, or NotFound.
func (r *Repository) GetCard(ctx context.Context, id uuid.UUID) (*Card, error) {
	card, err := scanCard(r.pool.QueryRow(ctx,
		`SELECT `+cardColumnsFor("k")+` FROM task_cards k WHERE k.id = $1`, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task card not found")
	}
	if err != nil {
		return nil, err
	}
	return card, nil
}

// readCard is GetCard against an open transaction, so a write can return the row
// it just produced without a second round trip through the pool (which would not
// see the uncommitted write).
func readCard(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*Card, error) {
	card, err := scanCard(tx.QueryRow(ctx,
		`SELECT `+cardColumnsFor("k")+` FROM task_cards k WHERE k.id = $1`, id))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task card not found")
	}
	if err != nil {
		return nil, err
	}
	return card, nil
}

// ListCards returns every card on a board, ordered by column and then by rank —
// the order a client renders them in, so no client-side sort is needed.
//
// It is unpaginated on purpose: a board is loaded as a whole (a half-loaded board
// is a board with cards missing from lanes, which reads as data loss), and the
// service caps how many cards a board may hold instead.
func (r *Repository) ListCards(ctx context.Context, boardID uuid.UUID) ([]*Card, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT `+cardColumnsFor("k")+`
		FROM task_cards k
		JOIN task_columns c ON c.id = k.column_id
		WHERE k.board_id = $1
		ORDER BY c.rank ASC, c.id ASC, k.rank ASC, k.id ASC
	`, boardID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cards := make([]*Card, 0)
	for rows.Next() {
		card, err := scanCard(rows)
		if err != nil {
			return nil, err
		}
		cards = append(cards, card)
	}
	return cards, rows.Err()
}

// CountCards returns how many cards a board holds, for the per-board cap.
func (r *Repository) CountCards(ctx context.Context, boardID uuid.UUID) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM task_cards WHERE board_id = $1`, boardID).Scan(&n)
	return n, err
}

// UpdateCardParams is the input to UpdateCard. A nil field is left unchanged.
//
// ClearDueAt exists because *time.Time cannot express "set this to NULL": a nil
// DueAt already means "leave it alone". Labels is a pointer to a slice for the
// same reason — a nil slice means "no opinion", an empty non-nil one means
// "remove every label".
type UpdateCardParams struct {
	Title       *string
	Description *string
	Priority    *int16
	DueAt       *time.Time
	ClearDueAt  bool
	Labels      *[]string
}

// UpdateCard writes a card's content fields and returns the stored row. Position
// and assignees are not touched here; they have their own paths, because a
// content edit and a drag are separate user actions that different permissions
// gate.
func (r *Repository) UpdateCard(ctx context.Context, id uuid.UUID, p UpdateCardParams) (*Card, error) {
	var labels any
	if p.Labels != nil {
		labels = normalizeLabels(*p.Labels)
	}

	card, err := scanCard(r.pool.QueryRow(ctx, `
		UPDATE task_cards k SET
			title = COALESCE($2, k.title),
			description = COALESCE($3, k.description),
			priority = COALESCE($4, k.priority),
			due_at = CASE WHEN $5::boolean THEN NULL ELSE COALESCE($6::timestamptz, k.due_at) END,
			labels = COALESCE($7::text[], k.labels),
			updated_at = NOW()
		WHERE k.id = $1
		RETURNING `+cardColumnsFor("k"), id, p.Title, p.Description, p.Priority,
		p.ClearDueAt, p.DueAt, labels))
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, errors.NotFound("task card not found")
	}
	if err != nil {
		return nil, err
	}
	return card, nil
}

// MoveCard moves a card to toColumnID at the requested place, in one
// transaction, and returns the stored card along with the column it left.
//
// This is the operation the whole rank scheme exists for, so it is worth stating
// what it does and does not do. It writes exactly one row. It reads its
// neighbours and writes the new rank while holding the destination column's lock,
// so a simultaneous drag into the same column is placed after this one finishes
// and sees it. It touches no other card, so a simultaneous drag into a different
// column cannot interact with it at all. There is no renumber, no read-modify-
// write of a shared counter, and no window in which the board is in a state
// neither client asked for.
//
// The destination column must belong to the card's board; cards do not move
// between boards.
func (r *Repository) MoveCard(ctx context.Context, id, toColumnID uuid.UUID, p Placement) (*Card, uuid.UUID, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, uuid.Nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var boardID uuid.UUID
	err = tx.QueryRow(ctx, `SELECT board_id FROM task_cards WHERE id = $1`, id).Scan(&boardID)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, uuid.Nil, errors.NotFound("task card not found")
	}
	if err != nil {
		return nil, uuid.Nil, err
	}

	// Destination column lock before the card row lock — see lockContainer. The
	// board check runs against the locked row, so a column deleted concurrently
	// surfaces as NotFound rather than as a card filed under nothing.
	if err := lockContainer(ctx, tx, cardsIn, toColumnID); err != nil {
		if errors.IsNotFound(err) {
			return nil, uuid.Nil, errors.NotFound("task column not found")
		}
		return nil, uuid.Nil, err
	}
	var destBoard uuid.UUID
	if err := tx.QueryRow(ctx,
		`SELECT board_id FROM task_columns WHERE id = $1`, toColumnID).Scan(&destBoard); err != nil {
		return nil, uuid.Nil, err
	}
	if destBoard != boardID {
		return nil, uuid.Nil, errors.BadRequest("destination column belongs to a different board")
	}

	// Re-read the source under the card's own lock: it is what the move event
	// reports as from_column_id, and an unlocked read could name a column the
	// card had already left.
	var fromColumn uuid.UUID
	err = tx.QueryRow(ctx,
		`SELECT column_id FROM task_cards WHERE id = $1 FOR UPDATE`, id).Scan(&fromColumn)
	if stderrors.Is(err, pgx.ErrNoRows) {
		return nil, uuid.Nil, errors.NotFound("task card not found")
	}
	if err != nil {
		return nil, uuid.Nil, err
	}

	rank, err := place(ctx, tx, cardsIn, toColumnID, p, id)
	if err != nil {
		return nil, uuid.Nil, err
	}

	card, err := scanCard(tx.QueryRow(ctx, `
		UPDATE task_cards k SET column_id = $2, rank = $3, updated_at = NOW()
		WHERE k.id = $1
		RETURNING `+cardColumnsFor("k"), id, toColumnID, rank))
	if err != nil {
		return nil, uuid.Nil, mapRankConflict(err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, uuid.Nil, err
	}
	return card, fromColumn, nil
}

// DeleteCard removes a card and its assignments.
func (r *Repository) DeleteCard(ctx context.Context, id uuid.UUID) error {
	result, err := r.pool.Exec(ctx, `DELETE FROM task_cards WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if result.RowsAffected() == 0 {
		return errors.NotFound("task card not found")
	}
	return nil
}

// ---------------------------------------------------------------------------
// Assignees
// ---------------------------------------------------------------------------

// AssignCard adds assignees to a card and returns the card as stored. Re-adding
// somebody who is already assigned is a no-op rather than an error, so a retried
// request does not fail.
func (r *Repository) AssignCard(ctx context.Context, cardID, guildID uuid.UUID, userIDs []uuid.UUID, by uuid.UUID) (*Card, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := addAssignees(ctx, tx, cardID, guildID, userIDs, by); err != nil {
		return nil, err
	}
	card, err := readCard(ctx, tx, cardID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return card, nil
}

// UnassignCard removes assignees from a card and returns the card as stored.
// Removing somebody who is not assigned is a no-op.
func (r *Repository) UnassignCard(ctx context.Context, cardID uuid.UUID, userIDs []uuid.UUID) (*Card, error) {
	if len(userIDs) > 0 {
		if _, err := r.pool.Exec(ctx,
			`DELETE FROM task_card_assignees WHERE card_id = $1 AND user_id = ANY($2)`,
			cardID, userIDs); err != nil {
			return nil, err
		}
	}
	return r.GetCard(ctx, cardID)
}

// addAssignees inserts assignment rows inside an open transaction.
//
// The insert relies on task_card_assignees_member_fk to reject a non-member, so a
// user kicked between the service's validation and this write is caught rather
// than recorded. That is mapped back to a BadRequest because it is the caller's
// input that has become wrong, not the server that has failed.
func addAssignees(ctx context.Context, tx pgx.Tx, cardID, guildID uuid.UUID, userIDs []uuid.UUID, by uuid.UUID) error {
	if len(userIDs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO task_card_assignees (card_id, guild_id, user_id, assigned_by)
		SELECT $1, $2, u, $4 FROM unnest($3::uuid[]) AS u
		ON CONFLICT (card_id, user_id) DO NOTHING
	`, cardID, guildID, userIDs, by)
	var pgErr *pgconn.PgError
	if stderrors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation {
		return errors.BadRequest("every assignee must be a member of the guild")
	}
	return err
}

// NonMembers returns the subset of userIDs that are not members of guildID, so
// the service can name exactly who was rejected instead of failing the whole
// request with "someone is not a member".
func (r *Repository) NonMembers(ctx context.Context, guildID uuid.UUID, userIDs []uuid.UUID) ([]uuid.UUID, error) {
	if len(userIDs) == 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT u FROM unnest($2::uuid[]) AS u
		WHERE NOT EXISTS (
			SELECT 1 FROM guild_members gm WHERE gm.guild_id = $1 AND gm.user_id = u
		)
	`, guildID, userIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var missing []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		missing = append(missing, id)
	}
	return missing, rows.Err()
}

// ListGuildMemberIDs returns every member of a guild, for event fan-out. It reads
// the one column the fan-out needs rather than paging full member rows (and their
// presence join) into memory to throw all but the id away.
func (r *Repository) ListGuildMemberIDs(ctx context.Context, guildID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.pool.Query(ctx, `SELECT user_id FROM guild_members WHERE guild_id = $1`, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// normalizeLabels turns a nil slice into an empty one, because task_cards.labels
// is NOT NULL DEFAULT '{}' and a nil Go slice encodes as SQL NULL.
func normalizeLabels(labels []string) []string {
	if labels == nil {
		return []string{}
	}
	return labels
}

// mapRankConflict turns a rank uniqueness breach into a Conflict.
//
// It should be unreachable: every path that writes a rank holds the container
// lock, which is exactly what makes two writers unable to choose the same one.
// It is mapped anyway so that if the invariant is ever broken — a new code path
// that forgets the lock — the caller gets a retryable conflict instead of an
// opaque internal error, and the board is still not corrupted, because the
// constraint refused the duplicate.
func mapRankConflict(err error) error {
	var pgErr *pgconn.PgError
	if stderrors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
		return errors.Conflict("task ordering conflict, retry the move")
	}
	return err
}

// mapColumnInUse turns the task_cards.column_id foreign-key breach into the
// message the operator actually needs: the column still holds cards.
func mapColumnInUse(err error) error {
	var pgErr *pgconn.PgError
	if stderrors.As(err, &pgErr) && pgErr.Code == foreignKeyViolation &&
		strings.Contains(pgErr.ConstraintName, "task_cards_column_fk") {
		return errors.Conflict("column still holds cards; name a column to move them to")
	}
	return err
}
