package automod

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Repository is all of this package's data access: rules, config, flags,
// lockdowns and the join queue.
//
// It also owns the version bump. Every mutating method below writes its change
// and bumps automod_config.version in the SAME transaction, so no reader can
// ever observe a changed rule under an unchanged version — which is the single
// invariant the compiled-snapshot cache depends on for correctness.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository builds a Repository over pool.
func NewRepository(pool *pgxpool.Pool) *Repository { return &Repository{pool: pool} }

// Compile-time proof that the repository can drive the snapshot cache.
var _ snapshotLoader = (*Repository)(nil)

// LoadVersion returns automod_config.version for a guild, or 0 when the guild
// has never been configured.
//
// This is the hot-path probe: one primary-key read of one BIGINT, run at most
// once per guild per snapshotTTL, which decides whether anything needs
// recompiling. Everything about the schema's version column exists to make this
// query as cheap as it looks.
func (r *Repository) LoadVersion(ctx context.Context, guildID uuid.UUID) (int64, error) {
	var v int64
	err := r.pool.QueryRow(ctx,
		`SELECT version FROM automod_config WHERE guild_id = $1`, guildID).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return v, nil
}

// LoadSnapshot returns everything one compilation needs: the guild's config, its
// owner id, and every enabled rule.
//
// The owner comes back with the rules rather than being looked up when a timeout
// is about to be applied, because that lookup would land on the send path at
// exactly the moment the server is already doing extra work. It changes about
// once in a guild's lifetime and is therefore free to cache alongside the rules.
func (r *Repository) LoadSnapshot(ctx context.Context, guildID uuid.UUID) (Config, uuid.UUID, []Rule, error) {
	cfg, ownerID, err := r.loadConfigAndOwner(ctx, guildID)
	if err != nil {
		return Config{}, uuid.Nil, nil, err
	}
	rules, err := r.ListRules(ctx, guildID, true)
	if err != nil {
		return Config{}, uuid.Nil, nil, err
	}
	return cfg, ownerID, rules, nil
}

// loadConfigAndOwner reads the config row (or the defaults) plus guilds.owner_id
// in one round trip.
//
// The LEFT JOIN is what makes "the guild exists but has never been configured"
// a normal result instead of two queries and a special case: the guilds row is
// always present, the automod_config row usually is not, and defaulting happens
// in Go from DefaultConfig so there is exactly one definition of the defaults.
func (r *Repository) loadConfigAndOwner(ctx context.Context, guildID uuid.UUID) (Config, uuid.UUID, error) {
	cfg := DefaultConfig(guildID)

	var (
		ownerID  uuid.UUID
		enabled  *bool
		raidOn   *bool
		window   *int32
		thresh   *int32
		ageHours *int32
		lockSecs *int32
		queue    *bool
		version  *int64
		updated  *time.Time
	)
	err := r.pool.QueryRow(ctx, `
		SELECT g.owner_id,
		       c.enabled, c.raid_enabled, c.raid_join_window_secs, c.raid_join_threshold,
		       c.raid_min_account_age_hours, c.raid_lockdown_secs, c.raid_queue_joins,
		       c.version, c.updated_at
		FROM guilds g
		LEFT JOIN automod_config c ON c.guild_id = g.id
		WHERE g.id = $1
	`, guildID).Scan(&ownerID, &enabled, &raidOn, &window, &thresh,
		&ageHours, &lockSecs, &queue, &version, &updated)
	if err != nil {
		return Config{}, uuid.Nil, err
	}
	if enabled == nil {
		return cfg, ownerID, nil
	}

	cfg.Enabled = *enabled
	cfg.RaidEnabled = *raidOn
	cfg.RaidJoinWindowSecs = int(*window)
	cfg.RaidJoinThreshold = int(*thresh)
	cfg.RaidMinAccountAgeHours = int(*ageHours)
	cfg.RaidLockdownSecs = int(*lockSecs)
	cfg.RaidQueueJoins = *queue
	cfg.Version = *version
	cfg.UpdatedAt = *updated
	return cfg, ownerID, nil
}

// GetConfig returns a guild's automod configuration, or DefaultConfig when it has
// never been configured.
func (r *Repository) GetConfig(ctx context.Context, guildID uuid.UUID) (Config, error) {
	cfg, _, err := r.loadConfigAndOwner(ctx, guildID)
	return cfg, err
}

