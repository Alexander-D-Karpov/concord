package mentions

import (
	"reflect"
	"testing"
)

func user(h string) Ref   { return Ref{Kind: KindUser, Handle: h} }
func role(h string) Ref   { return Ref{Kind: KindRole, Handle: h} }
func everyone() Ref       { return Ref{Kind: KindEveryone} }
func here() Ref           { return Ref{Kind: KindHere} }
func none() []Ref         { return nil }
func refs(r ...Ref) []Ref { return r }

func TestScan(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []Ref
	}{
		{
			name:    "plain user mention",
			content: "hey @alice can you look",
			want:    refs(user("alice")),
		},
		{
			name:    "everyone and here",
			content: "@everyone standup now, @here if you are around",
			want:    refs(everyone(), here()),
		},
		{
			name:    "everyone is not also read as a user handle",
			content: "@everyone",
			want:    refs(everyone()),
		},
		{
			name:    "everyone is case insensitive",
			content: "@EveryOne @HERE",
			want:    refs(everyone(), here()),
		},
		{
			name:    "everyone needs a word boundary",
			content: "@everyoneelse",
			want:    refs(user("everyoneelse")),
		},
		{
			name:    "role by name",
			content: "ping @&moderators please",
			want:    refs(role("moderators")),
		},
		{
			name:    "role by id",
			content: "ping <@&0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9> please",
			want:    refs(role("0a1b2c3d-4e5f-6071-8293-a4b5c6d7e8f9")),
		},
		{
			name:    "role sigil does not also produce a user mention",
			content: "@&admin",
			want:    refs(role("admin")),
		},
		{
			name:    "role name stops at whitespace",
			content: "@&admin lunch?",
			want:    refs(role("admin")),
		},
		{
			name:    "duplicates collapse",
			content: "@alice @alice @everyone @everyone",
			want:    refs(user("alice"), everyone()),
		},
		{
			name:    "mixed kinds keep first-appearance order",
			content: "@everyone ping @&mods and @bob",
			want:    refs(everyone(), role("mods"), user("bob")),
		},
		{
			name:    "email-ish text still matches, as it did before",
			content: "mail bob@example.com",
			want:    refs(user("example")),
		},

		// --- masking: the bar this rewrite exists to clear ---
		{
			name:    "everyone inside a fenced block does not ping",
			content: "look at this:\n```\n@everyone is the syntax\n```\ndone",
			want:    none(),
		},
		{
			name:    "tilde fence also masks",
			content: "~~~\n@everyone\n~~~",
			want:    none(),
		},
		{
			name:    "indented fence still opens a block",
			content: "  ```js\n  @everyone\n  ```",
			want:    none(),
		},
		{
			name:    "a fence with a language tag still masks",
			content: "```go\nconst s = \"@everyone\"\n```",
			want:    none(),
		},
		{
			name:    "an unclosed fence masks to end of message",
			content: "```\n@everyone\nstill inside @alice",
			want:    none(),
		},
		{
			name:    "text after a closed fence is live again",
			content: "```\n@everyone\n```\nnow @alice",
			want:    refs(user("alice")),
		},
		{
			name:    "a tilde fence is not closed by backticks",
			content: "~~~\n@everyone\n```\n@bob",
			want:    none(),
		},
		{
			name:    "inline code masks",
			content: "type `@everyone` to ping the guild",
			want:    none(),
		},
		{
			name:    "double-backtick inline code masks",
			content: "``@here and a ` backtick`` ok",
			want:    none(),
		},
		{
			name:    "inline code only masks inside the span",
			content: "`@everyone` but @alice is real",
			want:    refs(user("alice")),
		},
		{
			name:    "an unclosed inline run leaves the rest live",
			content: "` @alice",
			want:    refs(user("alice")),
		},
		{
			name:    "block quote masks",
			content: "> he said @everyone\nbut I disagree",
			want:    none(),
		},
		{
			name:    "block quote only masks its own line",
			content: "> @everyone\n@alice look",
			want:    refs(user("alice")),
		},
		{
			name:    "backslash escape neutralizes the sigil",
			content: `\@everyone is how you write it`,
			want:    none(),
		},
		{
			name:    "an escaped backslash does not escape the sigil",
			content: `\\@everyone`,
			want:    refs(everyone()),
		},
		{
			name:    "escape works for user handles too",
			content: `\@alice`,
			want:    none(),
		},
		{
			name:    "crlf line endings are handled",
			content: "```\r\n@everyone\r\n```\r\n@alice",
			want:    refs(user("alice")),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Scan(tc.content)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Scan(%q)\n got: %#v\nwant: %#v", tc.content, got, tc.want)
			}
		})
	}
}

// TestScanNeverPingsQuotedSyntax is the property statement of the masking rules:
// no matter which quoting form is used, documenting the @everyone syntax must not
// notify the guild.
func TestScanNeverPingsQuotedSyntax(t *testing.T) {
	forms := []string{
		"`@everyone`",
		"``@everyone``",
		"```\n@everyone\n```",
		"~~~\n@everyone\n~~~",
		"> @everyone",
		`\@everyone`,
		"   > quoting @everyone",
	}
	for _, f := range forms {
		if got := Scan(f); len(got) != 0 {
			t.Errorf("Scan(%q) produced %#v, want no refs", f, got)
		}
	}
}

func TestKindString(t *testing.T) {
	// These strings are CHECKed by migration 036; a rename is a storage break.
	cases := map[Kind]string{
		KindUser:     "user",
		KindRole:     "role",
		KindEveryone: "everyone",
		KindHere:     "here",
	}
	for k, want := range cases {
		if got := k.String(); got != want {
			t.Errorf("Kind(%d).String() = %q, want %q", k, got, want)
		}
	}
}
