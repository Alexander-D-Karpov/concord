package emoji

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// Kind distinguishes the two canonical reaction encodings.
type Kind int

const (
	// KindUnicode is a literal unicode emoji grapheme cluster, stored as itself.
	KindUnicode Kind = iota
	// KindCustom is a reference to a row in custom_emojis, stored as
	// "custom:<uuid>".
	KindCustom
)

// customPrefix introduces the custom-emoji reaction form. It is a prefix rather
// than a separate column so the existing UNIQUE(message_id, user_id, emoji)
// identity keeps working unchanged.
const customPrefix = "custom:"

// MaxReactionLength caps a reaction value in bytes.
//
// 64 is generous for both forms — the longest legal unicode cluster in practice
// is a subdivision flag at 28 bytes, and "custom:" plus a UUID is 43 — but the
// bound exists to stop a caller storing prose in the column, not to be tight.
const MaxReactionLength = 64

// Ref is a validated reaction value. Raw is the canonical string to store; ID is
// set only for KindCustom.
type Ref struct {
	Kind Kind
	Raw  string
	ID   uuid.UUID
}

// IsCustom reports whether r refers to a custom_emojis row.
func (r Ref) IsCustom() bool { return r.Kind == KindCustom }

// Validate parses a reaction value into its canonical form, rejecting anything
// that is neither a single unicode emoji nor a well-formed custom reference.
//
// The unicode rule is "exactly one grapheme cluster", NOT "exactly one
// Extended_Pictographic rune". The latter is the obvious implementation and it
// is wrong: it rejects flags (🇺🇸 is two regional indicators), ZWJ sequences
// (👨‍👩‍👧), skin-tone modifiers and U+FE0F variation selectors — all of which are
// legitimate single reactions that users will type.
//
// The check is hand-rolled from rune ranges rather than pulled from a
// segmentation library. golang.org/x/text is only an indirect dependency and
// rivo/uniseg is absent, so either choice costs a go.mod change; hand-rolling
// keeps the module graph flat. The cost is that the ranges below approximate
// Extended_Pictographic and drift as Unicode adds blocks — a new emoji may be
// refused until the table is widened, which is the safe direction.
//
// Validate does no I/O. A KindCustom ref is syntactically valid but says nothing
// about whether the emoji exists, is available, or may be used here; see
// Service.ValidateReaction for that.
func Validate(s string) (Ref, error) {
	if s == "" {
		return Ref{}, fmt.Errorf("emoji: empty")
	}
	if len(s) > MaxReactionLength {
		return Ref{}, fmt.Errorf("emoji: too long (%d bytes, max %d)", len(s), MaxReactionLength)
	}

	if rest, ok := strings.CutPrefix(s, customPrefix); ok {
		id, err := uuid.Parse(rest)
		if err != nil {
			return Ref{}, fmt.Errorf("emoji: malformed custom reference %q", s)
		}
		// Re-render from the parsed UUID so the stored value is canonical: an
		// upper-case or brace-wrapped id would otherwise be a distinct reaction
		// from the same emoji written normally.
		return Ref{Kind: KindCustom, Raw: customPrefix + id.String(), ID: id}, nil
	}

	if !isSingleEmojiCluster([]rune(s)) {
		return Ref{}, fmt.Errorf("emoji: %q is not a single emoji", s)
	}
	return Ref{Kind: KindUnicode, Raw: s}, nil
}

// CustomRef renders the canonical reaction string for a custom emoji id.
func CustomRef(id uuid.UUID) string { return customPrefix + id.String() }

// Unicode code points with structural meaning inside an emoji cluster.
const (
	zwj             rune = 0x200D // ZERO WIDTH JOINER
	variationSel16  rune = 0xFE0F // emoji presentation selector
	variationSel15  rune = 0xFE0E // text presentation selector
	combiningKeycap rune = 0x20E3
)

