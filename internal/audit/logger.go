package audit

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
)

// Event is a single audit record: who (UserID) did what (Action) to which
// resource (ResourceID/ResourceType), scoped to a guild, with optional request
// context and free-form Metadata. ID and Timestamp are auto-filled by Log when
// left zero.
//
// GuildID is persisted to — and read back from — the audit_log.room_id column.
// The column keeps its original name deliberately: renaming it would rewrite
// history rows written before guilds existed for no gain, and the column is a
// plain TEXT with no foreign key precisely so records outlive the thing they
// point at. Read "room_id" in this package as "the id of the scope this action
// happened in", which is now always a guild.
type Event struct {
	ID           uuid.UUID
	GuildID      string
	UserID       string
	Action       string
	ResourceID   string
	ResourceType string
	IPAddress    string
	UserAgent    string
	Metadata     map[string]interface{}
	Timestamp    time.Time
}

// Filter narrows a guild's audit trail. The zero value selects everything, and
// the set fields compose with AND.
//
// Before/After bound created_at exclusively. They exist because Offset alone is
// not a safe way to page a log that is still being written to: new rows land at
// the head and shift every later page. Pinning Before to the oldest entry
// already seen gives a stable window.
type Filter struct {
	// Action matches audit_log.action exactly; "" matches every action.
	Action string
	// ActorID matches audit_log.actor_id exactly; "" matches every actor.
	ActorID string
	// After, when non-nil, excludes entries at or before this time.
	After *time.Time
	// Before, when non-nil, excludes entries at or after this time.
	Before *time.Time
	// Limit defaults to defaultListLimit and is capped at maxListLimit.
	Limit int
	// Offset skips this many matching entries; negative values are treated as 0.
	Offset int
}

// Paging bounds for the audit listing. The cap exists so a caller cannot ask the
// API to materialise an entire guild's history in one response.
const (
	defaultListLimit = 50
	maxListLimit     = 200
)

// Logger records audit events to the audit_log table and mirrors them to the
// structured log.
type Logger struct {
	pool   *pgxpool.Pool
	logger *zap.Logger
}

// NewLogger returns a Logger backed by the given database pool and zap logger.
func NewLogger(pool *pgxpool.Pool, logger *zap.Logger) *Logger {
	return &Logger{
		pool:   pool,
		logger: logger,
	}
}

// Log persists an audit event, assigning a random ID and the current timestamp
// when unset, and also emits it as a structured log line. Metadata is stored as
// JSONB. An empty GuildID/target field is stored as SQL NULL. The event value is
// passed by value, so the caller's copy is not mutated.
//
// GuildID is written to the room_id column; see the Event doc comment for why
// that column was not renamed.
func (al *Logger) Log(ctx context.Context, event Event) error {
	if event.ID == uuid.Nil {
		event.ID = uuid.New()
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = time.Now()
	}

	var metadata []byte
	if len(event.Metadata) > 0 {
		b, err := json.Marshal(event.Metadata)
		if err != nil {
			return err
		}
		metadata = b
	}

	_, err := al.pool.Exec(ctx, `
		INSERT INTO audit_log
			(id, room_id, actor_id, action, target_id, target_type, ip_address, user_agent, metadata, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`,
		event.ID,
		nullString(event.GuildID), // room_id holds the guild id; the column was not renamed
		event.UserID,
		event.Action,
		nullString(event.ResourceID),
		nullString(event.ResourceType),
		nullString(event.IPAddress),
		nullString(event.UserAgent),
		metadata,
		event.Timestamp,
	)
	if err != nil {
		return err
	}

	al.logger.Info("audit event",
		zap.String("event_id", event.ID.String()),
		zap.String("guild_id", event.GuildID),
		zap.String("user_id", event.UserID),
		zap.String("action", event.Action),
		zap.String("resource_id", event.ResourceID),
		zap.String("resource_type", event.ResourceType),
	)

	return nil
}

