package automod

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// Cache tuning. These are the only knobs that decide how stale a rule change may
// be and how long a database outage is survivable.
const (
	// snapshotTTL is how long a compiled snapshot is served before its version is
	// re-checked. It matches the 30 seconds internal/perms accepts for a stale
	// permission answer, on purpose: a system with two different staleness
	// windows has two different answers to "how long until my change takes
	// effect", and operators will only ever remember one of them.
	snapshotTTL = 30 * time.Second

	// maxStaleOnError is how long a snapshot keeps being served after the
	// database stops answering.
	//
	// This is the difference between "automod is off during a Postgres blip" and
	// "automod keeps enforcing the rules it already knows". Serving stale rules
	// is strictly better than serving none: the rules were correct thirty
	// seconds ago and a config change that landed in that window is the only
	// thing that can be wrong. Past this bound the snapshot is dropped and
	// evaluation degrades to fail-open, because enforcing ten-minute-old rules
	// is a different and less defensible claim.
	maxStaleOnError = 10 * time.Minute
)

// snapshotLoader fetches the raw material for one guild's compilation. It exists
// as an interface so the cache can be tested without a database, and so the
// repository is not a hard dependency of the hot path.
type snapshotLoader interface {
	// LoadVersion returns just automod_config.version — the cheap probe that
	// answers "has anything changed" without reading a single rule.
	LoadVersion(ctx context.Context, guildID uuid.UUID) (int64, error)
	// LoadSnapshot returns the config, the guild owner and every enabled rule.
	LoadSnapshot(ctx context.Context, guildID uuid.UUID) (Config, uuid.UUID, []Rule, error)
}

// cacheEntry is one guild's cached compilation plus the bookkeeping that decides
// when to refresh it.
type cacheEntry struct {
	guild     *compiledGuild
	checkedAt time.Time
	// goodAt is when the entry was last built or confirmed against a reachable
	// database, and is what maxStaleOnError is measured from. It is distinct from
	// checkedAt, which advances on every attempt including failed ones — without
	// the split, a database that is down would keep pushing the staleness
	// deadline forward and the snapshot would never be dropped.
	goodAt time.Time
}

// ruleCache holds compiled rule sets per guild and decides when to rebuild them.
//
// The design constraint is that Evaluate runs on every message send, so the
// common path must be a read lock and a clock comparison — no database, no
// Redis, and above all no regexp compilation. Everything below exists to make
// that the common path.
//
// Refresh is a two-step: after snapshotTTL the cache reads ONE integer
// (automod_config.version) and, if it is unchanged, keeps the existing
// compilation and resets the timer. A guild whose rules are stable therefore
// costs one trivially indexed primary-key read every thirty seconds and never
// recompiles at all. Only a version bump — written by every config and rule
// mutation in the same transaction as the mutation itself — causes a reload and
// a recompile.
type ruleCache struct {
	loader snapshotLoader
	now    func() time.Time

	mu      sync.RWMutex
	entries map[uuid.UUID]*cacheEntry

	// loading serializes concurrent refreshes of the SAME guild. Without it a
	// popular guild whose entry has just expired sends one identical reload per
	// concurrent message; with it, one goroutine reloads and the rest keep
	// serving the previous compilation, which is at most snapshotTTL old and
	// therefore already acceptable by this cache's own contract.
	loading sync.Map // uuid.UUID -> *sync.Mutex

	// compiles counts how many times a rule set has actually been compiled. It
	// is the observable that proves compilation is not happening per message;
	// Compilations exposes it and a test asserts on it.
	compiles atomic.Int64
}

// newRuleCache builds a cache over loader.
func newRuleCache(loader snapshotLoader) *ruleCache {
	return &ruleCache{
		loader:  loader,
		now:     time.Now,
		entries: make(map[uuid.UUID]*cacheEntry),
	}
}

// Compilations returns how many rule-set compilations this cache has performed
// since it was created.
//
// It exists for tests and for a debug metric, and it is the only honest way to
// assert the caching contract: a test sends N messages, changes nothing, and
// requires the count to stay at 1.
func (c *ruleCache) Compilations() int64 { return c.compiles.Load() }