// isSingleEmojiCluster reports whether rs is exactly one emoji grapheme cluster.
//
// Three shapes are accepted, in the order they are cheapest to rule out:
//
//  1. exactly two regional indicators — a country flag;
//  2. a keycap sequence — [0-9#*], an optional variation selector, U+20E3;
//  3. one or more pictographic bases joined by ZWJ, each optionally followed by
//     skin-tone modifiers, a variation selector, or tag characters (the
//     subdivision-flag form, 🏴󠁧󠁢󠁳󠁣󠁴󠁿).
//
// Shape 3 is what rejects "👍👍": a second base is only legal after a joiner.
func isSingleEmojiCluster(rs []rune) bool {
	if len(rs) == 0 {
		return false
	}

	if isRegionalIndicator(rs[0]) {
		return len(rs) == 2 && isRegionalIndicator(rs[1])
	}

	if isKeycapBase(rs[0]) {
		switch len(rs) {
		case 2:
			return rs[1] == combiningKeycap
		case 3:
			return (rs[1] == variationSel16 || rs[1] == variationSel15) && rs[2] == combiningKeycap
		default:
			return false
		}
	}

	i := 0
	for {
		if i >= len(rs) || !isPictographic(rs[i]) {
			return false
		}
		i++
		for i < len(rs) && isClusterExtender(rs[i]) {
			i++
		}
		if i == len(rs) {
			return true
		}
		if rs[i] != zwj {
			return false
		}
		i++ // a trailing ZWJ falls through to the !isPictographic check above
	}
}

// isClusterExtender reports whether r may follow a pictographic base without a
// joiner: a skin-tone modifier, a variation selector, or a tag character.
func isClusterExtender(r rune) bool {
	switch {
	case r >= 0x1F3FB && r <= 0x1F3FF: // EMOJI MODIFIER FITZPATRICK TYPE-1-2..6
		return true
	case r == variationSel16 || r == variationSel15:
		return true
	case r >= 0xE0020 && r <= 0xE007F: // TAG characters, used by subdivision flags
		return true
	default:
		return false
	}
}

// isRegionalIndicator reports whether r is one of the 26 REGIONAL INDICATOR
// SYMBOL LETTERs that pair up to form a country flag.
func isRegionalIndicator(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }

// isKeycapBase reports whether r can carry U+20E3 to form a keycap (0-9, # or *).
func isKeycapBase(r rune) bool {
	return (r >= '0' && r <= '9') || r == '#' || r == '*'
}

// pictographicRanges approximates Unicode's Extended_Pictographic property.
//
// It is a hand-maintained table for the reason given on Validate. Ranges are in
// ascending order and searched linearly: the slice is small, the hot entry
// (0x1F300-0x1FAFF, where nearly every real emoji lives) is reachable in a few
// comparisons, and a binary search would not pay for its own complexity here.
var pictographicRanges = [...][2]rune{
	{0x00A9, 0x00A9},   // ©
	{0x00AE, 0x00AE},   // ®
	{0x203C, 0x203C},   // ‼
	{0x2049, 0x2049},   // ⁉
	{0x2122, 0x2122},   // ™
	{0x2139, 0x2139},   // ℹ
	{0x2194, 0x21AA},   // arrows
	{0x231A, 0x231B},   // ⌚⌛
	{0x2328, 0x2328},   // ⌨
	{0x23CF, 0x23CF},   // ⏏
	{0x23E9, 0x23FA},   // media controls
	{0x24C2, 0x24C2},   // Ⓜ
	{0x25AA, 0x25FE},   // geometric shapes
	{0x2600, 0x27BF},   // misc symbols + dingbats
	{0x2934, 0x2935},   // ⤴⤵
	{0x2B00, 0x2BFF},   // misc symbols and arrows
	{0x3030, 0x3030},   // 〰
	{0x303D, 0x303D},   // 〽
	{0x3297, 0x3297},   // ㊗
	{0x3299, 0x3299},   // ㊙
	{0x1F000, 0x1FAFF}, // the emoji planes proper
	{0x1FC00, 0x1FFFD}, // reserved for future emoji blocks
}

// isPictographic reports whether r can begin an emoji cluster.
func isPictographic(r rune) bool {
	for _, rg := range pictographicRanges {
		if r >= rg[0] && r <= rg[1] {
			return true
		}
	}
	return false
}
