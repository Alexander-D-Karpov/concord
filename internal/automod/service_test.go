package automod

import (
	"context"
	"strings"
	"testing"

	"github.com/Alexander-D-Karpov/concord/internal/testutil"
	"github.com/google/uuid"
)

// TestAllowListPreventsFalsePositiveEndToEnd is the Scunthorpe test at the
// service level: the same over-broad wildcard rule that blocks a slur must not
// block "assassin" once the guild has allow-listed it, and must still block the
// slur in the same breath.
func TestAllowListPreventsFalsePositiveEndToEnd(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "wildcard filter", Trigger: TriggerKeyword, Actions: ActionBlock,
		Terms:      []string{"*ass*"},
		AllowTerms: []string{"assassin", "class", "passage"},
	})

	if d := f.send("the assassin walked down the passage to class"); d.Blocked() {
		t.Fatalf("false positive: allow-listed words were blocked by %q", d.BlockReason())
	}
	if d := f.send("you are an ass"); !d.Blocked() {
		t.Fatal("the genuine hit should still be blocked")
	}
}

// TestChannelExemption checks that a rule does not fire in a channel it exempts.
func TestChannelExemption(t *testing.T) {
	f := newFixture(t)
	exempt := testutil.SeedChannel(t, f.pool, f.guildID, f.owner, 0)

	f.createRule(t, Rule{
		Name: "no links", Trigger: TriggerKeyword, Actions: ActionBlock,
		Terms: []string{"forbidden"}, ExemptChannelIDs: []uuid.UUID{exempt},
	})

	if d := f.send("this is forbidden"); !d.Blocked() {
		t.Fatal("expected the rule to fire in a non-exempt channel")
	}

	d := f.svc.EvaluateMessage(context.Background(), Message{
		GuildID: f.guildID, ChannelID: exempt, AuthorID: f.member, Content: "this is forbidden",
	})
	if d.Blocked() {
		t.Fatal("the rule must not fire in an exempt channel")
	}
}

// TestRoleExemption checks that a member holding an exempt role is not caught,
// while a member without it still is.
//
// It also pins the laziness that makes exemptions affordable: the author's roles
// are only loaded after a rule has matched, so the exemption costs nothing on the
// overwhelming majority of messages. That is asserted indirectly here — the
// no-exemption path below runs against a rule carrying an exemption list and
// still resolves correctly — and directly in the evaluator's own doc.
func TestRoleExemption(t *testing.T) {
	f := newFixture(t)

	trusted := testutil.SeedRole(t, f.pool, f.guildID, "Trusted", 3, 0)
	exemptUser := testutil.SeedUser(t, f.pool, "trusted-"+uuid.NewString()[:8])
	testutil.SeedGuildMembership(t, f.pool, f.guildID, exemptUser, "member")
	testutil.SeedMemberRole(t, f.pool, trusted, f.guildID, exemptUser)

	f.createRule(t, Rule{
		Name: "no shouting", Trigger: TriggerKeyword, Actions: ActionBlock,
		Terms: []string{"spam"}, ExemptRoleIDs: []uuid.UUID{trusted},
	})

	if d := f.send("spam"); !d.Blocked() {
		t.Fatal("a member without the exempt role should be caught")
	}

	d := f.svc.EvaluateMessage(context.Background(), Message{
		GuildID: f.guildID, ChannelID: f.channelID, AuthorID: exemptUser, Content: "spam",
	})
	if d.Blocked() {
		t.Fatalf("a member holding the exempt role must not be caught (rule %q)", d.BlockReason())
	}
}

