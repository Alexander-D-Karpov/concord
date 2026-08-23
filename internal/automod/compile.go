package automod

import (
	stderrors "errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

// Hard ceilings on everything an operator can write. They exist because rule
// evaluation runs on every message send: without a bound on rules × pattern size
// × scanned bytes there is no bound on the CPU one message can cost, and the
// cheapest way to take a guild's chat down would be to configure it that way.
//
// Go's regexp is RE2, so there is no catastrophic backtracking to defend
// against — matching is linear in the input length times the compiled program
// size. That removes the exponential risk but not the linear one: 100 rules of
// 2 KiB of pattern each, run over a 10 KiB message, is still real work. These
// constants set the worst case, and the arithmetic is spelled out in the package
// doc.
const (
	// MaxRulesPerGuild caps how many rules one guild may configure. Every enabled
	// rule is scanned against every message, so this is the multiplier on all the
	// other bounds.
	MaxRulesPerGuild = 100

	// MaxTermsPerRule caps the terms in one keyword, regex or link rule. Terms
	// within a rule are compiled into a single alternation, so this bounds that
	// one program's size rather than the number of scans.
	MaxTermsPerRule = 200

	// MaxTermLength caps one keyword term or one link domain.
	MaxTermLength = 100

	// MaxPatternLength caps one raw RE2 pattern. It is larger than MaxTermLength
	// because a regex spends characters on syntax, and small enough that no
	// single pattern can dominate the compiled program.
	MaxPatternLength = 256

	// MaxCompiledProgramBytes caps the total source length of one rule's
	// combined pattern. MaxTermsPerRule × MaxTermLength would allow 20 KiB per
	// rule; this is the real ceiling, and compilation fails loudly above it
	// rather than producing a rule nobody can afford to run.
	MaxCompiledProgramBytes = 8192

	// MaxScanBytes caps how much of a message any single content matcher reads.
	//
	// This is the one bound with a visible cost: content past 4 KiB is not
	// scanned, so a determined evader can hide a banned word behind 4 KiB of
	// padding. That is accepted deliberately. The alternative is to let one
	// message cost MaxRulesPerGuild × MaxMessageContentLength (10 KiB) bytes of
	// scanning, and a filter that can be evaded by an obvious, visible wall of
	// text is a far smaller problem than a send path whose cost an attacker
	// chooses. 4 KiB is roughly forty times the median message.
	MaxScanBytes = 4096

	// maxMatchedLength bounds the offending fragment recorded in a Hit, so a
	// pathological match cannot put a kilobyte into every audit row.
	maxMatchedLength = 120

	// maxExcerptLength bounds the content excerpt stored on a flag, mirroring the
	// CHECK on automod_flags.content_excerpt.
	maxExcerptLength = 2000
)

// compiledRule is the evaluator's view of a Rule: the parts that matching needs,
// with every regex already built. Nothing here is derived at match time.
//
// The exemption sets are maps rather than slices because they are probed, not
// iterated, and a rule may carry fifty roles. They are built once per compile.
type compiledRule struct {
	id      uuid.UUID
	name    string
	trigger TriggerKind
	actions ActionSet

	timeoutSecs  int
	mentionLimit int
	threshold    int
	windowSecs   int

	// match is the combined pattern for keyword, regex and link-deny rules; nil
	// for the mention and spam triggers, which do not scan text.
	match *regexp.Regexp
	// allow suppresses a match falling inside one of its spans. Non-nil only for
	// keyword rules with an allow-list.
	allow *regexp.Regexp

	// denyHosts and allowHosts hold the link rule's domain sets, already
	// lowercased. allowHosts being non-empty puts the rule in allow-list mode.
	denyHosts  []string
	allowHosts []string

	exemptRoles    map[uuid.UUID]struct{}
	exemptChannels map[uuid.UUID]struct{}
}

// hasRoleExemptions reports whether this rule can be exempted by role. The
// evaluator uses it to avoid loading the author's roles at all when no rule that
// tripped cares about them — see Service.evaluate.
func (c *compiledRule) hasRoleExemptions() bool { return len(c.exemptRoles) > 0 }

// compiledGuild is one guild's fully compiled rule set, cached in process and
// shared by every concurrent evaluation. It is immutable after construction:
// nothing in evaluation writes to it, which is what makes sharing it without a
// lock safe.
type compiledGuild struct {
	config Config
	// ownerID is carried alongside the rules because ActionTimeout must never
	// fire on the guild owner, and looking that up per message would be a query
	// the evaluator cannot afford. See Service.applyActions.
	ownerID uuid.UUID
	// content holds rules that scan the message; counting holds the spam rules
	// that need Redis. Splitting them at compile time means a Redis outage skips
	// one slice instead of testing a flag per rule.
	content  []*compiledRule
	counting []*compiledRule
	// version is the automod_config.version this compilation was built from.
	version int64
}

// empty reports whether this guild has nothing to evaluate, so the evaluator can
// return immediately without touching the message.
func (g *compiledGuild) empty() bool {
	return !g.config.Enabled || (len(g.content) == 0 && len(g.counting) == 0)
}

// compileGuild builds the immutable evaluation snapshot for one guild.
//
// A rule that fails to compile is SKIPPED, not fatal: one malformed regex —
// written before a validation bug was fixed, or by a newer binary using syntax
// this one does not have — must not disable the guild's other rules. The skipped
// rule is returned in the errors slice so the caller can log it once per
// recompile rather than once per message.
func compileGuild(cfg Config, ownerID uuid.UUID, rules []Rule) (*compiledGuild, []error) {
	g := &compiledGuild{config: cfg, ownerID: ownerID, version: cfg.Version}

	var errs []error
	for i := range rules {
		if i >= MaxRulesPerGuild {
			errs = append(errs, fmt.Errorf("automod: guild %s has more than %d rules; the rest are ignored",
				cfg.GuildID, MaxRulesPerGuild))
			break
		}
		r := &rules[i]
		if !r.Enabled {
			continue
		}
		cr, err := compileRule(r)
		if err != nil {
			errs = append(errs, fmt.Errorf("automod: skipping rule %q (%s): %w", r.Name, r.ID, err))
			continue
		}
		if r.Trigger.NeedsCounter() {
			g.counting = append(g.counting, cr)
		} else {
			g.content = append(g.content, cr)
		}
	}
	return g, errs
}

// compileRule turns one stored Rule into its matcher.
func compileRule(r *Rule) (*compiledRule, error) {
	if !r.Trigger.Valid() {
		return nil, fmt.Errorf("unknown trigger kind %d", r.Trigger)
	}
	if r.Actions&^allActions != 0 {
		return nil, fmt.Errorf("unknown action bits in %d", r.Actions)
	}
	if r.Actions == 0 {
		return nil, fmt.Errorf("rule has no actions")
	}

	c := &compiledRule{
		id:             r.ID,
		name:           r.Name,
		trigger:        r.Trigger,
		actions:        r.Actions,
		timeoutSecs:    r.TimeoutSecs,
		mentionLimit:   r.MentionLimit,
		threshold:      r.Threshold,
		windowSecs:     r.WindowSecs,
		exemptRoles:    idSet(r.ExemptRoleIDs),
		exemptChannels: idSet(r.ExemptChannelIDs),
	}

	switch r.Trigger {
	case TriggerKeyword:
		m, err := compileAlternation(r.Terms, globToRegex)
		if err != nil {
			return nil, fmt.Errorf("terms: %w", err)
		}
		c.match = m
		if len(r.AllowTerms) > 0 {
			a, err := compileAlternation(r.AllowTerms, globToRegex)
			if err != nil {
				return nil, fmt.Errorf("allow terms: %w", err)
			}
			c.allow = a
		}
	case TriggerRegex:
		m, err := compileAlternation(r.Terms, validateRawPattern)
		if err != nil {
			return nil, fmt.Errorf("patterns: %w", err)
		}
		c.match = m
	case TriggerLink:
		c.denyHosts = normalizeHosts(r.Terms)
		c.allowHosts = normalizeHosts(r.AllowTerms)
		if len(c.denyHosts) == 0 && len(c.allowHosts) == 0 {
			return nil, fmt.Errorf("link rule has neither denied nor allowed domains")
		}
	case TriggerMentionSpam:
		if r.MentionLimit <= 0 {
			return nil, fmt.Errorf("mention limit must be positive")
		}
	case TriggerSpamRepeat, TriggerSpamRate:
		if r.Threshold <= 1 || r.WindowSecs <= 0 {
			return nil, fmt.Errorf("spam rule needs threshold > 1 and a positive window")
		}
	}
	return c, nil
}

// compileAlternation builds one case-insensitive regexp matching any of terms,
// with each term passed through convert.
//
// One alternation per rule rather than one regexp per term is the whole point:
// RE2 compiles the alternation into a single automaton, so a rule with two
// hundred words costs one pass over the message instead of two hundred.
//
// Case-insensitivity is expressed as the (?i) flag rather than by lowercasing the
// message, because folding the message would allocate a copy of it once per
// message and would fold with Go's simple case rules rather than the regexp
// engine's, which is a difference that shows up in exactly the non-ASCII cases a
// word filter is most often evaded with.
func compileAlternation(terms []string, convert func(string) (string, error)) (*regexp.Regexp, error) {
	if len(terms) == 0 {
		return nil, fmt.Errorf("no terms")
	}
	if len(terms) > MaxTermsPerRule {
		return nil, fmt.Errorf("%d terms exceeds the limit of %d", len(terms), MaxTermsPerRule)
	}

	var b strings.Builder
	b.WriteString("(?i)")
	n := 0
	for _, raw := range terms {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		part, err := convert(t)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			b.WriteByte('|')
		}
		b.WriteString("(?:")
		b.WriteString(part)
		b.WriteByte(')')
		n++
		if b.Len() > MaxCompiledProgramBytes {
			return nil, fmt.Errorf("combined pattern exceeds %d bytes", MaxCompiledProgramBytes)
		}
	}
	if n == 0 {
		return nil, fmt.Errorf("no non-empty terms")
	}

	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, fmt.Errorf("compile: %w", err)
	}
	return re, nil
}