// get returns the compiled snapshot for a guild, refreshing it when stale.
//
// It returns (nil, nil) when the guild has no usable snapshot and the loader is
// unreachable — the fail-open case. It never returns an error the caller is
// expected to surface to a user; a load failure is reported as a nil snapshot
// plus the error, and the caller logs and proceeds. See the package doc.
func (c *ruleCache) get(ctx context.Context, guildID uuid.UUID) (*compiledGuild, error) {
	now := c.now()

	c.mu.RLock()
	entry := c.entries[guildID]
	c.mu.RUnlock()

	if entry != nil && now.Sub(entry.checkedAt) < snapshotTTL {
		return entry.guild, nil
	}

	// Only one goroutine per guild does the refresh; the others fall through to
	// the (at most snapshotTTL stale) entry they already read above.
	lockAny, _ := c.loading.LoadOrStore(guildID, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	if !lock.TryLock() {
		if entry != nil {
			return entry.guild, nil
		}
		// Nothing cached at all: wait, because the alternative is evaluating this
		// message against no rules while another goroutine is a millisecond away
		// from having them.
		lock.Lock()
	}
	defer lock.Unlock()

	// Re-read under the refresh lock: the goroutine that held it may have just
	// finished the work this one was about to duplicate.
	c.mu.RLock()
	entry = c.entries[guildID]
	c.mu.RUnlock()
	if entry != nil && c.now().Sub(entry.checkedAt) < snapshotTTL {
		return entry.guild, nil
	}

	return c.refresh(ctx, guildID, entry)
}

// refresh re-validates or rebuilds one guild's entry. prev may be nil.
func (c *ruleCache) refresh(ctx context.Context, guildID uuid.UUID, prev *cacheEntry) (*compiledGuild, error) {
	now := c.now()

	if prev != nil {
		version, err := c.loader.LoadVersion(ctx, guildID)
		if err != nil {
			return c.serveStale(guildID, prev, now, err)
		}
		if version == prev.guild.version {
			// The cheap path, and the one almost every refresh takes: one integer
			// read proved the existing compilation is still exactly right.
			c.store(guildID, &cacheEntry{guild: prev.guild, checkedAt: now, goodAt: now})
			return prev.guild, nil
		}
	}

	cfg, ownerID, rules, err := c.loader.LoadSnapshot(ctx, guildID)
	if err != nil {
		if prev != nil {
			return c.serveStale(guildID, prev, now, err)
		}
		return nil, err
	}

	g, compileErrs := compileGuild(cfg, ownerID, rules)
	c.compiles.Add(1)
	c.store(guildID, &cacheEntry{guild: g, checkedAt: now, goodAt: now})

	if len(compileErrs) > 0 {
		// Returned alongside a perfectly usable snapshot: the caller logs these
		// once per recompile, which is the only place they can be logged without
		// repeating them on every message.
		return g, &CompileErrors{Errs: compileErrs}
	}
	return g, nil
}

// serveStale keeps serving prev's compilation after a load failure, up to
// maxStaleOnError, then drops it.
func (c *ruleCache) serveStale(guildID uuid.UUID, prev *cacheEntry, now time.Time, cause error) (*compiledGuild, error) {
	if now.Sub(prev.goodAt) > maxStaleOnError {
		c.drop(guildID)
		return nil, cause
	}
	// checkedAt advances so the next message does not retry immediately against a
	// database that is still down; goodAt deliberately does not, so the staleness
	// deadline keeps counting from the last successful read.
	c.store(guildID, &cacheEntry{guild: prev.guild, checkedAt: now, goodAt: prev.goodAt})
	return prev.guild, cause
}

// store installs an entry.
func (c *ruleCache) store(guildID uuid.UUID, e *cacheEntry) {
	c.mu.Lock()
	c.entries[guildID] = e
	c.mu.Unlock()
}

// drop removes a guild's entry, forcing the next read to rebuild from scratch.
func (c *ruleCache) drop(guildID uuid.UUID) {
	c.mu.Lock()
	delete(c.entries, guildID)
	c.mu.Unlock()
}

// invalidate discards a guild's cached compilation.
//
// This is the local half of invalidation: it makes a config change visible
// immediately on the instance that made it. Other instances converge within
// snapshotTTL via the version probe. There is deliberately no cross-instance
// invalidation channel — a rule change is rare, thirty seconds late is
// harmless, and a pub/sub dependency would make rule evaluation fail when Redis
// does, which is precisely the coupling this package avoids everywhere else.
func (c *ruleCache) invalidate(guildID uuid.UUID) { c.drop(guildID) }

// CompileErrors carries the per-rule compilation failures from one recompile.
// It is an error so it can flow back through the normal return, but a snapshot
// is returned with it: the rules that did compile are still in force.
type CompileErrors struct{ Errs []error }

// Error renders the first failure and the count of the rest.
func (e *CompileErrors) Error() string {
	if len(e.Errs) == 0 {
		return "automod: no compile errors"
	}
	if len(e.Errs) == 1 {
		return e.Errs[0].Error()
	}
	return e.Errs[0].Error() + " (and " + strconv.Itoa(len(e.Errs)-1) + " more)"
}

// Unwrap exposes the first failure to errors.Is/As.
func (e *CompileErrors) Unwrap() error {
	if len(e.Errs) == 0 {
		return nil
	}
	return e.Errs[0]
}
