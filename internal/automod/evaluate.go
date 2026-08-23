package automod

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode"

	// The linkpreview directory declares `package unfurl`; the alias keeps the
	// call sites below reading as the thing they use rather than the thing the
	// package happens to be named.
	linkpreview "github.com/Alexander-D-Karpov/concord/internal/messaging/linkpreview"
	"github.com/Alexander-D-Karpov/concord/internal/messaging/mentions"
	"github.com/google/uuid"
)

// evalContext is the per-message scratch space shared by every rule in one
// evaluation. Everything in it is computed at most once and only when some rule
// actually asks for it.
//
// This laziness is where the evaluator's cost ceiling comes from. A guild with
// only keyword rules never extracts a URL; a guild with only link rules never
// scans for mentions; and — the expensive one — the author's role set is never
// loaded unless a rule has already tripped AND that rule carries a role
// exemption. The overwhelmingly common outcome, "nothing matched", touches
// nothing but the text.
type evalContext struct {
	msg  Message
	scan string

	urlsDone bool
	urls     []string

	mentionsDone  bool
	mentionCount  int
	mentionSample string

	rolesDone bool
	roles     map[uuid.UUID]struct{}
	rolesErr  error
}

// text returns the bounded slice of the message the content matchers see. See
// MaxScanBytes for why it is bounded and what that costs.
func (e *evalContext) text() string { return e.scan }

// urlList extracts the message's links on first use.
//
// linkpreview.ExtractURLs is reused rather than reimplemented, and that reuse is
// load-bearing rather than convenient: it already skips fenced code blocks,
// inline spans and angle-bracket-suppressed URLs. A second extractor that did
// not skip them would let a link rule fire on a URL quoted inside a code sample,
// and would disagree with the unfurler about what the same message contains.
func (e *evalContext) urlList() []string {
	if !e.urlsDone {
		e.urls = linkpreview.ExtractURLs(e.scan)
		e.urlsDone = true
	}
	return e.urls
}

// mentionInfo counts the message's distinct mentions on first use, returning the
// count and a short human-readable sample for the audit record.
//
// mentions.Scan is reused for the same reason as the URL extractor: it already
// ignores mentions inside code and block quotes, and it already deduplicates. A
// mass-mention rule that counted raw @-signs would fire on a message that pastes
// a log file, and would disagree with the mention parser about what actually
// pinged anyone.
//
// Deduplication is the right semantic here: "@bob @bob @bob" is repetition, which
// is what the spam triggers are for, whereas the mass-mention guard exists to
// catch one message that reaches a hundred DIFFERENT people.
func (e *evalContext) mentionInfo() (int, string) {
	if !e.mentionsDone {
		refs := mentions.Scan(e.scan)
		e.mentionCount = len(refs)
		var broad []string
		for _, r := range refs {
			if r.Kind == mentions.KindEveryone || r.Kind == mentions.KindHere {
				broad = append(broad, "@"+r.Kind.String())
			}
		}
		e.mentionSample = strconv.Itoa(e.mentionCount) + " mentions"
		if len(broad) > 0 {
			e.mentionSample += " including " + strings.Join(broad, ", ")
		}
		e.mentionsDone = true
	}
	return e.mentionCount, e.mentionSample
}

// evaluate runs one guild's compiled rules against one message.
//
// The order of the two loops matters. Content rules run first because they are
// pure CPU over text already in hand; spam rules run second because each one
// costs a Redis round trip, and a message the content rules have already decided
// to block does not need its rate counter incremented to know it is bad. The
// counter IS still incremented — a blocked message is still a message the author
// sent, and skipping it would let an author stay under a rate rule forever by
// making sure every message also trips a keyword rule.
func (s *Service) evaluate(ctx context.Context, g *compiledGuild, msg Message) Decision {
	var d Decision
	ec := &evalContext{msg: msg, scan: boundedScan(msg.Content)}

	for _, r := range g.content {
		if _, exempt := r.exemptChannels[msg.ChannelID]; exempt {
			continue
		}
		matched, ok := s.matchContent(r, ec)
		if !ok {
			continue
		}
		if s.roleExempt(ctx, r, ec) {
			continue
		}
		d.Actions |= r.actions
		d.Hits = append(d.Hits, Hit{
			RuleID: r.id, RuleName: r.name, Trigger: r.trigger,
			Actions: r.actions, Matched: truncate(matched, maxMatchedLength),
			TimeoutSecs: r.timeoutSecs,
		})
	}

	for _, r := range g.counting {
		if _, exempt := r.exemptChannels[msg.ChannelID]; exempt {
			continue
		}
		matched, ok, err := s.matchCounting(ctx, r, ec)
		if err != nil {
			// The counter backend is unreachable. Skip this rule and mark the
			// decision degraded; the content rules above have already run, so a
			// Redis outage narrows automod to content filtering rather than
			// turning it off. See the package doc on failing open.
			d.Degraded = true
			continue
		}
		if !ok {
			continue
		}
		if s.roleExempt(ctx, r, ec) {
			continue
		}
		d.Actions |= r.actions
		d.Hits = append(d.Hits, Hit{
			RuleID: r.id, RuleName: r.name, Trigger: r.trigger,
			Actions: r.actions, Matched: truncate(matched, maxMatchedLength),
			TimeoutSecs: r.timeoutSecs,
		})
	}
	return d
}