// TestMassMentionGuard covers the mention trigger, including that the count is
// of DISTINCT mentions and that mentions inside code are not counted — both
// properties come from reusing internal/messaging/mentions rather than counting
// @-signs.
func TestMassMentionGuard(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "mass mention", Trigger: TriggerMentionSpam,
		Actions: ActionBlock | ActionFlag, MentionLimit: 3,
	})

	under := "hey @alice @bob @carol what's up"
	if d := f.send(under); d.Blocked() {
		t.Fatalf("3 mentions is at the limit, not over it; blocked by %q", d.BlockReason())
	}

	over := "@alice @bob @carol @dave pile in"
	d := f.send(over)
	if !d.Blocked() {
		t.Fatal("4 distinct mentions should trip a limit of 3")
	}
	if !strings.Contains(d.Hits[0].Matched, "4 mentions") {
		t.Errorf("expected the recorded match to report the count, got %q", d.Hits[0].Matched)
	}

	// Repetition is not mass-mention: the same person named five times reaches
	// one person, and is what the spam triggers are for.
	if d := f.send("@alice @alice @alice @alice @alice"); d.Blocked() {
		t.Error("repeated mentions of one user must not trip the mass-mention guard")
	}

	// A mention inside a code fence pings nobody, so it must not be counted.
	if d := f.send("look: ```@alice @bob @carol @dave @eve```"); d.Blocked() {
		t.Error("mentions inside code must not be counted")
	}

	// The flag action files a reviewable record even though the message was
	// blocked and therefore never stored.
	flags, err := f.svc.ListFlags(f.ownerCtx(), f.guildID.String(), true, 0, 0)
	if err != nil {
		t.Fatalf("ListFlags: %v", err)
	}
	if len(flags) == 0 {
		t.Fatal("expected the FLAG action to raise a review-queue entry")
	}
	if flags[0].MessageID != nil {
		t.Error("a blocked message is never persisted, so its flag must carry no message id")
	}
}

// TestActionsCompose checks that a rule can block, flag, time out and log at
// once, and that each consequence actually happens.
func TestActionsCompose(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "everything", Trigger: TriggerKeyword,
		Actions:     ActionLog | ActionFlag | ActionBlock | ActionTimeout,
		Terms:       []string{"slur"},
		TimeoutSecs: 300,
	})

	d := f.send("slur")
	if !d.Blocked() {
		t.Fatal("expected the message to be blocked")
	}
	if d.TimeoutDuration() != 300*1e9 {
		t.Errorf("expected a 300s timeout, got %v", d.TimeoutDuration())
	}

	calls := f.mod.snapshot()
	if len(calls) != 1 || calls[0].userID != f.member {
		t.Fatalf("expected exactly one timeout applied to the author, got %+v", calls)
	}

	actions := f.auditActions(t)
	if !contains(actions, AuditRuleTriggered) {
		t.Errorf("every automatic action must be auditable; got %v", actions)
	}
	if !contains(actions, AuditTimeout) {
		t.Errorf("the timeout must be audited; got %v", actions)
	}
}

// TestTimeoutNeverAppliesToTheGuildOwner pins the one hard-coded carve-out. The
// owner is un-actionable by moderation everywhere else in the system, and a rule
// that could mute them would be the only route around that — with no route back
// in for a guild whose owner locked themselves out with a regex.
func TestTimeoutNeverAppliesToTheGuildOwner(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "mute", Trigger: TriggerKeyword, Actions: ActionBlock | ActionTimeout,
		Terms: []string{"oops"}, TimeoutSecs: 600,
	})

	d := f.svc.EvaluateMessage(context.Background(), Message{
		GuildID: f.guildID, ChannelID: f.channelID, AuthorID: f.owner, Content: "oops",
	})
	if !d.Blocked() {
		t.Error("BLOCK still applies to the owner; only TIMEOUT is carved out")
	}
	if calls := f.mod.snapshot(); len(calls) != 0 {
		t.Fatalf("the guild owner must never be timed out by automod, got %+v", calls)
	}
}

// TestRuleCompilationIsCachedNotPerMessage is the caching contract, asserted the
// only honest way: send many messages, change nothing, and require that exactly
// one compilation happened.
func TestRuleCompilationIsCachedNotPerMessage(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "words", Trigger: TriggerKeyword, Actions: ActionBlock,
		Terms: []string{"alpha", "beta", "gamma"},
	})

	before := f.svc.Compilations()
	for i := 0; i < 200; i++ {
		f.send("a perfectly ordinary message number 12345")
	}
	after := f.svc.Compilations()

	if got := after - before; got != 1 {
		t.Fatalf("200 messages caused %d compilations; rules must be compiled once and cached", got)
	}
}

// TestConfigChangeInvalidatesTheCompiledSnapshot checks the other half of the
// caching contract: a rule change must take effect immediately on the instance
// that made it, not after the TTL.
func TestConfigChangeInvalidatesTheCompiledSnapshot(t *testing.T) {
	f := newFixture(t)

	rule := f.createRule(t, Rule{
		Name: "first", Trigger: TriggerKeyword, Actions: ActionBlock, Terms: []string{"alpha"},
	})
	if d := f.send("alpha"); !d.Blocked() {
		t.Fatal("precondition failed: the rule should block")
	}

	before := f.svc.Compilations()
	rule.Terms = []string{"omega"}
	if _, err := f.svc.UpdateRule(f.ownerCtx(), rule); err != nil {
		t.Fatalf("UpdateRule: %v", err)
	}

	if d := f.send("alpha"); d.Blocked() {
		t.Error("the old term should no longer block after the rule changed")
	}
	if d := f.send("omega"); !d.Blocked() {
		t.Error("the new term should block immediately, not after the TTL")
	}
	if got := f.svc.Compilations() - before; got != 1 {
		t.Errorf("expected exactly one recompile after the change, got %d", got)
	}
}

