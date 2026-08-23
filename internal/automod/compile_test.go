package automod

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// keywordRule builds a compiled keyword rule from terms and allow-terms, failing
// the test if it does not compile. Compilation is the unit under test in this
// file, so nothing here goes near a database.
func keywordRule(t *testing.T, terms, allow []string) *compiledRule {
	t.Helper()
	r := &Rule{
		ID: uuid.New(), GuildID: uuid.New(), Name: "test", Enabled: true,
		Trigger: TriggerKeyword, Actions: ActionBlock,
		Terms: terms, AllowTerms: allow,
	}
	c, err := compileRule(r)
	if err != nil {
		t.Fatalf("compileRule(%v, %v): %v", terms, allow, err)
	}
	return c
}

// TestKeywordWordBoundariesPreventFalsePositives covers the first and cheapest
// layer of the Scunthorpe defence: a plain term is anchored at word boundaries,
// so the classic false positives never arise and no allow-list is needed.
func TestKeywordWordBoundariesPreventFalsePositives(t *testing.T) {
	rule := keywordRule(t, []string{"ass", "cunt"}, nil)

	blocked := []string{"you ass", "ASS!", "what an ass.", "cunt"}
	for _, msg := range blocked {
		if _, ok := matchKeyword(rule, msg); !ok {
			t.Errorf("expected %q to match", msg)
		}
	}

	// These are the words the naive substring filter ruins.
	clean := []string{
		"the assassin fled",
		"a class action lawsuit",
		"I live in Scunthorpe",
		"pass the salt",
		"assessment complete",
	}
	for _, msg := range clean {
		if got, ok := matchKeyword(rule, msg); ok {
			t.Errorf("false positive: %q matched %q", msg, got)
		}
	}
}

// TestAllowListSuppressesWildcardFalsePositive covers the second layer, which is
// the one that actually needs configuring: a wildcard term cannot be anchored,
// so without the allow-list it hits inside longer words.
func TestAllowListSuppressesWildcardFalsePositive(t *testing.T) {
	// "*ass*" is exactly the sort of over-broad rule an operator writes when
	// trying to catch obfuscated variants, and it is the reason allow-lists exist.
	withoutAllow := keywordRule(t, []string{"*ass*"}, nil)
	if _, ok := matchKeyword(withoutAllow, "the assassin fled"); !ok {
		t.Fatal("precondition failed: the wildcard rule should hit without an allow-list")
	}

	withAllow := keywordRule(t, []string{"*ass*"}, []string{"assassin", "class action"})
	if got, ok := matchKeyword(withAllow, "the assassin fled"); ok {
		t.Errorf("allow-list did not suppress the hit: matched %q", got)
	}
	if got, ok := matchKeyword(withAllow, "filed a class action today"); ok {
		t.Errorf("allow-list did not suppress the multi-word hit: matched %q", got)
	}

	// The allow-list must excuse an occurrence, not disable the rule: a message
	// containing both an excused and a genuine hit is still caught.
	if _, ok := matchKeyword(withAllow, "the assassin was an ass"); !ok {
		t.Error("expected the genuine hit alongside an excused one to still match")
	}
}

// TestAllowListDoesNotLeakAcrossSpans guards the containment check itself: an
// allow term that merely appears somewhere in the message must not excuse a hit
// elsewhere in it.
func TestAllowListDoesNotLeakAcrossSpans(t *testing.T) {
	rule := keywordRule(t, []string{"*ass*"}, []string{"assassin"})
	if _, ok := matchKeyword(rule, "assassin ... harass"); !ok {
		t.Error("a hit outside every allow span must still match")
	}
}

// TestGlobWildcards checks the tiny term language: `*` is a run of non-space
// characters and `?` is exactly one.
func TestGlobWildcards(t *testing.T) {
	star := keywordRule(t, []string{"buy*now"}, nil)
	if _, ok := matchKeyword(star, "buycheapnow"); !ok {
		t.Error(`"buy*now" should match "buycheapnow"`)
	}
	// A `*` that spanned whitespace would make the rule match any paragraph
	// containing both words, which is never what the operator meant.
	if _, ok := matchKeyword(star, "buy this thing now"); ok {
		t.Error(`"buy*now" must not span whitespace`)
	}

	q := keywordRule(t, []string{"b?d"}, nil)
	if _, ok := matchKeyword(q, "bad"); !ok {
		t.Error(`"b?d" should match "bad"`)
	}
	if _, ok := matchKeyword(q, "beard"); ok {
		t.Error(`"b?d" should match exactly one character`)
	}
}

// TestTermsAreLiteralNotRegex checks that a keyword term's regex metacharacters
// are quoted — a moderator writing "c.o.m" means those dots.
func TestTermsAreLiteralNotRegex(t *testing.T) {
	rule := keywordRule(t, []string{"a.b"}, nil)
	if _, ok := matchKeyword(rule, "axb"); ok {
		t.Error("the dot in a keyword term must be literal")
	}
	if _, ok := matchKeyword(rule, "a.b"); !ok {
		t.Error("the literal dot should match")
	}
}