// UpsertConfig writes a guild's configuration and bumps its version.
//
// The version is `version + 1` on conflict and 1 on insert rather than a
// sequence, because it only has to be monotonic WITHIN a guild — a global
// sequence would make every guild's rule change invalidate nothing while still
// costing a shared counter.
func (r *Repository) UpsertConfig(ctx context.Context, cfg Config) (Config, error) {
	var version int64
	err := r.pool.QueryRow(ctx, `
		INSERT INTO automod_config
			(guild_id, enabled, raid_enabled, raid_join_window_secs, raid_join_threshold,
			 raid_min_account_age_hours, raid_lockdown_secs, raid_queue_joins, version, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 1, NOW())
		ON CONFLICT (guild_id) DO UPDATE SET
			enabled = EXCLUDED.enabled,
			raid_enabled = EXCLUDED.raid_enabled,
			raid_join_window_secs = EXCLUDED.raid_join_window_secs,
			raid_join_threshold = EXCLUDED.raid_join_threshold,
			raid_min_account_age_hours = EXCLUDED.raid_min_account_age_hours,
			raid_lockdown_secs = EXCLUDED.raid_lockdown_secs,
			raid_queue_joins = EXCLUDED.raid_queue_joins,
			version = automod_config.version + 1,
			updated_at = NOW()
		RETURNING version
	`, cfg.GuildID, cfg.Enabled, cfg.RaidEnabled, cfg.RaidJoinWindowSecs, cfg.RaidJoinThreshold,
		cfg.RaidMinAccountAgeHours, cfg.RaidLockdownSecs, cfg.RaidQueueJoins).Scan(&version)
	if err != nil {
		return Config{}, err
	}
	cfg.Version = version
	return cfg, nil
}

// ruleColumns is the shared SELECT list, so the scanner below cannot drift from
// the queries that feed it.
const ruleColumns = `id, guild_id, name, enabled, trigger_kind, actions,
	terms, allow_terms, mention_limit, threshold, window_secs, timeout_secs,
	exempt_role_ids, exempt_channel_ids, created_by, created_at, updated_at`

// scanRule reads one automod_rules row.
func scanRule(row pgx.Row) (Rule, error) {
	var (
		r       Rule
		trigger int16
		actions int32
		mention int32
		thresh  int32
		window  int32
		timeout int32
	)
	err := row.Scan(&r.ID, &r.GuildID, &r.Name, &r.Enabled, &trigger, &actions,
		&r.Terms, &r.AllowTerms, &mention, &thresh, &window, &timeout,
		&r.ExemptRoleIDs, &r.ExemptChannelIDs, &r.CreatedBy, &r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return Rule{}, err
	}
	r.Trigger = TriggerKind(trigger)
	r.Actions = ActionSet(actions)
	r.MentionLimit = int(mention)
	r.Threshold = int(thresh)
	r.WindowSecs = int(window)
	r.TimeoutSecs = int(timeout)
	return r, nil
}

