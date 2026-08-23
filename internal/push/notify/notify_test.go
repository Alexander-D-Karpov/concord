package notify

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

var (
	author    = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	recipient = uuid.MustParse("22222222-2222-2222-2222-222222222222")
	now       = time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC)
)

// lvl builds a level-only override; the common case in the tables below.
func lvl(l Level) *Override { return &Override{Level: l} }

// mutedUntil builds an override whose only content is a mute deadline.
func mutedUntil(d time.Duration) *Override {
	t := now.Add(d)
	return &Override{MuteUntil: &t}
}

func TestParseLevel(t *testing.T) {
	cases := map[string]Level{
		"all":      LevelAll,
		"mentions": LevelMentions,
		"nothing":  LevelNothing,
		"default":  LevelDefault,
		"":         LevelDefault,
		"garbage":  LevelDefault,
		"ALL":      LevelDefault, // values are stored lowercase; no case folding
	}
	for in, want := range cases {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolvePrecedence(t *testing.T) {
	tests := []struct {
		name  string
		scope Scope
		want  Level
	}{
		{
			name:  "empty chain falls back to all",
			scope: Scope{},
			want:  LevelAll,
		},
		{
			name:  "guild default applies when nothing else is set",
			scope: Scope{GuildDefault: LevelMentions},
			want:  LevelMentions,
		},
		{
			name:  "user default beats guild default",
			scope: Scope{UserDefault: lvl(LevelAll), GuildDefault: LevelMentions},
			want:  LevelAll,
		},
		{
			name:  "guild override beats user default",
			scope: Scope{Guild: lvl(LevelMentions), UserDefault: lvl(LevelAll)},
			want:  LevelMentions,
		},
		{
			name: "channel override beats everything",
			scope: Scope{
				Channel:     lvl(LevelNothing),
				Guild:       lvl(LevelMentions),
				UserDefault: lvl(LevelAll),
			},
			want: LevelNothing,
		},
		{
			name: "an explicit default at a specific layer defers to the next",
			scope: Scope{
				Channel: lvl(LevelDefault),
				Guild:   lvl(LevelMentions),
			},
			want: LevelMentions,
		},
		{
			name: "an empty level (NULL column) defers to the next layer",
			scope: Scope{
				Channel: &Override{Level: ""},
				Guild:   lvl(LevelNothing),
			},
			want: LevelNothing,
		},
		{
			name: "a row that only sets a mute does not fix the level",
			scope: Scope{
				Channel:      mutedUntil(time.Hour),
				GuildDefault: LevelMentions,
			},
			want: LevelMentions,
		},
		{
			name:  "guild default of nothing is ignored",
			scope: Scope{GuildDefault: LevelNothing},
			want:  LevelAll,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _, _ := Resolve(tc.scope)
			if got != tc.want {
				t.Errorf("Resolve() level = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveFoldsMuteAndSuppress(t *testing.T) {
	near := now.Add(time.Minute)
	far := now.Add(time.Hour)

	// A channel row that merely names a level must not cancel a guild-wide mute:
	// that is why mute is folded across layers instead of taken from the winner.
	scope := Scope{
		Channel:     lvl(LevelAll),
		Guild:       &Override{MuteUntil: &far},
		UserDefault: &Override{MuteUntil: &near, SuppressEveryone: true},
	}
	level, mute, suppress := Resolve(scope)

	if level != LevelAll {
		t.Errorf("level = %q, want %q", level, LevelAll)
	}
	if mute == nil || !mute.Equal(far) {
		t.Errorf("mute = %v, want the furthest-out deadline %v", mute, far)
	}
	if !suppress {
		t.Error("suppress = false, want true: suppress_everyone is OR-folded across layers")
	}
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name       string
		scope      Scope
		sig        Signal
		wantNotify bool
		wantReason Reason
	}{
		{
			name:       "author is never notified about their own message",
			sig:        Signal{AuthorID: recipient},
			wantReason: ReasonSelf,
		},
		{
			name:       "blocked author does not notify, even on a direct mention",
			sig:        Signal{AuthorID: author, AuthorBlocked: true, MentionsUser: true},
			wantReason: ReasonBlocked,
		},
		{
			name:       "blocked beats an explicit all level",
			scope:      Scope{Channel: lvl(LevelAll)},
			sig:        Signal{AuthorID: author, AuthorBlocked: true},
			wantReason: ReasonBlocked,
		},
		{
			name:       "live mute outranks an explicit all",
			scope:      Scope{Channel: lvl(LevelAll), Guild: mutedUntil(time.Hour)},
			sig:        Signal{AuthorID: author},
			wantReason: ReasonMuted,
		},
		{
			name:       "live mute outranks a direct mention",
			scope:      Scope{Channel: mutedUntil(time.Hour)},
			sig:        Signal{AuthorID: author, MentionsUser: true},
			wantReason: ReasonMuted,
		},
		{
			name:       "expired mute is inert",
			scope:      Scope{Channel: mutedUntil(-time.Second)},
			sig:        Signal{AuthorID: author},
			wantNotify: true,
			wantReason: ReasonAll,
		},
		{
			name:       "level nothing silences an ordinary message",
			scope:      Scope{Channel: lvl(LevelNothing)},
			sig:        Signal{AuthorID: author},
			wantReason: ReasonLevelNothing,
		},
		{
			name:       "level nothing silences a direct mention too",
			scope:      Scope{Channel: lvl(LevelNothing)},
			sig:        Signal{AuthorID: author, MentionsUser: true},
			wantReason: ReasonLevelNothing,
		},
		{
			name:       "level mentions drops an unmentioned message",
			scope:      Scope{Guild: lvl(LevelMentions)},
			sig:        Signal{AuthorID: author},
			wantReason: ReasonNotMentioned,
		},
		{
			name:       "level mentions passes a direct mention",
			scope:      Scope{Guild: lvl(LevelMentions)},
			sig:        Signal{AuthorID: author, MentionsUser: true},
			wantNotify: true,
			wantReason: ReasonMention,
		},
		{
			name:       "level mentions passes a role mention",
			scope:      Scope{Guild: lvl(LevelMentions)},
			sig:        Signal{AuthorID: author, MentionsRole: true},
			wantNotify: true,
			wantReason: ReasonMention,
		},
		{
			name:       "level mentions passes an everyone",
			scope:      Scope{Guild: lvl(LevelMentions)},
			sig:        Signal{AuthorID: author, MentionsEveryone: true},
			wantNotify: true,
			wantReason: ReasonMention,
		},
		{
			name:       "here reaches an online recipient",
			scope:      Scope{Guild: lvl(LevelMentions)},
			sig:        Signal{AuthorID: author, MentionsHere: true, RecipientOnline: true},
			wantNotify: true,
			wantReason: ReasonMention,
		},
		{
			name:       "here does not reach an offline recipient",
			scope:      Scope{Guild: lvl(LevelMentions)},
			sig:        Signal{AuthorID: author, MentionsHere: true, RecipientOnline: false},
			wantReason: ReasonNotMentioned,
		},
		{
			name:       "guild default of mentions quiets an unmentioned message",
			scope:      Scope{GuildDefault: LevelMentions},
			sig:        Signal{AuthorID: author},
			wantReason: ReasonNotMentioned,
		},
		{
			name:       "user default of all overrides a guild default of mentions",
			scope:      Scope{UserDefault: lvl(LevelAll), GuildDefault: LevelMentions},
			sig:        Signal{AuthorID: author},
			wantNotify: true,
			wantReason: ReasonAll,
		},
		{
			name:       "no chain at all notifies",
			sig:        Signal{AuthorID: author},
			wantNotify: true,
			wantReason: ReasonAll,
		},

		// suppress_everyone: downgrades the broad ping, never silences the scope.
		{
			name:       "suppress_everyone drops a broad-only ping at level mentions",
			scope:      Scope{Guild: lvl(LevelMentions), UserDefault: &Override{SuppressEveryone: true}},
			sig:        Signal{AuthorID: author, MentionsEveryone: true},
			wantReason: ReasonSuppressEveryone,
		},
		{
			name:       "suppress_everyone drops a here ping at level mentions",
			scope:      Scope{Guild: lvl(LevelMentions), UserDefault: &Override{SuppressEveryone: true}},
			sig:        Signal{AuthorID: author, MentionsHere: true, RecipientOnline: true},
			wantReason: ReasonSuppressEveryone,
		},
		{
			name:  "suppress_everyone does not block a direct mention in the same message",
			scope: Scope{Guild: lvl(LevelMentions), UserDefault: &Override{SuppressEveryone: true}},
			sig: Signal{
				AuthorID: author, MentionsEveryone: true, MentionsUser: true,
			},
			wantNotify: true,
			wantReason: ReasonMention,
		},
		{
			name:  "suppress_everyone does not block a role mention in the same message",
			scope: Scope{Guild: lvl(LevelMentions), UserDefault: &Override{SuppressEveryone: true}},
			sig: Signal{
				AuthorID: author, MentionsEveryone: true, MentionsRole: true,
			},
			wantNotify: true,
			wantReason: ReasonMention,
		},
		{
			// The regression this rule exists for: a recipient on "all" receives
			// every message, so an @everyone must not be the one thing that
			// silences them.
			name:       "suppress_everyone does not silence a level-all recipient",
			scope:      Scope{Channel: lvl(LevelAll), UserDefault: &Override{SuppressEveryone: true}},
			sig:        Signal{AuthorID: author, MentionsEveryone: true},
			wantNotify: true,
			wantReason: ReasonAll,
		},
		{
			name:       "suppress_everyone is irrelevant without a broad mention",
			scope:      Scope{Guild: lvl(LevelMentions), UserDefault: &Override{SuppressEveryone: true}},
			sig:        Signal{AuthorID: author},
			wantReason: ReasonNotMentioned,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := Decide(now, recipient, tc.scope, tc.sig)
			if got != tc.wantNotify {
				t.Errorf("Decide() notify = %v, want %v (reason %q)", got, tc.wantNotify, reason)
			}
			if reason != tc.wantReason {
				t.Errorf("Decide() reason = %q, want %q", reason, tc.wantReason)
			}
		})
	}
}

// TestDecideGateOrder pins the relative precedence of the four gates by giving
// every one of them a reason to fire at once and asserting which wins.
func TestDecideGateOrder(t *testing.T) {
	scope := Scope{
		Channel:     lvl(LevelNothing),
		Guild:       mutedUntil(time.Hour),
		UserDefault: &Override{SuppressEveryone: true},
	}
	sig := Signal{
		AuthorID: author, AuthorBlocked: true,
		MentionsUser: true, MentionsEveryone: true, RecipientOnline: true,
	}

	if _, reason := Decide(now, recipient, scope, sig); reason != ReasonBlocked {
		t.Fatalf("blocked must outrank mute, level and suppression; got %q", reason)
	}

	sig.AuthorBlocked = false
	if _, reason := Decide(now, recipient, scope, sig); reason != ReasonMuted {
		t.Fatalf("mute must outrank level and suppression; got %q", reason)
	}

	scope.Guild = nil
	if _, reason := Decide(now, recipient, scope, sig); reason != ReasonLevelNothing {
		t.Fatalf("level nothing must outrank suppression; got %q", reason)
	}

	// And self outranks everything, including a block.
	sig.AuthorBlocked = true
	if _, reason := Decide(now, recipient, scope, Signal{AuthorID: recipient, AuthorBlocked: true}); reason != ReasonSelf {
		t.Fatalf("self must be the first gate; got %q", reason)
	}
}

// TestDecideIsPure guards the property the whole package is built on: the same
// inputs must always give the same answer, with no clock read inside.
func TestDecideIsPure(t *testing.T) {
	scope := Scope{Guild: lvl(LevelMentions), UserDefault: mutedUntil(time.Hour)}
	sig := Signal{AuthorID: author, MentionsUser: true}

	first, firstReason := Decide(now, recipient, scope, sig)
	time.Sleep(time.Millisecond)
	second, secondReason := Decide(now, recipient, scope, sig)

	if first != second || firstReason != secondReason {
		t.Fatalf("Decide is not deterministic: (%v,%q) then (%v,%q)",
			first, firstReason, second, secondReason)
	}
}