// matchContent runs the rules that only read the message text, returning the
// offending fragment.
func (s *Service) matchContent(r *compiledRule, ec *evalContext) (string, bool) {
	switch r.trigger {
	case TriggerKeyword:
		return matchKeyword(r, ec.text())
	case TriggerRegex:
		if loc := r.match.FindStringIndex(ec.text()); loc != nil {
			return ec.text()[loc[0]:loc[1]], true
		}
	case TriggerLink:
		return matchLink(r, ec.urlList())
	case TriggerMentionSpam:
		if n, sample := ec.mentionInfo(); n > r.mentionLimit {
			return sample, true
		}
	}
	return "", false
}

// matchKeyword finds the first term hit that is not covered by the rule's
// allow-list.
//
// # The Scunthorpe guard
//
// A naive substring filter that blocks "assassin" because it contains a banned
// word is worse than no filter: it is invisible to the person who configured it
// and infuriating to the person it silences. Two mechanisms defend against that,
// and they are layered.
//
// The first is free and handles most of it: a plain term compiles with \b
// anchors (see globToRegex), so "ass" does not match inside "assassin" at all
// and no allow-list entry is needed.
//
// The second covers what boundaries cannot: wildcard terms like "*ass*" and
// multi-word phrases, which are deliberately unanchored. For those the rule's
// allow-list is compiled into a second alternation, and a hit is DISCARDED when
// its span lies inside an allow span. Span containment, rather than a separate
// word check, is what makes the guard compositional: an operator adds
// "assassin", "Scunthorpe" or "class action" to the allow-list and every term
// that would have fired inside those words stops firing, without having to
// reason about which one it was.
//
// The scan continues past a suppressed hit rather than stopping, so a message
// containing both an excused occurrence and a real one is still caught.
func matchKeyword(r *compiledRule, text string) (string, bool) {
	hits := r.match.FindAllStringIndex(text, -1)
	if len(hits) == 0 {
		return "", false
	}
	if r.allow == nil {
		return text[hits[0][0]:hits[0][1]], true
	}
	allowed := r.allow.FindAllStringIndex(text, -1)
	for _, h := range hits {
		if !coveredBy(h, allowed) {
			return text[h[0]:h[1]], true
		}
	}
	return "", false
}

// coveredBy reports whether span lies entirely inside one of the spans in cover.
//
// Both slices come from FindAllStringIndex and are therefore in ascending,
// non-overlapping order, so this is a linear walk and not a nested scan. It is
// left as a linear walk rather than a binary search because cover is bounded by
// the number of allow terms that actually appear in one message, which is a
// handful.
func coveredBy(span []int, cover [][]int) bool {
	for _, c := range cover {
		if c[0] > span[0] {
			return false
		}
		if c[0] <= span[0] && span[1] <= c[1] {
			return true
		}
	}
	return false
}

// matchLink applies a link rule's host lists to the message's URLs.
//
// Deny is checked before allow so that a rule carrying both lists means "these
// domains are permitted, except these", which is the only reading under which
// both lists can be set at once without one of them being dead configuration.
func matchLink(r *compiledRule, urls []string) (string, bool) {
	for _, raw := range urls {
		host := hostOf(raw)
		if host == "" {
			continue
		}
		if entry, denied := hostMatches(host, r.denyHosts); denied {
			return entry, true
		}
		if len(r.allowHosts) > 0 {
			if _, ok := hostMatches(host, r.allowHosts); !ok {
				return host, true
			}
		}
	}
	return "", false
}

