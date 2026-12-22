package discord

import (
	"encoding/json"
	"testing"

	"github.com/flintwillow-software/opennavi/connector"
)

// TestDiscordGatewayMentionOnlyIgnoresEveryone pins ADR 0054 d5: a MentionOnly
// subscription is addressed by a real mention of THIS bot, and @everyone widens
// the audience rather than addressing the bot, so it must not qualify.
//
// dispatch is called directly with the inner MESSAGE_CREATE object the loop
// has already unwrapped (the {op,t,d} envelope is gatewayPayload's business,
// which TestDiscordGatewayEnqueuesAMatchingMessage covers), so no goroutine and
// no wait is needed.
func TestDiscordGatewayMentionOnlyIgnoresEveryone(t *testing.T) {
	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{{
		Name:        "loud",
		Guilds:      []string{"g1"},
		Events:      []EventKind{EventMessageCreate},
		MentionOnly: true,
	}}
	c := New(cfg)
	ts := &fakeTS{}
	deps := connector.Deps{Log: discardLogger(), ThoughtSystem: ts}
	seen, err := newSeenStore(nil) // db nil: the in-memory seen-set
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}

	// (a) @everyone with no mention of the bot: not addressed to it.
	everyone := json.RawMessage(`{"id":"msg-everyone","channel_id":"c1","guild_id":"g1","content":"@everyone standup","author":{"id":"u1","username":"alice","bot":false},"mentions":[],"mention_everyone":true}`)
	c.dispatch(deps, seen, "bot-1", everyone)
	if n := ts.count(); n != 0 {
		t.Fatalf("enqueued %d thoughts for an @everyone message, want 0 — @everyone does not mention the bot", n)
	}

	// (b) a real mention of the bot: this is inbound work. A distinct message
	// id, because the seen-set dedupes by (subscription, event id).
	mention := json.RawMessage(`{"id":"msg-mention","channel_id":"c1","guild_id":"g1","content":"<@bot-1> hello","author":{"id":"u1","username":"alice","bot":false},"mentions":[{"id":"bot-1"}],"mention_everyone":false}`)
	c.dispatch(deps, seen, "bot-1", mention)
	if n := ts.count(); n != 1 {
		t.Fatalf("enqueued %d thoughts for a mention of the bot, want 1", n)
	}
}