// List returns audit events for guildID, newest first, paginated by limit and
// offset. It is ListFiltered with no filters set.
func (al *Logger) List(ctx context.Context, guildID string, limit, offset int) ([]Event, error) {
	return al.ListFiltered(ctx, guildID, Filter{Limit: limit, Offset: offset})
}

// ListFiltered returns the audit events for guildID that match f, newest first.
//
// The ordering tie-breaks on id so that two events written in the same
// millisecond keep a stable relative position across pages; without it, offset
// paging could show or skip a row.
func (al *Logger) ListFiltered(ctx context.Context, guildID string, f Filter) ([]Event, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultListLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}

	// The optional predicates are appended rather than written as
	// "($n = '' OR action = $n)" so an unused filter does not defeat the
	// (room_id, created_at) index.
	var (
		where = []string{"room_id = $1"}
		args  = []interface{}{guildID}
	)
	add := func(pred string, v interface{}) {
		args = append(args, v)
		where = append(where, pred+"$"+strconv.Itoa(len(args)))
	}
	if f.Action != "" {
		add("action = ", f.Action)
	}
	if f.ActorID != "" {
		add("actor_id = ", f.ActorID)
	}
	if f.After != nil {
		add("created_at > ", *f.After)
	}
	if f.Before != nil {
		add("created_at < ", *f.Before)
	}

	args = append(args, limit, offset)
	query := `
		SELECT id, room_id, actor_id, action, target_id, target_type, ip_address, user_agent, metadata, created_at
		FROM audit_log
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY created_at DESC, id DESC
		LIMIT $` + strconv.Itoa(len(args)-1) + ` OFFSET $` + strconv.Itoa(len(args))

	rows, err := al.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var (
			e                                                      Event
			guildIDVal, targetID, targetType, ipAddress, userAgent *string
			metadata                                               []byte
		)
		if err := rows.Scan(
			&e.ID, &guildIDVal, &e.UserID, &e.Action, &targetID, &targetType,
			&ipAddress, &userAgent, &metadata, &e.Timestamp,
		); err != nil {
			return nil, err
		}
		e.GuildID = deref(guildIDVal)
		e.ResourceID = deref(targetID)
		e.ResourceType = deref(targetType)
		e.IPAddress = deref(ipAddress)
		e.UserAgent = deref(userAgent)
		if len(metadata) > 0 {
			// A row whose metadata is not an object predates any schema we
			// enforce; dropping it is better than failing the whole listing.
			_ = json.Unmarshal(metadata, &e.Metadata)
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// RequestContext extracts the caller's IP address and user agent from a gRPC
// context, for stamping onto an Event. Both are empty when the context carries
// no peer or metadata — which is the normal case for actions taken by the CLI or
// by a background job, not an error.
func RequestContext(ctx context.Context) (ipAddress, userAgent string) {
	if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
		ipAddress = hostOnly(p.Addr.String())
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		// Prefer the proxy-supplied client address over the TCP peer, which is
		// the load balancer when one is in front of the API.
		if v := md.Get("x-forwarded-for"); len(v) > 0 && v[0] != "" {
			ipAddress = strings.TrimSpace(strings.Split(v[0], ",")[0])
		}
		if v := md.Get("user-agent"); len(v) > 0 {
			userAgent = v[0]
		}
	}
	return ipAddress, userAgent
}

// hostOnly strips the port from a "host:port" address, leaving bracketed IPv6
// literals intact enough to be recognisable. An address without a port is
// returned unchanged.
func hostOnly(addr string) string {
	if i := strings.LastIndex(addr, ":"); i > 0 {
		return strings.TrimSuffix(strings.TrimPrefix(addr[:i], "["), "]")
	}
	return addr
}

// nullString maps an empty string to nil so it is stored as SQL NULL rather than an
// empty string.
func nullString(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// deref returns the pointed-to string, or "" for a nil pointer.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
