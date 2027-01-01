package huly

import (
	"context"
	"database/sql"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/flintwillow-software/opennavi/connector"
)

// naviPersonID is the fake's own Person id — the id the session resolves to and
// the one a mention must embed to match.
const naviPersonID = "6aa2a3038376b1c099c0403d"

// chatMessage is a channel-message document as Huly stores it: the channel is
// both `space` and `attachedTo`, the parent's class is `chunter:class:Channel`.
func chatMessage(f *fakeHuly, id, channelID string, createdOn int64, body string) {
	f.chatMessages = append(f.chatMessages, map[string]any{
		"_id": id, "_class": classChatMessage, "space": channelID,
		"attachedTo": channelID, "attachedToClass": classChannel,
		"collection": collectionMessages, "createdBy": "social-9", "modifiedBy": "social-9",
		"message": body, "createdOn": createdOn,
	})
}

// chatChannel seeds one named channel in the fake.
func chatChannel(f *fakeHuly, id, name string) {
	f.channels = append(f.channels, map[string]any{
		"_id": id, "_class": classChannel, "name": name, "topic": name,
		"members": []any{"acct-uuid"}, "modifiedOn": 1000,
	})
}

// TestInboundChatMentionEnqueuesThought is the chat half of the pick-up path: a
// channel message that mentions this navi becomes a chat_message thought, with
// the channel named on its metadata.
func TestInboundChatMentionEnqueuesThought(t *testing.T) {
	f := newFakeHuly(t)
	chatChannel(f, "chunter:space:General", "general")
	chatMessage(f, "chat-1", "chunter:space:General", 5000, mentionMarkup(naviPersonID))
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "chat", Events: []EventKind{EventChatMessage},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["event"] != string(EventChatMessage) {
		t.Errorf("event = %q, want %s", got.Metadata["event"], EventChatMessage)
	}
	if got.Metadata["channel"] != "general" {
		t.Errorf("channel = %q, want general", got.Metadata["channel"])
	}
	if want := "huly-chat-chat_message-chat-1"; got.ID != want {
		t.Errorf("thought id = %q, want %q", got.ID, want)
	}
}

// TestInboundChatWithoutMentionIsDropped pins the mention gate: a channel
// message that does not mention the navi is not work when the subscription is
// not narrowed to a channel.
func TestInboundChatWithoutMentionIsDropped(t *testing.T) {
	f := newFakeHuly(t)
	chatChannel(f, "chunter:space:General", "general")
	chatMessage(f, "chat-2", "chunter:space:General", 5000,
		`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"just chatting"}]}]}`)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "chat", Events: []EventKind{EventChatMessage},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 0 {
		t.Fatalf("enqueued %d thoughts, want 0 for an unmentioned message", ts.count())
	}
}

// TestInboundChatChannelNarrowingTakesEveryMessage pins the channel narrowing:
// a subscription declared for one channel takes any message in it, no mention
// needed, and ignores another channel's messages.
func TestInboundChatChannelNarrowingTakesEveryMessage(t *testing.T) {
	f := newFakeHuly(t)
	chatChannel(f, "chunter:space:General", "general")
	chatChannel(f, "chunter:space:Random", "random")
	chatMessage(f, "chat-3", "chunter:space:General", 5000,
		`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"in general"}]}]}`)
	chatMessage(f, "chat-4", "chunter:space:Random", 5000,
		`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"in random"}]}]}`)
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "chat", Channel: "general", Events: []EventKind{EventChatMessage},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want 1 (general only)", ts.count())
	}
	if got := ts.GetThoughts()[0]; got.Metadata["channel"] != "general" {
		t.Errorf("channel = %q, want general", got.Metadata["channel"])
	}
}

// TestInboundChatMessageIsNotAnIssueComment pins the class disambiguation: a
// channel message that mentions the navi must not ALSO be emitted as an issue
// mention — an issue comment and a channel message are the same ChatMessage
// class, and only the parent's class tells them apart.
func TestInboundChatMessageIsNotAnIssueComment(t *testing.T) {
	f := newFakeHuly(t)
	chatChannel(f, "chunter:space:General", "general")
	chatMessage(f, "chat-5", "chunter:space:General", 5000, mentionMarkup(naviPersonID))
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "chat", Events: []EventKind{EventChatMessage, EventIssueMentioned},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want exactly 1 (the chat event, not also an issue mention)", ts.count())
	}
	if got := ts.GetThoughts()[0]; got.Metadata["event"] != string(EventChatMessage) {
		t.Errorf("event = %q, want %s", got.Metadata["event"], EventChatMessage)
	}
}