// globToRegex converts one operator-written term into a regex fragment.
//
// The term language is deliberately tiny — literal text, `*` for "any run of
// characters that are not whitespace", `?` for "one character" — because the
// people writing word filters are moderators, not engineers. Everything else is
// quoted, so a term containing `.` or `(` means those characters and not their
// regex meanings.
//
// Word boundaries are applied at the ends that are word characters. That single
// detail is what makes the common case safe without any allow-list at all: the
// term "ass" compiles to `\bass\b` and therefore does NOT match inside
// "assassin". The allow-list exists for the cases boundaries cannot cover —
// wildcard terms and multi-word phrases — not as the first line of defence.
//
// `*` excludes whitespace on purpose. A `*` that could span spaces turns
// "buy*now" into a pattern matching an entire paragraph that happens to contain
// both words, which is never what the operator meant and makes the rule's blast
// radius unbounded.
func globToRegex(term string) (string, error) {
	if len(term) > MaxTermLength {
		return "", fmt.Errorf("term %q exceeds %d characters", truncate(term, 32), MaxTermLength)
	}
	// Decoded once: the boundary decision needs the first and last RUNES, and
	// indexing the string would take the first and last bytes, which for any
	// non-ASCII term are continuation bytes and not characters at all.
	runes := []rune(term)
	if len(runes) == 0 {
		return "", fmt.Errorf("empty term")
	}

	var b strings.Builder
	if isWordChar(runes[0]) {
		b.WriteString(`\b`)
	}
	for _, r := range runes {
		switch r {
		case '*':
			b.WriteString(`\S*`)
		case '?':
			b.WriteString(`\S`)
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	if isWordChar(runes[len(runes)-1]) {
		b.WriteString(`\b`)
	}
	return b.String(), nil
}

// validateRawPattern accepts an operator-written RE2 pattern after bounding its
// length and proving it compiles on its own.
//
// Compiling it separately before it goes into the alternation is not redundant:
// a syntax error in one of two hundred patterns would otherwise fail the whole
// combined compile with an offset into a string the operator never wrote, and
// they would have no way to tell which of their patterns was wrong.
func validateRawPattern(pattern string) (string, error) {
	if len(pattern) > MaxPatternLength {
		return "", fmt.Errorf("pattern %q exceeds %d characters", truncate(pattern, 32), MaxPatternLength)
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return "", fmt.Errorf("invalid pattern %q: %w", truncate(pattern, 32), err)
	}
	return pattern, nil
}

// normalizeHosts lowercases and trims a domain list, dropping empties and
// stripping a leading dot or "*." so that ".example.com", "*.example.com" and
// "example.com" all mean the same thing. Suffix semantics are applied at match
// time by hostMatches.
func normalizeHosts(in []string) []string {
	out := make([]string, 0, len(in))
	for _, h := range in {
		h = strings.ToLower(strings.TrimSpace(h))
		h = strings.TrimPrefix(h, "*.")
		h = strings.TrimPrefix(h, ".")
		h = strings.TrimSuffix(h, ".")
		if h == "" || len(h) > MaxTermLength {
			continue
		}
		out = append(out, h)
	}
	return out
}

// hostMatches reports whether host is, or is a subdomain of, any entry in list.
//
// Subdomain matching is implicit rather than opt-in because the alternative
// surprises everyone: an operator who denies "example.com" and then finds
// "free.example.com" sailing through has not been given a choice, they have been
// given a bug. An operator who wants only the apex writes a regex rule instead.
func hostMatches(host string, list []string) (string, bool) {
	for _, entry := range list {
		if host == entry || strings.HasSuffix(host, "."+entry) {
			return entry, true
		}
	}
	return "", false
}

// idSet turns an id slice into a probe-friendly set, returning nil for an empty
// input so the common "no exemptions" rule carries no map at all.
func idSet(ids []uuid.UUID) map[uuid.UUID]struct{} {
	if len(ids) == 0 {
		return nil
	}
	set := make(map[uuid.UUID]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}

// isWordChar reports whether r is in exactly the class RE2's \b is defined
// over: ASCII letters, digits and underscore.
//
// The ASCII restriction is not an oversight, it is the definition of \b in Go's
// regexp, and pretending otherwise would be worse than not anchoring at all. To
// RE2 a Cyrillic letter is a NON-word character, so `\bпривет\b` preceded by a
// space has \W on both sides of the position and never matches — the term would
// silently stop working. globToRegex therefore anchors only the ends that RE2
// can actually anchor, and a term beginning or ending in a non-ASCII letter
// matches as a substring. Operators filtering non-Latin scripts get the
// Scunthorpe guard from the allow-list instead, which is exactly what it is for;
// this is called out in the package doc because it is surprising.
func isWordChar(r rune) bool {
	return r == '_' ||
		(r >= '0' && r <= '9') ||
		(r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z')
}

// truncate shortens s to at most n bytes on a rune boundary, for error messages
// and recorded match fragments.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// utf8Start reports whether b is the first byte of a UTF-8 sequence.
func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// trimSpace is strings.TrimSpace under a name this package uses consistently for
// operator-supplied text.
func trimSpace(s string) string { return strings.TrimSpace(s) }

// isUniqueViolation reports whether err is a Postgres unique-constraint
// violation (SQLSTATE 23505), which is the one storage failure a client can
// correct — here, a duplicate rule name.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return stderrors.As(err, &pgErr) && pgErr.Code == "23505"
}
