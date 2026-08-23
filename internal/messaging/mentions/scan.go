package mentions

import (
	"regexp"
	"sort"
	"strings"
)

// Kind is the target class of a syntactic mention.
type Kind uint8

const (
	// KindUser is an @handle naming a single user.
	KindUser Kind = iota
	// KindRole is an @&name or <@&uuid> naming a guild role.
	KindRole
	// KindEveryone is @everyone: every member of the guild.
	KindEveryone
	// KindHere is @here: every member of the guild who is currently online.
	KindHere
)

// String renders a Kind as the value stored in message_mentions.mention_type.
// The strings are a storage contract (migration 036 CHECKs them), so do not
// rename them.
func (k Kind) String() string {
	switch k {
	case KindRole:
		return "role"
	case KindEveryone:
		return "everyone"
	case KindHere:
		return "here"
	default:
		return "user"
	}
}

// Ref is one mention as it appears in the text, before any database lookup or
// permission check. Handle is the user handle for KindUser, and either a role
// name or a role UUID in string form for KindRole; it is empty for KindEveryone
// and KindHere.
type Ref struct {
	Kind   Kind
	Handle string
}

var (
	// broadRE matches @everyone / @here. It is applied to the masked text before
	// userRE so that "@everyone" is not also harvested as the user handle
	// "everyone".
	broadRE = regexp.MustCompile(`(?i)@(everyone|here)\b`)

	// roleRE matches the two role forms. The first alternative is the explicit id
	// form a client emits (<@&uuid>); the second is the human-typed sigil form.
	//
	// The bare form deliberately excludes spaces. Allowing them (as an earlier
	// draft did, with [a-zA-Z0-9_ -]{1,32}) makes "@&admin lunch?" mention a role
	// named "admin lunch" if one happens to exist, and silently retargets as soon
	// as somebody creates such a role. A role whose name contains a space is
	// mentionable through the id form, which is what clients send anyway.
	//
	// The `&` sigil is what separates a role named "admin" from the user @admin.
	// A bare @name with a users-then-roles fallback was rejected: renaming a user
	// would then silently redirect existing mentions to a role.
	roleRE = regexp.MustCompile(`<@&([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})>|@&([a-zA-Z0-9_-]{1,32})`)

	// userRE matches an @handle of 1-32 word characters. Unchanged from the
	// original parser so existing handles keep resolving identically.
	userRE = regexp.MustCompile(`@([a-zA-Z0-9_]{1,32})`)
)

// Scan extracts every mention reference from content, ignoring anything inside a
// fenced code block, an inline code span, or a block quote, and honouring a
// backslash escape before the sigil.
//
// This masking is a correctness requirement, not a nicety: without it a message
// that merely *quotes* "@everyone" in a code sample pings the entire guild, and
// there is no way to talk about the syntax without triggering it. Masking
// happens first and replaces the ignored spans with spaces, so the second stage
// is a plain regex pass over text that can no longer contain a live mention.
//
// The returned refs are deduplicated and in first-appearance order. Handles are
// returned with their original casing; resolution lowercases them.
func Scan(content string) []Ref {
	masked := maskNonMentionable(content)

	// Refs are collected with their byte offset and sorted at the end. The three
	// patterns have to run in a fixed order -- broad, then role, then user, each
	// blanking what it matched so the looser next pattern cannot re-read the same
	// bytes as something else -- but that order is an artifact of the matching,
	// not of the message. Sorting restores document order, which is what a caller
	// rendering the mention list expects.
	type located struct {
		pos int
		ref Ref
	}
	var found []located
	seen := make(map[Ref]bool)
	add := func(pos int, r Ref) {
		if seen[r] {
			return
		}
		seen[r] = true
		found = append(found, located{pos: pos, ref: r})
	}

	masked = replaceMatches(masked, broadRE, func(pos int, groups []string) {
		if strings.EqualFold(groups[1], "here") {
			add(pos, Ref{Kind: KindHere})
			return
		}
		add(pos, Ref{Kind: KindEveryone})
	})

	masked = replaceMatches(masked, roleRE, func(pos int, groups []string) {
		handle := groups[1]
		if handle == "" {
			handle = groups[2]
		}
		if handle != "" {
			add(pos, Ref{Kind: KindRole, Handle: handle})
		}
	})

	replaceMatches(masked, userRE, func(pos int, groups []string) {
		add(pos, Ref{Kind: KindUser, Handle: groups[1]})
	})

	if len(found) == 0 {
		return nil
	}
	sort.Slice(found, func(i, j int) bool { return found[i].pos < found[j].pos })
	refs := make([]Ref, len(found))
	for i, f := range found {
		refs[i] = f.ref
	}
	return refs
}

// replaceMatches runs fn for every match of re in s, passing the match's start
// offset, and returns s with each matched span blanked so a later, looser
// pattern cannot match the same bytes.
func replaceMatches(s string, re *regexp.Regexp, fn func(pos int, groups []string)) string {
	locs := re.FindAllStringSubmatchIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	out := []byte(s)
	for _, loc := range locs {
		groups := make([]string, len(loc)/2)
		for i := range groups {
			if loc[2*i] >= 0 {
				groups[i] = s[loc[2*i]:loc[2*i+1]]
			}
		}
		fn(loc[0], groups)
		blank(out, loc[0], loc[1])
	}
	return string(out)
}

// blank overwrites out[from:to] with spaces, preserving byte length so every
// offset computed against the original string stays valid.
func blank(out []byte, from, to int) {
	for i := from; i < to && i < len(out); i++ {
		out[i] = ' '
	}
}

// maskNonMentionable blanks every span of content in which an @ must not be read
// as a mention, preserving the length and line structure of the input.
//
// The rules, applied per line in one left-to-right pass:
//
//  1. Fenced block: a line whose first non-space run is ``` or ~~~ opens a
//     block; the next line opening with the same marker (or EOF) closes it.
//     Every line from the opening fence through the closing fence is blanked.
//  2. Block quote: a line whose first non-space character is '>' is blanked.
//     Quoting someone else's @everyone must not re-fire it.
//  3. Inline code: a run of N backticks closed by the next run of exactly N
//     backticks on the same line is blanked, delimiters included.
//  4. Escape: a backslash immediately before '@' blanks the '@'.
//
// Unclosed inline runs are left intact, which matches how every Markdown
// renderer treats them; an unclosed *fence* swallows the rest of the message,
// which is also what renderers do and is the fail-safe direction.
func maskNonMentionable(content string) string {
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
func blankString(s string) string {
	return strings.Repeat(" ", len(s))
}

// maskInlineCode blanks matched backtick runs within a single line. A run of N
// backticks is closed only by a run of exactly N, which is what lets “a ` b“
// contain a literal backtick.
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
			// Unclosed run: leave the rest of the line mentionable.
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

// maskEscapes blanks any '@' preceded by an odd number of backslashes, so
// `\@everyone` is inert while `\\@everyone` (an escaped backslash followed by a
// real mention) still fires.
func maskEscapes(line string) string {
	out := []byte(line)
	for i := 1; i < len(out); i++ {
		if out[i] != '@' {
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
