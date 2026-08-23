// Package automod enforces per-guild content rules on every message and watches
// join velocity for raids.
//
// It replaces the only content moderation the platform had — the whole-word
// masking in internal/chat's censorWords, driven by guild_word_filters — with
// something a moderator can actually tune: wildcards, allow-lists, link and
// mention guards, spam heuristics, per-rule actions and per-rule exemptions.
// censorWords is deliberately left in place; it masks, this blocks, and the two
// answer different questions.
//
// # The rule model
//
// A rule is one trigger, one action set, and two exemption lists. It is
// deliberately flat: no condition tree, no rule chaining, no priorities.
// Composition happens by writing several rules, because every enabled rule in a
// guild is loaded and compiled together and then run against every message —
// nesting would make the load and the compile recursive to buy expressiveness
// nobody asked for, and would make the cost of a message impossible to state.
//
// Six triggers: KEYWORD (literal terms with `*`/`?` wildcards), REGEX (raw RE2),
// LINK (host allow/deny), MENTION_SPAM (distinct mentions in one message),
// SPAM_REPEAT (same content N times in a window) and SPAM_RATE (N messages in a
// window).
//
// Four actions, composable as a bitmask: LOG, FLAG, BLOCK, TIMEOUT. They are a
// mask rather than an enum because "block it, mute them and file it for review"
// is one rule and not three, and because LOG-only is the trial run every new
// rule should start as.
//
// Exemptions are by role and by channel, per rule. There is no implicit
// exemption for administrators and none is wanted: an invisible "admins are
// exempt" rule means a compromised admin account bypasses every filter and
// nobody can see that it does. A guild that wants it adds the role to the list,
// where it is visible and auditable. The single hard-coded carve-out is that
// TIMEOUT never applies to the guild owner, who the rest of the system already
// treats as un-actionable by moderation — see Service.applyTimeout.
//
// # The Scunthorpe problem
//
// A naive substring filter that blocks "assassin" is worse than no filter. Two
// layers defend against that. Plain keyword terms compile with word-boundary
// anchors, so "ass" simply does not match inside "assassin" and no configuration
// is needed. Wildcard terms and phrases cannot be anchored, so each rule carries
// an ALLOW-list compiled into a second matcher, and a hit whose span falls
// inside an allow span is discarded — see matchKeyword.
//
// One caveat worth knowing before writing a filter for a non-Latin script: Go's
// regexp implements \b over ASCII only, so a term beginning or ending in a
// non-ASCII letter cannot be boundary-anchored and matches as a substring. Those
// rules need the allow-list. See isWordChar.
//
// # Cost, and the ceilings
//
// Evaluation runs on every message send, so its cost has to be bounded by
// construction rather than by hoping. The bounds:
//
//	MaxRulesPerGuild        100    enabled rules evaluated per message
//	MaxTermsPerRule         200    terms, compiled into ONE alternation per rule
//	MaxTermLength           100    bytes per keyword term or domain
//	MaxPatternLength        256    bytes per raw RE2 pattern
//	MaxCompiledProgramBytes 8192   total pattern source per rule
//	MaxScanBytes            4096   bytes of message any single matcher reads
//
// Go's regexp is RE2, so there is no catastrophic backtracking to defend
// against; matching is linear in input length times program size. That removes
// the exponential risk but not the linear one, and the product above is the
// linear worst case: 100 rules over 4 KiB is roughly 400 KiB of scanning per
// message, single-digit milliseconds, and that is with every ceiling maxed out.
// A realistic guild is two orders of magnitude under it.
//
// MaxScanBytes has a visible cost and is chosen anyway: content past 4 KiB is
// not scanned, so an evader can hide a word behind a wall of padding. The
// alternative is letting an attacker choose the server's per-message CPU by
// choosing the message length, which is worse. 4 KiB is about forty times the
// median message.
//
// Rules are compiled ONCE and cached per guild, never per message. After a
// 30-second TTL the cache reads a single integer (automod_config.version,
// bumped by every config and rule write in the same transaction as the write)
// and keeps the existing compilation when it is unchanged. A guild whose rules
// are stable therefore costs one primary-key read of one BIGINT every thirty
// seconds and never recompiles. See cache.go.
//
// Everything else is lazy. URLs are extracted only if a link rule exists,
// mentions counted only if a mention rule exists, and the author's role set —
// the only per-message database read this package can make — is loaded only
// after a rule has already matched AND that rule carries a role exemption. The
// common outcome, "nothing matched", touches nothing but the text.
//
// # Fail open, deliberately
//
// If this package's storage is unreachable, MESSAGES STILL SEND.
//
// That is a decision, not a default. AutoMod is a content-quality control, not
// an authorization boundary: by the time it runs, the send has already been
// authorized (SEND_MESSAGES), the author has already been checked against bans
// and timeouts, and all of those fail closed. What is left for automod to decide
// is whether the guild's own filters object to the text. A chat platform that
// stops accepting messages when Redis blips is a total outage that every user
// notices immediately; a filter that misses thirty seconds of messages is a gap
// a moderator can clean up afterwards with MANAGE_MESSAGES. The asymmetry is not
// close.
//
// The policy is made structural rather than conventional: Evaluator.EvaluateMessage
// returns no error at all. There is nothing for a caller to forget to handle.
//
// Failing open does not mean giving up quickly. Degradation is graded:
//
//   - Postgres unreachable, snapshot cached: the cached compilation keeps being
//     served for up to maxStaleOnError (10 minutes). Thirty-second-old rules are
//     almost certainly still the right rules.
//   - Postgres unreachable, nothing cached, or stale past that bound: no rules
//     run. Decision.Degraded is set and it is logged.
//   - Redis unreachable: the two spam triggers are skipped and every content
//     rule still runs. A cache outage narrows automod to content filtering
//     instead of switching it off.
//
// Two things deliberately do NOT fail open. A role exemption that cannot be
// verified is not honoured, because an exemption is a grant and an unverifiable
// grant is not one (roleExempt). And rule ADMINISTRATION fails closed like every
// other authorization path in this codebase: an unwired permission checker
// refuses to let anyone edit rules, it does not let everyone.
//
// # Anti-raid
//
// Joins are counted in a fixed window, optionally restricted to accounts younger
// than a configured age. Crossing the threshold engages a lockdown, which pauses
// invites (Service.InviteAllowed, consulted by the invite paths) and queues
// subsequent joiners for review.
//
// A lockdown auto-releases after RaidLockdownSecs, default ten minutes.
// Manual-only release is available by setting it to 0, and is the default for a
// lockdown a moderator engages by hand. The reasoning for both directions is in
// Service.activeLockdown; the short version is that a raid is bursty and
// bounded, so the failure mode of auto-release (a second wave re-engages it) is
// self-correcting, while the failure mode of manual-only release is an outage
// waiting on somebody to wake up.
//
// A queued joiner IS a member — the join is not refused. Refusing loses the
// person with no way to appeal; admitting them into a flagged state keeps them
// addressable, and removing them is a kick or a ban through the machinery that
// already exists and already audits. See JoinVerdict.
//
// # Audit
//
// Every automatic action writes an audit_log row with actor_id "automod" — a
// literal string, because the column is TEXT with no foreign key precisely so it
// can name things that are not user rows. Rule administration is audited under
// the moderator who did it.
//
// Rule hits are deduplicated to one audit row per (guild, rule, author) per
// minute. Without that, a spammer sending 200 messages a minute into a guild
// with a LOG-only rule puts 200 INSERTs on the send path. The structured zap
// line is still emitted for every hit, so nothing is lost except duplicate
// durable copies — and if the dedupe check itself fails, the row is written,
// because too many audit rows is a storage problem and too few is an argument
// nobody can settle.
//
// # Layout
//
//   - model.go       domain types, actions, decisions
//   - compile.go     the ceilings, glob and pattern compilation
//   - cache.go       the per-guild compiled-snapshot cache
//   - evaluate.go    the hot path
//   - counters.go    the Redis window counter behind the spam triggers
//   - raid.go        join velocity, lockdown, join queue
//   - repository.go  all SQL (migration 040)
//   - service.go     authorization, actions, audit
//   - handler.go     the AutoModService gRPC surface
//
// # Permissions
//
// MANAGE_GUILD gates every surface here, reads included. No new permission bit
// is allocated. Gating the read-only flag queue on a channel-scoped bit was
// rejected: a flag carries an excerpt of a message from any channel in the
// guild, so a channel-scoped moderator would be able to read filtered content
// out of channels they cannot see. See Service.requireManageGuild.
package automod