// ListRules returns a guild's rules, ordered by name so listings and compiled
// snapshots are deterministic. enabledOnly restricts to the rules the evaluator
// will actually run.
func (r *Repository) ListRules(ctx context.Context, guildID uuid.UUID, enabledOnly bool) ([]Rule, error) {
	query := `SELECT ` + ruleColumns + ` FROM automod_rules WHERE guild_id = $1`
	if enabledOnly {
		query += ` AND enabled`
	}
	query += ` ORDER BY name, id LIMIT ` + itoa(MaxRulesPerGuild+1)

	rows, err := r.pool.Query(ctx, query, guildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Rule
	for rows.Next() {
		rule, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, rows.Err()
}

// GetRule returns one rule by id.
func (r *Repository) GetRule(ctx context.Context, ruleID uuid.UUID) (Rule, error) {
	return scanRule(r.pool.QueryRow(ctx,
		`SELECT `+ruleColumns+` FROM automod_rules WHERE id = $1`, ruleID))
}

// CountRules returns how many rules a guild has, for the MaxRulesPerGuild check.
func (r *Repository) CountRules(ctx context.Context, guildID uuid.UUID) (int, error) {
	var n int
	err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM automod_rules WHERE guild_id = $1`, guildID).Scan(&n)
	return n, err
}

// CreateRule inserts a rule and bumps the guild's config version in the same
// transaction. It returns the stored row, so generated columns (id, timestamps)
// come back without a second read.
func (r *Repository) CreateRule(ctx context.Context, rule Rule) (Rule, error) {
	return r.writeRule(ctx, rule.GuildID, func(tx pgx.Tx) (Rule, error) {
		return scanRule(tx.QueryRow(ctx, `
			INSERT INTO automod_rules
				(guild_id, name, enabled, trigger_kind, actions, terms, allow_terms,
				 mention_limit, threshold, window_secs, timeout_secs,
				 exempt_role_ids, exempt_channel_ids, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			RETURNING `+ruleColumns,
			rule.GuildID, rule.Name, rule.Enabled, int16(rule.Trigger), int32(rule.Actions),
			nonNilStrings(rule.Terms), nonNilStrings(rule.AllowTerms),
			rule.MentionLimit, rule.Threshold, rule.WindowSecs, rule.TimeoutSecs,
			nonNilIDs(rule.ExemptRoleIDs), nonNilIDs(rule.ExemptChannelIDs), rule.CreatedBy))
	})
}

// UpdateRule replaces a rule's mutable fields and bumps the version. The rule's
// guild is not mutable: moving a rule between guilds would carry role and
// channel exemptions that mean nothing in the destination.
func (r *Repository) UpdateRule(ctx context.Context, rule Rule) (Rule, error) {
	return r.writeRule(ctx, rule.GuildID, func(tx pgx.Tx) (Rule, error) {
		return scanRule(tx.QueryRow(ctx, `
			UPDATE automod_rules SET
				name = $3, enabled = $4, trigger_kind = $5, actions = $6,
				terms = $7, allow_terms = $8, mention_limit = $9, threshold = $10,
				window_secs = $11, timeout_secs = $12,
				exempt_role_ids = $13, exempt_channel_ids = $14, updated_at = NOW()
			WHERE id = $1 AND guild_id = $2
			RETURNING `+ruleColumns,
			rule.ID, rule.GuildID, rule.Name, rule.Enabled, int16(rule.Trigger), int32(rule.Actions),
			nonNilStrings(rule.Terms), nonNilStrings(rule.AllowTerms),
			rule.MentionLimit, rule.Threshold, rule.WindowSecs, rule.TimeoutSecs,
			nonNilIDs(rule.ExemptRoleIDs), nonNilIDs(rule.ExemptChannelIDs)))
	})
}

// DeleteRule removes a rule and bumps the version. It reports whether a row was
// removed, so the service can answer NotFound rather than silently succeeding.
func (r *Repository) DeleteRule(ctx context.Context, guildID, ruleID uuid.UUID) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx,
		`DELETE FROM automod_rules WHERE id = $1 AND guild_id = $2`, ruleID, guildID)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	if err := bumpVersion(ctx, tx, guildID); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}

// writeRule runs one rule mutation and the version bump in a single transaction.
//
// The bump must be inside the transaction, not after it. If it were a second
// statement, a reader between the two would see the new rule under the old
// version, conclude from the version that its compiled snapshot is current, and
// keep serving the pre-change rules until the TTL lapsed — the exact staleness
// the version exists to eliminate.
func (r *Repository) writeRule(ctx context.Context, guildID uuid.UUID, fn func(pgx.Tx) (Rule, error)) (Rule, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Rule{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rule, err := fn(tx)
	if err != nil {
		return Rule{}, err
	}
	if err := bumpVersion(ctx, tx, guildID); err != nil {
		return Rule{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Rule{}, err
	}
	return rule, nil
}

// bumpVersion increments a guild's config version, creating the config row at
// its defaults if the guild has never been configured.
//
// Creating the row here matters: a guild's first rule is almost always written
// before anyone opens the config screen, and without the upsert that rule would
// live under a version of 0 forever and never invalidate anything.
func bumpVersion(ctx context.Context, tx pgx.Tx, guildID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO automod_config (guild_id, version, updated_at)
		VALUES ($1, 1, NOW())
		ON CONFLICT (guild_id) DO UPDATE SET
			version = automod_config.version + 1,
			updated_at = NOW()
	`, guildID)
	return err
}

// MemberRoleIDs returns the set of role ids a member holds in a guild.
//
// It reads role_members, which belongs to internal/perms, as a plain read.
// Depending on perms.Checker instead was rejected: the Checker deliberately
// exposes resolved BITS and not role identity, and role identity is exactly what
// a per-rule exemption list is written in terms of. Widening the Checker
// interface for one caller would push role identity into every permission
// consumer in the system.
//
// This is only ever called after a rule has already matched and only for rules
// that carry role exemptions; see Service.roleExempt.
func (r *Repository) MemberRoleIDs(ctx context.Context, guildID, userID uuid.UUID) (map[uuid.UUID]struct{}, error) {
	rows, err := r.pool.Query(ctx,
		`SELECT role_id FROM role_members WHERE guild_id = $1 AND user_id = $2`, guildID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[uuid.UUID]struct{}, 4)
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = struct{}{}
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Flags
// ---------------------------------------------------------------------------

// CreateFlag files one message into the guild's review queue.
func (r *Repository) CreateFlag(ctx context.Context, f Flag) (Flag, error) {
	err := r.pool.QueryRow(ctx, `
		INSERT INTO automod_flags
			(guild_id, channel_id, rule_id, rule_name, author_id, message_id,
			 content_excerpt, matched, actions)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)
		RETURNING id, created_at
	`, f.GuildID, f.ChannelID, f.RuleID, f.RuleName, f.AuthorID, f.MessageID,
		truncate(f.ContentExcerpt, maxExcerptLength), truncate(f.Matched, maxMatchedLength),
		int32(f.Actions)).Scan(&f.ID, &f.CreatedAt)
	return f, err
}

// ListFlags returns a guild's flags, newest first. When openOnly is set only
// unresolved flags are returned, which is what a review UI asks for.
func (r *Repository) ListFlags(ctx context.Context, guildID uuid.UUID, openOnly bool, limit, offset int) ([]Flag, error) {
	query := `SELECT id, guild_id, channel_id, rule_id, rule_name, author_id, message_id,
		content_excerpt, matched, actions, created_at, resolved_at, resolved_by
		FROM automod_flags WHERE guild_id = $1`
	if openOnly {
		query += ` AND resolved_at IS NULL`
	}
	query += ` ORDER BY created_at DESC, id DESC LIMIT $2 OFFSET $3`

	rows, err := r.pool.Query(ctx, query, guildID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Flag
	for rows.Next() {
		var (
			f       Flag
			actions int32
		)
		if err := rows.Scan(&f.ID, &f.GuildID, &f.ChannelID, &f.RuleID, &f.RuleName,
			&f.AuthorID, &f.MessageID, &f.ContentExcerpt, &f.Matched, &actions,
			&f.CreatedAt, &f.ResolvedAt, &f.ResolvedBy); err != nil {
			return nil, err
		}
		f.Actions = ActionSet(actions)
		out = append(out, f)
	}
	return out, rows.Err()
}

// LinkFlagsToMessage attaches a stored message id to flags that were raised
// before the message existed. It only fills flags whose message_id is still
// NULL, so a retry cannot repoint a flag at a different message.
func (r *Repository) LinkFlagsToMessage(ctx context.Context, flagIDs []uuid.UUID, messageID int64) error {
	if len(flagIDs) == 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx,
		`UPDATE automod_flags SET message_id = $2 WHERE id = ANY($1) AND message_id IS NULL`,
		flagIDs, messageID)
	return err
}

// ResolveFlag marks a flag reviewed. Re-resolving an already-resolved flag is a
// no-op rather than an error, so two moderators clicking at once do not produce
// a spurious failure.
func (r *Repository) ResolveFlag(ctx context.Context, guildID, flagID, moderatorID uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE automod_flags SET resolved_at = NOW(), resolved_by = $3
		WHERE id = $1 AND guild_id = $2 AND resolved_at IS NULL
	`, flagID, guildID, moderatorID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// ---------------------------------------------------------------------------
// Lockdown and the join queue
// ---------------------------------------------------------------------------

// GetLockdown returns a guild's engaged lockdown, or nil when none is engaged.
// It does NOT filter out an expired one — the caller decides, via
// Lockdown.Expired, because "engaged but lapsed" and "never engaged" lead to
// different actions.
func (r *Repository) GetLockdown(ctx context.Context, guildID uuid.UUID) (*Lockdown, error) {
	var l Lockdown
	err := r.pool.QueryRow(ctx, `
		SELECT guild_id, engaged_at, expires_at, engaged_by, reason, join_count
		FROM automod_lockdowns WHERE guild_id = $1
	`, guildID).Scan(&l.GuildID, &l.EngagedAt, &l.ExpiresAt, &l.EngagedBy, &l.Reason, &l.JoinCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// EngageLockdown engages or extends a lockdown, returning the resulting state.
//
// A second trigger while one is already engaged EXTENDS it rather than stacking
// or being ignored: a raid that keeps arriving is a raid that is still
// happening, and the deadline should measure from the last attack rather than
// the first. The expiry is only ever pushed outward — GREATEST — so a short
// automatic re-trigger cannot shorten a long manual lockdown.
func (r *Repository) EngageLockdown(ctx context.Context, l Lockdown) (*Lockdown, error) {
	var out Lockdown
	err := r.pool.QueryRow(ctx, `
		INSERT INTO automod_lockdowns (guild_id, engaged_at, expires_at, engaged_by, reason, join_count)
		VALUES ($1, NOW(), $2, $3, $4, $5)
		ON CONFLICT (guild_id) DO UPDATE SET
			expires_at = CASE
				WHEN EXCLUDED.expires_at IS NULL OR automod_lockdowns.expires_at IS NULL THEN NULL
				ELSE GREATEST(automod_lockdowns.expires_at, EXCLUDED.expires_at)
			END,
			reason = EXCLUDED.reason,
			join_count = GREATEST(automod_lockdowns.join_count, EXCLUDED.join_count)
		RETURNING guild_id, engaged_at, expires_at, engaged_by, reason, join_count
	`, l.GuildID, l.ExpiresAt, l.EngagedBy, truncate(l.Reason, 500), l.JoinCount).
		Scan(&out.GuildID, &out.EngagedAt, &out.ExpiresAt, &out.EngagedBy, &out.Reason, &out.JoinCount)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ReleaseLockdown clears a guild's lockdown, reporting whether one was engaged.
func (r *Repository) ReleaseLockdown(ctx context.Context, guildID uuid.UUID) (bool, error) {
	tag, err := r.pool.Exec(ctx, `DELETE FROM automod_lockdowns WHERE guild_id = $1`, guildID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// QueueJoin records a joiner for review. A repeat join by the same user reopens
// their entry rather than colliding: someone who left and rejoined during a raid
// is exactly who a reviewer wants to see again.
func (r *Repository) QueueJoin(ctx context.Context, e JoinQueueEntry) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO automod_join_queue (guild_id, user_id, queued_at, account_age_secs, reason)
		VALUES ($1, $2, NOW(), $3, $4)
		ON CONFLICT (guild_id, user_id) DO UPDATE SET
			queued_at = NOW(),
			account_age_secs = EXCLUDED.account_age_secs,
			reason = EXCLUDED.reason,
			resolved_at = NULL, resolved_by = NULL, approved = NULL
	`, e.GuildID, e.UserID, e.AccountAgeSecs, truncate(e.Reason, 500))
	return err
}

// ListJoinQueue returns queued joiners, oldest first so a reviewer works through
// them in arrival order. openOnly restricts to unresolved entries.
func (r *Repository) ListJoinQueue(ctx context.Context, guildID uuid.UUID, openOnly bool, limit, offset int) ([]JoinQueueEntry, error) {
	query := `SELECT guild_id, user_id, queued_at, account_age_secs, reason,
		resolved_at, resolved_by, approved
		FROM automod_join_queue WHERE guild_id = $1`
	if openOnly {
		query += ` AND resolved_at IS NULL`
	}
	query += ` ORDER BY queued_at ASC, user_id ASC LIMIT $2 OFFSET $3`

	rows, err := r.pool.Query(ctx, query, guildID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []JoinQueueEntry
	for rows.Next() {
		var e JoinQueueEntry
		if err := rows.Scan(&e.GuildID, &e.UserID, &e.QueuedAt, &e.AccountAgeSecs,
			&e.Reason, &e.ResolvedAt, &e.ResolvedBy, &e.Approved); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ResolveJoin marks a queued joiner reviewed. It only records the decision; the
// membership consequence of a rejection (a kick or a ban) is the guilds
// service's job and is applied by the caller, because this package must not
// write another package's tables.
func (r *Repository) ResolveJoin(ctx context.Context, guildID, userID, moderatorID uuid.UUID, approved bool) (bool, error) {
	tag, err := r.pool.Exec(ctx, `
		UPDATE automod_join_queue
		SET resolved_at = NOW(), resolved_by = $3, approved = $4
		WHERE guild_id = $1 AND user_id = $2 AND resolved_at IS NULL
	`, guildID, userID, moderatorID, approved)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// AccountCreatedAt returns when a user's account was created, for the anti-raid
// age check. A user with no recorded creation time is reported as created now,
// i.e. maximally suspicious — the column has been NOT NULL in practice since
// migration 001, and treating a missing value as "ancient" would make the age
// check silently unenforceable for exactly the rows an attacker could produce.
func (r *Repository) AccountCreatedAt(ctx context.Context, userID uuid.UUID) (time.Time, error) {
	var created *time.Time
	err := r.pool.QueryRow(ctx, `SELECT created_at FROM users WHERE id = $1`, userID).Scan(&created)
	if err != nil {
		return time.Time{}, err
	}
	if created == nil {
		return time.Now(), nil
	}
	return *created, nil
}

// nonNilStrings replaces a nil slice with an empty one, because the columns are
// NOT NULL TEXT[] and pgx encodes a nil Go slice as SQL NULL.
func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// nonNilIDs is nonNilStrings for uuid columns.
func nonNilIDs(in []uuid.UUID) []uuid.UUID {
	if in == nil {
		return []uuid.UUID{}
	}
	return in
}
