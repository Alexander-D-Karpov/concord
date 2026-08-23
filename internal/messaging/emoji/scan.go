package emoji

import (
	"regexp"
	"strings"

	"github.com/google/uuid"
)

const (
	// MinNameLength / MaxNameLength bound a custom emoji name. They are mirrored
	// by the CHECK on custom_emojis.name (migration 032) and by the VARCHAR(32)
	// width; loosening one without the other turns a validation error into a
	// constraint violation at insert time.
	MinNameLength = 2
	MaxNameLength = 32

	// MaxPerMessage caps how many distinct custom emoji one message may resolve.
	//
	// The cap is on the *resolution*, not on rendering: a message may repeat the
	// same emoji freely. Without it a single message could pin an unbounded
	// number of rows into message_custom_emojis and issue an unbounded number of
	// lookups on the send path.
	MaxPerMessage = 20
)

var (
	// shortcodeRE matches the human-typed :name: form.
	//
	// The name class is deliberately the same one the mention scanner uses for a
	// handle, minus the length-1 case, so a client can offer a single
	// autocomplete over both. It excludes ':' (which would make the delimiter
	// ambiguous) and '@' (which would let a name forge a mention once resolved).
	shortcodeRE = regexp.MustCompile(`:([a-zA-Z0-9_]{2,32}):`)

	// resolvedRE matches the stored <:name:uuid> form the server writes.
	resolvedRE = regexp.MustCompile(
		`<:([a-zA-Z0-9_]{2,32}):([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})>`)

	// nameRE is the whole-string form of the name class, used to validate a name
	// at upload time.
	nameRE = regexp.MustCompile(`^[a-zA-Z0-9_]{2,32}$`)
)

// ValidName reports whether name is a legal custom emoji name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

// Render returns the stored form of a custom emoji reference.
//
// The name travels alongside the id so a client can still render something
// readable after the emoji row is deleted — the id alone would leave nothing to
// fall back to.
func Render(name string, id uuid.UUID) string { return "<:" + name + ":" + id.String() + ">" }

// ScanShortcodes returns the distinct :name: shortcodes in content, in
// first-appearance order, ignoring code spans, fenced blocks, block quotes and
// backslash-escaped colons. At most MaxPerMessage names are returned.
func ScanShortcodes(content string) []string {
	var names []string
	seen := make(map[string]bool)
	spliceInert(content, shortcodeRE, func(loc []int, groups []string) (string, bool) {
		if !boundaryOK(content, loc[0], loc[1]) {
			return "", false
		}
		name := groups[1]
		if !seen[name] && len(names) < MaxPerMessage {
			seen[name] = true
			names = append(names, name)
		}
		return "", false
	})
	return names
}

// ScanResolved returns the distinct custom emoji ids referenced by already
// resolved <:name:uuid> spans in content, in first-appearance order.
func ScanResolved(content string) []uuid.UUID {
	var ids []uuid.UUID
	seen := make(map[uuid.UUID]bool)
	spliceInert(content, resolvedRE, func(_ []int, groups []string) (string, bool) {
		id, err := uuid.Parse(groups[2])
		if err != nil || seen[id] {
			return "", false
		}
		seen[id] = true
		ids = append(ids, id)
		return "", false
	})
	return ids
}

// StripResolved rewrites every <:name:uuid> span back to :name:.
//
// It runs before resolution so that the only resolved references in stored
// content are ones this server produced. Without it a client could type
// "<:tada:00000000-0000-0000-0000-000000000000>" verbatim and mint a reference
// to an emoji it has no permission to use — or to one that does not exist.
func StripResolved(content string) string {
	return spliceInert(content, resolvedRE, func(_ []int, groups []string) (string, bool) {
		return ":" + groups[1] + ":", true
	})
}

// Resolve rewrites every :name: shortcode that lookup recognises into the stored
// <:name:uuid> form, and returns the rewritten content together with the ids
// used, in first-appearance order.
//
// Shortcodes lookup does not recognise are left exactly as typed: a message that
// happens to contain ":00:" or a Python slice must survive unchanged. Any
// resolved form already present in content is stripped first (see StripResolved).
//
// lookup is called at most once per distinct name.
func Resolve(content string, lookup func(name string) (uuid.UUID, bool)) (string, []uuid.UUID) {
	content = StripResolved(content)

	var ids []uuid.UUID
	resolved := make(map[string]uuid.UUID)
	missing := make(map[string]bool)

	out := spliceInert(content, shortcodeRE, func(loc []int, groups []string) (string, bool) {
		if !boundaryOK(content, loc[0], loc[1]) {
			return "", false
		}
		name := groups[1]
		if missing[name] {
			return "", false
		}
		id, ok := resolved[name]
		if !ok {
			if len(ids) >= MaxPerMessage {
				return "", false
			}
			id, ok = lookup(name)
			if !ok {
				missing[name] = true
				return "", false
			}
			resolved[name] = id
			ids = append(ids, id)
		}
		return Render(name, id), true
	})
	return out, ids
}

// spliceInert runs fn for every match of re that lies outside an inert span and
// substitutes the replacements fn asks for, returning the rewritten string.
//
// Matching runs against a masked copy of content in which every inert span has
// been blanked, while the replacements are spliced into the original. Masking
// preserves byte length precisely so the two stay index-compatible; that is what
// lets one pass both ignore a code block and keep its exact bytes.
func spliceInert(content string, re *regexp.Regexp, fn func(loc []int, groups []string) (string, bool)) string {
	masked := maskInert(content)
	locs := re.FindAllStringSubmatchIndex(masked, -1)
	if len(locs) == 0 {
		return content
	}

	var b strings.Builder
	b.Grow(len(content))
	prev := 0
	for _, loc := range locs {
		groups := make([]string, len(loc)/2)
		for i := range groups {
			if loc[2*i] >= 0 {
				groups[i] = content[loc[2*i]:loc[2*i+1]]
			}
		}
		repl, ok := fn(loc, groups)
		if !ok {
			continue
		}
		b.WriteString(content[prev:loc[0]])
		b.WriteString(repl)
		prev = loc[1]
	}
	b.WriteString(content[prev:])
	return b.String()
}