// TestCompileRejectsOversizedInput checks the DoS ceilings. RE2 removes the
// catastrophic-backtracking risk but not the linear one, so the bounds have to
// actually hold.
func TestCompileRejectsOversizedInput(t *testing.T) {
	tooMany := make([]string, MaxTermsPerRule+1)
	for i := range tooMany {
		tooMany[i] = "word"
	}
	if _, err := compileRule(&Rule{
		ID: uuid.New(), GuildID: uuid.New(), Name: "n", Trigger: TriggerKeyword,
		Actions: ActionLog, Terms: tooMany,
	}); err == nil {
		t.Error("expected too many terms to be rejected")
	}

	if _, err := compileRule(&Rule{
		ID: uuid.New(), GuildID: uuid.New(), Name: "n", Trigger: TriggerKeyword,
		Actions: ActionLog, Terms: []string{strings.Repeat("a", MaxTermLength+1)},
	}); err == nil {
		t.Error("expected an oversized term to be rejected")
	}

	if _, err := compileRule(&Rule{
		ID: uuid.New(), GuildID: uuid.New(), Name: "n", Trigger: TriggerRegex,
		Actions: ActionLog, Terms: []string{strings.Repeat("a", MaxPatternLength+1)},
	}); err == nil {
		t.Error("expected an oversized pattern to be rejected")
	}

	if _, err := compileRule(&Rule{
		ID: uuid.New(), GuildID: uuid.New(), Name: "n", Trigger: TriggerRegex,
		Actions: ActionLog, Terms: []string{"([unclosed"},
	}); err == nil {
		t.Error("expected an invalid regex to be rejected at configuration time")
	}
}

// TestCompileGuildSkipsBadRulesWithoutLosingGoodOnes checks that one malformed
// rule cannot disable a guild's other rules.
func TestCompileGuildSkipsBadRulesWithoutLosingGoodOnes(t *testing.T) {
	guildID := uuid.New()
	rules := []Rule{
		{ID: uuid.New(), GuildID: guildID, Name: "bad", Enabled: true,
			Trigger: TriggerRegex, Actions: ActionLog, Terms: []string{"([unclosed"}},
		{ID: uuid.New(), GuildID: guildID, Name: "good", Enabled: true,
			Trigger: TriggerKeyword, Actions: ActionBlock, Terms: []string{"spam"}},
		{ID: uuid.New(), GuildID: guildID, Name: "off", Enabled: false,
			Trigger: TriggerKeyword, Actions: ActionBlock, Terms: []string{"other"}},
	}

	g, errs := compileGuild(DefaultConfig(guildID), uuid.New(), rules)
	if len(errs) != 1 {
		t.Fatalf("expected exactly one compile error, got %d: %v", len(errs), errs)
	}
	if len(g.content) != 1 || g.content[0].name != "good" {
		t.Fatalf("expected only the good enabled rule to compile, got %d rules", len(g.content))
	}
}

// TestBoundedScanClipsOnRuneBoundary checks that clipping never leaves half a
// UTF-8 sequence, which would show up to the regexp engine as U+FFFD and could
// manufacture a match at the cut.
func TestBoundedScanClipsOnRuneBoundary(t *testing.T) {
	// A multi-byte rune straddling the cut point.
	content := strings.Repeat("a", MaxScanBytes-1) + "é" + strings.Repeat("b", 100)
	got := boundedScan(content)
	if len(got) > MaxScanBytes {
		t.Fatalf("scan is %d bytes, over the %d limit", len(got), MaxScanBytes)
	}
	if strings.ContainsRune(got, '�') {
		t.Error("clipping produced a replacement character")
	}
	for _, r := range got {
		if r == '�' {
			t.Fatal("invalid UTF-8 after clipping")
		}
	}
}

// TestHostMatching covers link-rule host semantics, including the implicit
// subdomain match.
func TestHostMatching(t *testing.T) {
	list := normalizeHosts([]string{"Example.COM", "*.evil.net", ".spam.org", ""})

	for _, host := range []string{"example.com", "free.example.com", "a.b.example.com", "evil.net", "x.spam.org"} {
		if _, ok := hostMatches(host, list); !ok {
			t.Errorf("expected %q to match", host)
		}
	}
	// "notexample.com" must not match "example.com" — suffix matching is on label
	// boundaries, not on raw string suffixes.
	for _, host := range []string{"notexample.com", "example.com.evil.co", "evilnet"} {
		if entry, ok := hostMatches(host, list); ok {
			t.Errorf("false positive: %q matched %q", host, entry)
		}
	}
}

// TestHostOf checks the URL host extraction used by link rules, including the
// forms an evader reaches for.
func TestHostOf(t *testing.T) {
	cases := map[string]string{
		"https://Example.com/path?q=1":  "example.com",
		"http://example.com:8080/":      "example.com",
		"https://user:pw@example.com/x": "example.com",
		"https://example.com./":         "example.com",
		"https://[2001:db8::1]:443/":    "[2001:db8::1]",
		"not-a-url":                     "",
	}
	for in, want := range cases {
		if got := hostOf(in); got != want {
			t.Errorf("hostOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNormalizeForRepeat checks that the repeated-content detector is not
// defeated by whitespace or case, which is how every trivial evasion works.
func TestNormalizeForRepeat(t *testing.T) {
	base := normalizeForRepeat("Buy   NOW!\n")
	for _, variant := range []string{"buy now!", "BUY  now!  ", "\tBuy\nNOW!"} {
		if got := normalizeForRepeat(variant); got != base {
			t.Errorf("normalizeForRepeat(%q) = %q, want %q", variant, got, base)
		}
	}
	if normalizeForRepeat("buy later") == base {
		t.Error("genuinely different content must not normalize to the same value")
	}
}
