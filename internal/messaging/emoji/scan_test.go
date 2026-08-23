package emoji

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/messaging/mentions"
	"github.com/google/uuid"
)

// fixedLookup resolves any of names to a deterministic id, so a rewrite can be
// compared against an exact expected string.
func fixedLookup(ids map[string]uuid.UUID) func(string) (uuid.UUID, bool) {
	return func(name string) (uuid.UUID, bool) {
		id, ok := ids[strings.ToLower(name)]
		return id, ok
	}
}

func TestScanShortcodes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"plain", "hi :tada: there", []string{"tada"}},
		{"duplicates collapse", ":tada: :tada:", []string{"tada"}},
		{"two distinct", ":tada: and :wave:", []string{"tada", "wave"}},
		{"too short is not a name", "a:b: c", nil},
		{"inline code is inert", "use `:tada:` here", nil},
		{"fenced block is inert", "```\n:tada:\n```", nil},
		{"block quote is inert", "> :tada:", nil},
		{"backslash escape is inert", `\:tada:`, nil},
		{"time is not a shortcode", "at 12:30:00 sharp", nil},
		{"version string is not a shortcode", "v1:20:3", nil},
		// Glued to a word on the left, so the boundary rule rejects it. This is
		// the deliberate cost of not mangling timestamps; no client emits it.
		{"glued to a mention", "@bob:tada:", nil},
		{"separated from a mention", "@bob :tada:", []string{"tada"}},
		{"parenthesised", "(:tada:)", []string{"tada"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ScanShortcodes(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ScanShortcodes(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestScanShortcodesCap asserts one message cannot pin an unbounded number of
// emoji rows.
func TestScanShortcodesCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < MaxPerMessage+10; i++ {
		b.WriteString(":name")
		b.WriteByte(byte('a' + i%26))
		b.WriteString(string(rune('a' + i/26)))
		b.WriteString(": ")
	}
	if got := len(ScanShortcodes(b.String())); got != MaxPerMessage {
		t.Fatalf("got %d shortcodes, want the cap %d", got, MaxPerMessage)
	}
}

func TestResolve(t *testing.T) {
	id := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	lookup := fixedLookup(map[string]uuid.UUID{"tada": id})

	out, ids := Resolve("party :tada: time", lookup)
	if want := "party " + Render("tada", id) + " time"; out != want {
		t.Fatalf("Resolve content = %q, want %q", out, want)
	}
	if len(ids) != 1 || ids[0] != id {
		t.Fatalf("Resolve ids = %v, want [%v]", ids, id)
	}
}

// TestResolveLeavesUnknownShortcodes is the "do not corrupt ordinary text" case:
// a Go map literal or a timestamp must come out byte-identical.
func TestResolveLeavesUnknownShortcodes(t *testing.T) {
	lookup := fixedLookup(nil)
	for _, in := range []string{"map[string]int{}", "meet at 09:30:00", "ratio :nope: here"} {
		out, ids := Resolve(in, lookup)
		if out != in {
			t.Fatalf("Resolve(%q) = %q, want unchanged", in, out)
		}
		if len(ids) != 0 {
			t.Fatalf("Resolve(%q) ids = %v, want none", in, ids)
		}
	}
}

// TestResolveStripsClientSuppliedReferences asserts a client cannot mint a
// reference to an emoji it has no permission to use by typing the stored form
// verbatim. The forged id must not survive.
func TestResolveStripsClientSuppliedReferences(t *testing.T) {
	forged := uuid.MustParse("99999999-9999-9999-9999-999999999999")
	real := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	lookup := fixedLookup(map[string]uuid.UUID{"tada": real})

	out, ids := Resolve("look "+Render("tada", forged), lookup)
	if strings.Contains(out, forged.String()) {
		t.Fatalf("forged reference survived: %q", out)
	}
	if want := "look " + Render("tada", real); out != want {
		t.Fatalf("Resolve = %q, want %q", out, want)
	}
	if len(ids) != 1 || ids[0] != real {
		t.Fatalf("ids = %v, want [%v]", ids, real)
	}
}

// TestResolvePreservesInertSpans asserts a rewrite never reaches inside a code
// span, a fence, or a quote — the author is talking about the syntax, not using
// it.
func TestResolvePreservesInertSpans(t *testing.T) {
	id := uuid.New()
	lookup := fixedLookup(map[string]uuid.UUID{"tada": id})

	in := "type `:tada:` to get :tada:\n```\n:tada:\n```\n> :tada:"
	out, ids := Resolve(in, lookup)

	if n := strings.Count(out, Render("tada", id)); n != 1 {
		t.Fatalf("rewrote %d shortcodes, want exactly the one live use: %q", n, out)
	}
	for _, span := range []string{"type `:tada:` to get", "```\n:tada:\n```", "> :tada:"} {
		if !strings.Contains(out, span) {
			t.Fatalf("inert span %q was rewritten: %q", span, out)
		}
	}
	if len(ids) != 1 {
		t.Fatalf("ids = %v, want exactly the one live use", ids)
	}
}

// TestRewriteCannotForgeMention is the collision guard against the @mention
// scanner. Resolution inserts <:name:uuid> into content that the mention parser
// then reads; if that form could ever contain an '@', an emoji name would be a
// mention-injection vector.
func TestRewriteCannotForgeMention(t *testing.T) {
	id := uuid.New()
	lookup := fixedLookup(map[string]uuid.UUID{
		"everyone": id, "here": id, "bob": id, "tada": id,
	})

	// Names chosen to be exactly the strings the mention scanner looks for.
	for _, in := range []string{":everyone:", ":here:", ":bob:", "hi :tada:"} {
		out, _ := Resolve(in, lookup)
		if strings.Contains(out, "@") {
			t.Fatalf("Resolve(%q) = %q, which contains an '@'", in, out)
		}
		if refs := mentions.Scan(out); len(refs) != 0 {
			t.Fatalf("Resolve(%q) = %q produced mentions %v", in, out, refs)
		}
	}
}

// TestResolvePreservesMentions is the converse: rewriting emoji must leave every
// @mention in the message intact and still resolvable.
func TestResolvePreservesMentions(t *testing.T) {
	id := uuid.New()
	lookup := fixedLookup(map[string]uuid.UUID{"tada": id})

	in := "@bob :tada: and @everyone"
	before := mentions.Scan(in)
	out, _ := Resolve(in, lookup)
	after := mentions.Scan(out)

	if !reflect.DeepEqual(before, after) {
		t.Fatalf("mentions changed across resolution: %v -> %v (content %q)", before, after, out)
	}
	if len(after) != 2 {
		t.Fatalf("expected @bob and @everyone, got %v", after)
	}
}

// TestMaskingMatchesMentionScanner pins this package's inert-span rules to the
// mention scanner's, since the two are duplicated implementations of the same
// idea. Each corpus entry places both sigils in the same span: if one package
// starts treating that span as live, exactly one of the assertions fails.
func TestMaskingMatchesMentionScanner(t *testing.T) {
	id := uuid.New()
	lookup := fixedLookup(map[string]uuid.UUID{"tada": id})

	inert := []string{
		"`@bob :tada:`",
		"```\n@bob :tada:\n```",
		"~~~\n@bob :tada:\n~~~",
		"> @bob :tada:",
		`\@bob \:tada:`,
	}
	for _, in := range inert {
		if refs := mentions.Scan(in); len(refs) != 0 {
			t.Fatalf("mentions.Scan(%q) = %v, want none", in, refs)
		}
		if names := ScanShortcodes(in); len(names) != 0 {
			t.Fatalf("ScanShortcodes(%q) = %v, want none", in, names)
		}
		if out, _ := Resolve(in, lookup); out != in {
			t.Fatalf("Resolve(%q) = %q, want unchanged", in, out)
		}
	}

	live := "@bob :tada:"
	if refs := mentions.Scan(live); len(refs) != 1 {
		t.Fatalf("mentions.Scan(%q) = %v, want one", live, refs)
	}
	if names := ScanShortcodes(live); len(names) != 1 {
		t.Fatalf("ScanShortcodes(%q) = %v, want one", live, names)
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"tada", "party_parrot", "a1", strings.Repeat("x", MaxNameLength)} {
		if !ValidName(ok) {
			t.Fatalf("ValidName(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "a", "has space", "colon:name", "at@name", strings.Repeat("x", MaxNameLength+1)} {
		if ValidName(bad) {
			t.Fatalf("ValidName(%q) = true, want false", bad)
		}
	}
}