// boundaryOK reports whether the shortcode at content[start:end] is delimited on
// both sides by something other than an alphanumeric character.
//
// Without this rule ":30:" in "12:30:00" is a shortcode, and the moment a guild
// creates an emoji named "30" every timestamp anyone types gets rewritten. The
// rule costs the "@bob:tada:" form — a shortcode glued directly to a word — which
// no client emits, since pickers insert emoji surrounded by spaces. Note this is
// the byte before and after, not a rune: every character in the name class is
// ASCII, so a multi-byte rune's trailing byte is never alphanumeric and the
// comparison is safe.
func boundaryOK(content string, start, end int) bool {
	if start > 0 && isAlphanumeric(content[start-1]) {
		return false
	}
	if end < len(content) && isAlphanumeric(content[end]) {
		return false
	}
	return true
}

// isAlphanumeric reports whether b is an ASCII letter or digit.
func isAlphanumeric(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// maskInert blanks every span of content in which a ':' must not be read as an
// emoji delimiter, preserving byte length and line structure.
//
// The rules mirror mentions.maskNonMentionable exactly — fenced blocks, block
// quotes, inline code spans, and a backslash escape before the sigil — because a
// message that merely *shows* ":tada:" in a code sample must not have it
// rewritten out from under the author. See this package's doc comment for why
// the implementation is duplicated rather than imported.
func maskInert(content string) string {
	lines := strings.SplitAfter(content, "\n")
	var b strings.Builder
	b.Grow(len(content))

	inFence := false
	var fenceMarker byte
	var fenceLen int

	for _, line := range lines {
		body, nl := splitTrailingNewline(line)
		trimmed := strings.TrimLeft(body, " \t")

		if inFence {
			if marker, n := fenceRun(trimmed); n >= fenceLen && marker == fenceMarker {
				inFence = false
			}
			b.WriteString(blankString(body))
			b.WriteString(nl)
			continue
		}

		if marker, n := fenceRun(trimmed); n >= 3 {
			inFence = true
			fenceMarker = marker
			fenceLen = n
			b.WriteString(blankString(body))
			b.WriteString(nl)
			continue
		}

		if strings.HasPrefix(trimmed, ">") {
			b.WriteString(blankString(body))
			b.WriteString(nl)
			continue
		}

		b.WriteString(maskEscapes(maskInlineCode(body)))
		b.WriteString(nl)
	}

	return b.String()
}

// splitTrailingNewline separates a line's body from its terminator so masking
// never eats the newline and shifts the line structure.
func splitTrailingNewline(line string) (body, nl string) {
	switch {
	case strings.HasSuffix(line, "\r\n"):
		return line[:len(line)-2], "\r\n"
	case strings.HasSuffix(line, "\n"):
		return line[:len(line)-1], "\n"
	default:
		return line, ""
	}
}

// fenceRun reports the leading fence marker of s ('`' or '~') and how many of
// them start the line. It returns n == 0 when s does not begin with a fence
// character.
func fenceRun(s string) (marker byte, n int) {
	if s == "" || (s[0] != '`' && s[0] != '~') {
		return 0, 0
	}
	marker = s[0]
	for n < len(s) && s[n] == marker {
		n++
	}
	return marker, n
}

// blankString returns a string of spaces the same byte length as s.
func blankString(s string) string { return strings.Repeat(" ", len(s)) }

// blank overwrites out[from:to] with spaces, preserving byte length so every
// offset computed against the original string stays valid.
func blank(out []byte, from, to int) {
	for i := from; i < to && i < len(out); i++ {
		out[i] = ' '
	}
}

// maskInlineCode blanks matched backtick runs within a single line. A run of N
// backticks is closed only by a run of exactly N, which is what lets a span
// delimited by two backticks contain a literal backtick.
func maskInlineCode(line string) string {
	out := []byte(line)
	i := 0
	for i < len(out) {
		if out[i] != '`' {
			i++
			continue
		}
		start := i
		for i < len(out) && out[i] == '`' {
			i++
		}
		n := i - start

		closeEnd, ok := findBacktickRun(out, i, n)
		if !ok {
			// Unclosed run: leave the rest of the line live.
			continue
		}
		blank(out, start, closeEnd)
		i = closeEnd
	}
	return string(out)
}

// findBacktickRun locates the next run of exactly n backticks at or after from
// and returns the index just past it. Runs of a different length are skipped
// rather than treated as a close.
func findBacktickRun(buf []byte, from, n int) (end int, ok bool) {
	i := from
	for i < len(buf) {
		if buf[i] != '`' {
			i++
			continue
		}
		s := i
		for i < len(buf) && buf[i] == '`' {
			i++
		}
		if i-s == n {
			return i, true
		}
	}
	return 0, false
}

// maskEscapes blanks any ':' preceded by an odd number of backslashes, so
// `\:tada:` is inert while `\\:tada:` (an escaped backslash followed by a real
// shortcode) still resolves.
func maskEscapes(line string) string {
	out := []byte(line)
	for i := 1; i < len(out); i++ {
		if out[i] != ':' {
			continue
		}
		backslashes := 0
		for j := i - 1; j >= 0 && out[j] == '\\'; j-- {
			backslashes++
		}
		if backslashes%2 == 1 {
			out[i] = ' '
		}
	}
	return string(out)
}
