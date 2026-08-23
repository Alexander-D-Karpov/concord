package emoji

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestValidateAccepts pins the shapes a reaction is allowed to take. The flag,
// ZWJ and skin-tone cases are the ones a naive "exactly one pictographic rune"
// check gets wrong, so they are the point of the table.
func TestValidateAccepts(t *testing.T) {
	id := uuid.New()
	cases := []struct {
		name string
		in   string
		want Kind
	}{
		{"plain pictographic", "👍", KindUnicode},
		{"skin tone modifier", "👍🏽", KindUnicode},
		{"variation selector", "❤️", KindUnicode},
		{"regional indicator pair", "🇺🇸", KindUnicode},
		{"zwj family sequence", "👨‍👩‍👧", KindUnicode},
		{"subdivision tag flag", "🏴󠁧󠁢󠁳󠁣󠁴󠁿", KindUnicode},
		{"keycap", "1️⃣", KindUnicode},
		{"dingbat", "✅", KindUnicode},
		{"custom reference", CustomRef(id), KindCustom},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := Validate(tc.in)
			if err != nil {
				t.Fatalf("Validate(%q) = error %v, want ok", tc.in, err)
			}
			if ref.Kind != tc.want {
				t.Fatalf("Validate(%q).Kind = %v, want %v", tc.in, ref.Kind, tc.want)
			}
			if ref.Kind == KindCustom && ref.ID != id {
				t.Fatalf("Validate(%q).ID = %v, want %v", tc.in, ref.ID, id)
			}
		})
	}
}

// TestValidateRejects covers the reasons the column used to accept anything at
// all: prose, multiple emoji, oversized values and malformed custom references.
func TestValidateRejects(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"word", "hello"},
		{"two emoji", "👍👍"},
		{"emoji plus text", "👍!"},
		{"leading text", "a👍"},
		{"three regional indicators", "🇺🇸🇬"},
		{"trailing joiner", "👨‍"},
		{"oversized", strings.Repeat("a", MaxReactionLength+1)},
		{"custom without uuid", "custom:notauuid"},
		{"custom empty", "custom:"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Validate(tc.in); err == nil {
				t.Fatalf("Validate(%q) = ok, want error", tc.in)
			}
		})
	}
}

// TestValidateCanonicalizesCustomReference asserts an upper-case UUID is stored
// in one canonical form. Without this the same emoji written two ways would be
// two distinct reactions under UNIQUE(message_id, user_id, emoji).
func TestValidateCanonicalizesCustomReference(t *testing.T) {
	id := uuid.New()
	ref, err := Validate("custom:" + strings.ToUpper(id.String()))
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if ref.Raw != CustomRef(id) {
		t.Fatalf("Raw = %q, want %q", ref.Raw, CustomRef(id))
	}
}