// TestInboundChatSeenSetIsDurable pins ADR 0023 decision 5 for the chat kind: a
// redelivered channel message is suppressed across a restart, because the
// seen-set is persisted rather than held in RAM.
func TestInboundChatSeenSetIsDurable(t *testing.T) {
	f := newFakeHuly(t)
	chatChannel(f, "chunter:space:General", "general")
	chatMessage(f, "chat-6", "chunter:space:General", 12000, mentionMarkup(naviPersonID))

	db, err := sql.Open("sqlite", "file:"+t.TempDir()+"/chat-seen.db")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	ts := &fakeTS{}
	sub := []Subscription{{Name: "chat", Events: []EventKind{EventChatMessage}}}
	cfg := Config{Subscriptions: sub}

	c := inboundClient(t, f, cfg)
	c.stateDB = db
	cl, _ := c.live.Get()
	c.cfg.PollInterval = time.Hour
	seen1, interval, err := c.startWired(connector.Deps{ThoughtSystem: ts}, cl)
	if err != nil {
		t.Fatalf("startWired: %v", err)
	}
	pollOnceNow(t, c, ts, seen1, interval)
	if ts.count() != 1 {
		t.Fatalf("first poll enqueued %d thoughts, want 1", ts.count())
	}

	// The message must still be INSIDE the second poll's window, or the test
	// would pass on the poll watermark alone (the restart could never re-read
	// it) rather than on the persisted seen-set. The fixed clock is 10_000 and
	// the first poll persists a watermark of 10_000, so the message is stamped
	// 12_000: ahead of the watermark, included in both polls' window.
	before := f.countRequests("find-all:" + classChatMessage)

	// A fresh connector + store over the same database stands in for a restart;
	// the same message is re-read from the window and must be deduped.
	cl2 := newClient(c.cfg)
	c2 := inboundClient(t, f, cfg)
	c2.stateDB = db
	c2.cfg.PollInterval = time.Hour
	seen2, interval2, err := c2.startWired(connector.Deps{ThoughtSystem: ts}, cl2)
	if err != nil {
		t.Fatalf("startWired (restart): %v", err)
	}
	pollOnceNow(t, c2, ts, seen2, interval2)

	if got := f.countRequests("find-all:" + classChatMessage); got <= before {
		t.Fatalf("the restart poll never re-read the message window (%d -> %d requests); the test would pass without the seen-set", before, got)
	}
	if ts.count() != 1 {
		t.Fatalf("after a restart the redelivered chat message enqueued again: %d thoughts, want 1", ts.count())
	}
}

// TestInboundChatValidatesAndRejectsAnUnknownKind pins the composition-time
// refusal: an unknown event kind on a subscription still fails validation, and
// the chat kind is accepted.
func TestInboundChatValidatesAndRejectsAnUnknownKind(t *testing.T) {
	if err := validateSubscription(Subscription{Name: "chat", Events: []EventKind{EventChatMessage}}, false); err != nil {
		t.Errorf("chat_message subscription rejected: %v", err)
	}
	if err := validateSubscription(Subscription{Name: "bad", Events: []EventKind{"chat_typo"}}, false); err == nil {
		t.Error("unknown event kind accepted, want a refusal")
	}
}

// TestInboundChatThreadReplyIsNotAnIssueComment pins the subclass rule: a thread
// reply is a ThreadMessage, which find-all returns for a ChatMessage query
// because it extends ChatMessage. Its parent is a chat message (not an issue),
// so it must reach the chat path and never the issue-mention path.
func TestInboundChatThreadReplyIsNotAnIssueComment(t *testing.T) {
	f := newFakeHuly(t)
	chatChannel(f, "chunter:space:General", "general")
	f.threadMessages = append(f.threadMessages, map[string]any{
		"_id": "reply-9", "_class": classThreadMessage, "space": "chunter:space:General",
		"attachedTo": "msg-parent", "attachedToClass": classChatMessage,
		"collection": collectionReplies, "createdBy": "social-9", "modifiedBy": "social-9",
		"message": mentionMarkup(naviPersonID), "createdOn": int64(5000),
	})
	ts := &fakeTS{}
	c := inboundClient(t, f, Config{Subscriptions: []Subscription{{
		Name: "chat", Events: []EventKind{EventChatMessage, EventIssueMentioned, EventCommentOnMyIssue},
	}}})
	seen, _ := newSeenStore(nil)
	pollOnceNow(t, c, ts, seen, time.Hour)

	if ts.count() != 1 {
		t.Fatalf("enqueued %d thoughts, want exactly 1 (chat only, never an issue mention)", ts.count())
	}
	got := ts.GetThoughts()[0]
	if got.Metadata["event"] != string(EventChatMessage) {
		t.Errorf("event = %q, want %s", got.Metadata["event"], EventChatMessage)
	}
	if got.Metadata["channel"] != "general" {
		t.Errorf("channel = %q, want general", got.Metadata["channel"])
	}
}

// TestInboundChatUnknownChannelFailsStart pins the Start-time validation: a
// subscription narrowed to a channel that does not exist must fail loudly at
// composition rather than silently delivering nothing.
func TestInboundChatUnknownChannelFailsStart(t *testing.T) {
	f := newFakeHuly(t)
	chatChannel(f, "chunter:space:General", "general")
	c := New(Config{
		URL: f.srv.URL, Workspace: "flintwillowsoftware", Credential: "HULY_TOKEN",
		Env: func(string) string { return "account-token" },
		Subscriptions: []Subscription{{
			Name: "chat", Channel: "no-such-channel", Events: []EventKind{EventChatMessage},
		}},
	})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: &fakeTS{}}); err == nil {
		t.Fatal("Start accepted a subscription narrowed to an unknown channel, want a refusal")
	}
	_ = c.Stop()
}