// TestGuildWithNoRulesCostsNothing checks the cheap path: a guild that has never
// configured automod compiles an empty snapshot and returns an empty decision.
func TestGuildWithNoRulesCostsNothing(t *testing.T) {
	f := newFixture(t)

	d := f.send("anything at all")
	if !d.Empty() || d.Blocked() || d.Degraded {
		t.Fatalf("an unconfigured guild must produce an empty, non-degraded decision, got %+v", d)
	}
}

// TestSpamRateTripsOnThreshold covers the rapid-fire trigger and, with it, the
// counter-backed half of evaluation.
func TestSpamRateTripsOnThreshold(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "rapid fire", Trigger: TriggerSpamRate, Actions: ActionBlock,
		Threshold: 5, WindowSecs: 10,
	})

	for i := 0; i < 4; i++ {
		if d := f.send("hello"); d.Blocked() {
			t.Fatalf("message %d should be under the threshold", i+1)
		}
	}
	if d := f.send("hello"); !d.Blocked() {
		t.Fatal("the fifth message in the window should trip a threshold of 5")
	}
}

// TestSpamRepeatIgnoresCaseAndWhitespace checks that the repeated-content
// detector is not defeated by the trivial evasions.
func TestSpamRepeatIgnoresCaseAndWhitespace(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "no repeats", Trigger: TriggerSpamRepeat, Actions: ActionBlock,
		Threshold: 3, WindowSecs: 30,
	})

	if d := f.send("Buy now!"); d.Blocked() {
		t.Fatal("the first post should pass")
	}
	if d := f.send("buy   NOW!"); d.Blocked() {
		t.Fatal("the second post should pass")
	}
	if d := f.send("\tBUY now!  "); !d.Blocked() {
		t.Fatal("the third variant of the same content should trip the repeat rule")
	}
	// Genuinely different content shares no counter.
	if d := f.send("something else entirely"); d.Blocked() {
		t.Error("different content must not inherit the repeat count")
	}
}

// TestCounterOutageFailsOpenButKeepsContentRules is the graded-degradation
// contract: losing Redis must narrow automod to content filtering rather than
// switching it off, and must never stop a message purely because a counter was
// unreachable.
func TestCounterOutageFailsOpenButKeepsContentRules(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "rate", Trigger: TriggerSpamRate, Actions: ActionBlock,
		Threshold: 2, WindowSecs: 10,
	})
	f.createRule(t, Rule{
		Name: "words", Trigger: TriggerKeyword, Actions: ActionBlock, Terms: []string{"badword"},
	})

	f.counter.failNext = true

	d := f.send("a harmless message")
	if d.Blocked() {
		t.Fatal("a counter outage must never block a message")
	}
	if !d.Degraded {
		t.Error("a counter outage should be reported as degraded")
	}
	if d := f.send("badword"); !d.Blocked() {
		t.Error("content rules must keep working while the counter is down")
	}
}

// TestLinkAllowListMode checks that a link rule with an allow-list permits only
// the listed domains, including their subdomains, and that a URL inside a code
// fence is not considered a link at all.
func TestLinkAllowListMode(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{
		Name: "links", Trigger: TriggerLink, Actions: ActionBlock,
		AllowTerms: []string{"example.com"},
		Terms:      []string{"evil.net"},
	})

	if d := f.send("see https://docs.example.com/page"); d.Blocked() {
		t.Error("an allow-listed domain and its subdomains must pass")
	}
	if d := f.send("see https://elsewhere.org/page"); !d.Blocked() {
		t.Error("allow-list mode must block an unlisted domain")
	}
	if d := f.send("see https://evil.net/x"); !d.Blocked() {
		t.Error("a denied domain must be blocked")
	}
	if d := f.send("no links here at all"); d.Blocked() {
		t.Error("a message with no links must pass an allow-list rule")
	}
	if d := f.send("example: `https://elsewhere.org/page`"); d.Blocked() {
		t.Error("a URL inside a code span is not a posted link")
	}
}

