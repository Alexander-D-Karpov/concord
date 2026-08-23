package unfurl

import (
	"fmt"
	"strings"
	"testing"
)

func TestExtractURLs(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{
			name:    "empty content",
			content: "",
			want:    nil,
		},
		{
			name:    "plain url",
			content: "look at https://example.com/page",
			want:    []string{"https://example.com/page"},
		},
		{
			name:    "trailing sentence punctuation is not part of the url",
			content: "see https://example.com/page.",
			want:    []string{"https://example.com/page"},
		},
		{
			name:    "balanced parentheses are kept",
			content: "https://en.wikipedia.org/wiki/Go_(language)",
			want:    []string{"https://en.wikipedia.org/wiki/Go_(language)"},
		},
		{
			name:    "unbalanced closing paren is dropped",
			content: "(see https://example.com/page)",
			want:    []string{"https://example.com/page"},
		},
		{
			name:    "fenced code block is skipped",
			content: "```\ncurl https://example.com/secret\n```",
			want:    nil,
		},
		{
			name:    "unterminated fence swallows the rest",
			content: "before ```\nhttps://example.com/secret",
			want:    nil,
		},
		{
			name:    "url before a fence still counts",
			content: "https://example.com/ok\n```\nhttps://example.com/secret\n```",
			want:    []string{"https://example.com/ok"},
		},
		{
			name:    "inline code span is skipped",
			content: "run `curl https://example.com/secret` please",
			want:    nil,
		},
		{
			name:    "angle brackets suppress",
			content: "quietly <https://example.com/page>",
			want:    nil,
		},
		{
			name:    "duplicates collapse",
			content: "https://example.com/a and https://example.com/a again",
			want:    []string{"https://example.com/a"},
		},
		{
			name:    "duplicates collapse after normalization",
			content: "https://example.com/a?utm_source=x and https://EXAMPLE.com/a#frag",
			want:    []string{"https://example.com/a"},
		},
		{
			name:    "javascript scheme never matches",
			content: "javascript:alert(1) and data:text/html,hi",
			want:    nil,
		},
		{
			name:    "ftp scheme never matches",
			content: "ftp://example.com/file",
			want:    nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExtractURLs(tt.content)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}

// TestExtractURLsTruncatesAtCap proves the per-message cap holds: it is the only
// thing standing between one pasted wall of links and one outbound fetch each.
func TestExtractURLsTruncatesAtCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < MaxURLsPerMessage*3; i++ {
		fmt.Fprintf(&b, "https://example.com/%d ", i)
	}

	got := ExtractURLs(b.String())
	if len(got) != MaxURLsPerMessage {
		t.Fatalf("got %d urls, want the cap of %d", len(got), MaxURLsPerMessage)
	}
	if got[0] != "https://example.com/0" {
		t.Fatalf("truncation should keep the first urls, got %v", got[0])
	}
}

func TestNormalizeURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"lowercases scheme and host", "HTTPS://EXAMPLE.COM/Path", "https://example.com/Path"},
		{"keeps path case", "https://example.com/CaseSensitive", "https://example.com/CaseSensitive"},
		{"drops fragment", "https://example.com/a#section", "https://example.com/a"},
		{"strips utm params", "https://example.com/a?utm_source=x&utm_medium=y", "https://example.com/a"},
		{"strips fbclid", "https://example.com/a?fbclid=z", "https://example.com/a"},
		{"keeps real params", "https://example.com/a?id=7&utm_source=x", "https://example.com/a?id=7"},
		{"sorts remaining params", "https://example.com/a?b=2&a=1", "https://example.com/a?a=1&b=2"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, hash, err := NormalizeURL(tt.in)
			if err != nil {
				t.Fatalf("NormalizeURL(%q): %v", tt.in, err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
			if len(hash) != 64 {
				t.Fatalf("hash %q is not a hex sha256", hash)
			}
		})
	}
}

// TestNormalizeURLIsStableAcrossEquivalentForms is the property the cache key
// depends on: two spellings of the same page must hash identically, or the cache
// fragments and an attacker can inflate it with junk query strings.
func TestNormalizeURLIsStableAcrossEquivalentForms(t *testing.T) {
	_, a, err := NormalizeURL("https://Example.com/page?utm_campaign=spring#top")
	if err != nil {
		t.Fatal(err)
	}
	_, b, err := NormalizeURL("https://example.com/page")
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("equivalent urls hashed differently: %s vs %s", a, b)
	}
}

func TestNormalizeURLRejects(t *testing.T) {
	for _, in := range []string{
		"javascript:alert(1)",
		"data:text/html,hi",
		"ftp://example.com/f",
		"/relative/path",
		"https://",
		"not a url at all",
	} {
		if _, _, err := NormalizeURL(in); err == nil {
			t.Fatalf("NormalizeURL(%q) should have failed", in)
		}
	}
}
