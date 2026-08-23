package mentions

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Store persists a resolved Result as message_mentions rows for a *room*
// message.
//
// It replaces chat.Repository.CreateMentions, which can only express user
// mentions. Callers should stop writing mention rows themselves and call this
// instead, otherwise role/@everyone/@here refs are parsed and then thrown away
// and the notification fan-out has nothing to read.
//
// Everything goes out in one pgx batch: an @everyone plus five role mentions
// used to be six round trips in the old one-INSERT-per-mention loop.
// ON CONFLICT DO NOTHING makes the whole call idempotent, so a retry of a
// partially applied send cannot produce duplicate pings.
//
// Store is room-only by construction: dm_message_mentions is a different table
// with no mention_type column, and a DM has no roles or @everyone to record.
func (p *Parser) Store(ctx context.Context, messageID int64, res Result) error {
	if res.Empty() {
		return nil
	}

	batch := &pgx.Batch{}
	const q = `INSERT INTO message_mentions (message_id, user_id, role_id, mention_type)
	           VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`

	// pgx needs typed NULLs for the UUID columns; a (*uuid.UUID)(nil) provides
	// one, whereas an untyped nil would leave the parameter OID unresolved.
	var noUser, noRole *uuid.UUID

	for _, id := range res.Users {
		batch.Queue(q, messageID, id, noRole, KindUser.String())
	}
	for _, id := range res.Roles {
		batch.Queue(q, messageID, noUser, id, KindRole.String())
	}
	if res.Everyone {
		batch.Queue(q, messageID, noUser, noRole, KindEveryone.String())
	}
	if res.Here {
		batch.Queue(q, messageID, noUser, noRole, KindHere.String())
	}

	br := p.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()
	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return nil
}

// LoadFlags reports which broad mention kinds a stored message carries.
//
// The notification path needs this for messages it did not just parse (an edit,
// or a replayed fan-out), and it is cheap: the unique index created by migration
// 036 leads with message_id.
func (p *Parser) LoadFlags(ctx context.Context, messageID int64) (everyone, here bool, err error) {
	rows, qerr := p.pool.Query(ctx,
		`SELECT mention_type FROM message_mentions
		 WHERE message_id = $1 AND mention_type IN ('everyone','here')`, messageID)
	if qerr != nil {
		return false, false, qerr
	}
	defer rows.Close()

	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			return everyone, here, err
		}
		switch kind {
		case KindEveryone.String():
			everyone = true
		case KindHere.String():
			here = true
		}
	}
	return everyone, here, rows.Err()
}

// DeleteAll removes every mention row for a message. Callers use it before
// re-storing after an edit, so a removed @everyone stops counting.
func (p *Parser) DeleteAll(ctx context.Context, messageID int64) error {
	_, err := p.pool.Exec(ctx, `DELETE FROM message_mentions WHERE message_id = $1`, messageID)
	return err
}