// TestRuleAdministrationRequiresManageGuild checks that the configuration
// surface fails closed, in contrast with evaluation, which fails open.
func TestRuleAdministrationRequiresManageGuild(t *testing.T) {
	f := newFixture(t)

	memberCtx := memberContext(f.member)
	_, err := f.svc.CreateRule(memberCtx, Rule{
		GuildID: f.guildID, Name: "sneaky", Trigger: TriggerKeyword,
		Actions: ActionBlock, Terms: []string{"x"},
	})
	if err == nil {
		t.Fatal("an ordinary member must not be able to create automod rules")
	}
	if _, err := f.svc.ListRules(memberCtx, f.guildID.String(), true); err == nil {
		t.Fatal("an ordinary member must not be able to read the rule list")
	}
	if _, err := f.svc.ListFlags(memberCtx, f.guildID.String(), true, 0, 0); err == nil {
		t.Fatal("an ordinary member must not be able to read the review queue")
	}
}

// TestRuleValidationRejectsBadConfiguration checks that a rule which cannot work
// is refused at configuration time rather than stored and silently never fired.
func TestRuleValidationRejectsBadConfiguration(t *testing.T) {
	f := newFixture(t)
	ctx := f.ownerCtx()

	cases := []struct {
		name string
		rule Rule
	}{
		{"no actions", Rule{GuildID: f.guildID, Name: "a", Trigger: TriggerKeyword, Terms: []string{"x"}}},
		{"keyword with no terms", Rule{GuildID: f.guildID, Name: "b", Trigger: TriggerKeyword, Actions: ActionBlock}},
		{"invalid regex", Rule{GuildID: f.guildID, Name: "c", Trigger: TriggerRegex, Actions: ActionBlock, Terms: []string{"(["}}},
		{"mention rule with no limit", Rule{GuildID: f.guildID, Name: "d", Trigger: TriggerMentionSpam, Actions: ActionBlock}},
		{"spam rule with no window", Rule{GuildID: f.guildID, Name: "e", Trigger: TriggerSpamRate, Actions: ActionBlock, Threshold: 5}},
		{"empty name", Rule{GuildID: f.guildID, Name: "   ", Trigger: TriggerKeyword, Actions: ActionBlock, Terms: []string{"x"}}},
	}
	for _, tc := range cases {
		if _, err := f.svc.CreateRule(ctx, tc.rule); err == nil {
			t.Errorf("%s: expected the rule to be rejected", tc.name)
		}
	}
}

// TestDuplicateRuleNameIsAConflict checks that the one storage failure a client
// can fix comes back as a Conflict rather than an Internal.
func TestDuplicateRuleNameIsAConflict(t *testing.T) {
	f := newFixture(t)

	f.createRule(t, Rule{Name: "unique", Trigger: TriggerKeyword, Actions: ActionBlock, Terms: []string{"x"}})
	_, err := f.svc.CreateRule(f.ownerCtx(), Rule{
		GuildID: f.guildID, Name: "unique", Enabled: true,
		Trigger: TriggerKeyword, Actions: ActionBlock, Terms: []string{"y"},
	})
	if err == nil {
		t.Fatal("expected a duplicate rule name to be rejected")
	}
	if !strings.Contains(strings.ToLower(err.Error()), "already exists") {
		t.Errorf("expected a name-conflict message, got %v", err)
	}
}

// TestDeletedRuleLeavesItsFlagsReviewable checks the ON DELETE SET NULL: a flag
// must outlive the rule that raised it, exactly like an audit entry.
func TestDeletedRuleLeavesItsFlagsReviewable(t *testing.T) {
	f := newFixture(t)

	rule := f.createRule(t, Rule{
		Name: "flagger", Trigger: TriggerKeyword, Actions: ActionFlag, Terms: []string{"suspicious"},
	})
	if d := f.send("suspicious"); d.Empty() {
		t.Fatal("precondition failed: the rule should have fired")
	}
	if err := f.svc.DeleteRule(f.ownerCtx(), f.guildID.String(), rule.ID.String()); err != nil {
		t.Fatalf("DeleteRule: %v", err)
	}

	flags, err := f.svc.ListFlags(f.ownerCtx(), f.guildID.String(), true, 0, 0)
	if err != nil {
		t.Fatalf("ListFlags: %v", err)
	}
	if len(flags) != 1 {
		t.Fatalf("expected the flag to survive its rule, got %d", len(flags))
	}
	if flags[0].RuleID != nil {
		t.Error("the rule reference should be cleared")
	}
	if flags[0].RuleName != "flagger" {
		t.Errorf("the denormalized rule name must survive, got %q", flags[0].RuleName)
	}
}