// matchCounting runs the two spam rules, which need the Redis window counter.
func (s *Service) matchCounting(ctx context.Context, r *compiledRule, ec *evalContext) (string, bool, error) {
	window := time.Duration(r.windowSecs) * time.Second

	var key string
	switch r.trigger {
	case TriggerSpamRepeat:
		// An empty message body cannot be "repeated content" in any meaningful
		// sense — a run of sticker-only or attachment-only posts would otherwise
		// all hash identically and trip the rule.
		if strings.TrimSpace(ec.text()) == "" {
			return "", false, nil
		}
		key = dupKey(ec.msg.GuildID, r.id, ec.msg.AuthorID, ec.text())
	case TriggerSpamRate:
		key = rateKey(ec.msg.GuildID, r.id, ec.msg.AuthorID)
	default:
		return "", false, nil
	}

	n, err := s.counters.count(ctx, key, window)
	if err != nil {
		return "", false, err
	}
	if n < int64(r.threshold) {
		return "", false, nil
	}
	return strconv.FormatInt(n, 10) + " in " + strconv.Itoa(r.windowSecs) + "s", true, nil
}

// roleExempt reports whether the author holds one of the rule's exempt roles.
//
// The lazy load is the point. Resolving an author's roles is a database read,
// and doing it eagerly would put one query on every message send for the benefit
// of the rare message that actually trips something. Instead this is called only
// AFTER a rule has matched, and it returns false immediately for the majority of
// rules, which carry no role exemptions at all. Within one message the result is
// memoized, so a message tripping five exempting rules still costs one lookup.
//
// A failed role lookup returns false — not exempt. That direction is chosen
// deliberately and it is the one place this package does not fail open: an
// exemption is a grant, and a grant that cannot be verified is not a grant. The
// consequence of getting it wrong in the other direction would be that a
// database blip silently exempts everyone from every rule, which is a filter
// that stops working without saying so.
func (s *Service) roleExempt(ctx context.Context, r *compiledRule, ec *evalContext) bool {
	if !r.hasRoleExemptions() {
		return false
	}
	if !ec.rolesDone {
		ec.roles, ec.rolesErr = s.repo.MemberRoleIDs(ctx, ec.msg.GuildID, ec.msg.AuthorID)
		ec.rolesDone = true
	}
	if ec.rolesErr != nil {
		return false
	}
	for id := range r.exemptRoles {
		if _, ok := ec.roles[id]; ok {
			return true
		}
	}
	return false
}

// boundedScan clips content to MaxScanBytes on a rune boundary.
//
// Clipping on a rune boundary rather than a byte one is not cosmetic: a regexp
// run over a string ending in half a UTF-8 sequence sees U+FFFD there, which can
// manufacture a match at the cut that does not exist in the message.
func boundedScan(content string) string {
	if len(content) <= MaxScanBytes {
		return content
	}
	cut := MaxScanBytes
	for cut > 0 && !utf8Start(content[cut]) {
		cut--
	}
	return content[:cut]
}

// hostOf returns the lowercase host of an absolute URL, or "" if it has none.
//
// It is written by hand rather than with net/url because the input has already
// been through linkpreview.NormalizeURL, so it is known to be an absolute http(s)
// URL; a second full parse per link on the send path buys nothing.
func hostOf(raw string) string {
	i := strings.Index(raw, "://")
	if i < 0 {
		return ""
	}
	rest := raw[i+3:]
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		rest = rest[:j]
	}
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	// Strip a port. A bracketed IPv6 literal is full of colons, so the bracket
	// form is cut at its closing brace instead of at the last colon — otherwise
	// "[2001:db8::1]:443" would be truncated in the middle of the address.
	if strings.HasPrefix(rest, "[") {
		if end := strings.Index(rest, "]"); end >= 0 {
			rest = rest[:end+1]
		}
	} else if c := strings.LastIndex(rest, ":"); c >= 0 {
		rest = rest[:c]
	}
	return strings.ToLower(strings.TrimSuffix(rest, "."))
}

// normalizeForRepeat reduces content to the form the repeated-content detector
// hashes: case-folded, with all whitespace runs collapsed to one space and
// leading/trailing space removed.
//
// Without this, defeating a repeat rule is trivial — append a space, change a
// letter's case, insert a newline — and the detector would only ever catch
// copy-paste that was already identical byte for byte. It stops short of
// stripping punctuation or homoglyph-folding: those raise the false-positive
// rate on short messages ("ok", "+1") far more than they raise the catch rate,
// and a repeat rule's threshold is what bounds the damage anyway.
func normalizeForRepeat(content string) string {
	var b strings.Builder
	b.Grow(len(content))
	space := false
	for _, r := range strings.ToLower(content) {
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}
