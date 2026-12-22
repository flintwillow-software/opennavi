package discord

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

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

// TestDiscordGorillaConnReadTimeoutIsNotRetried pins the fix for the gateway
// panic: gorillaConn.ReadMessage must NOT retry a read-deadline timeout.
//
// gorilla/websocket marks the connection corrupt after ANY read error, so a
// retry loop re-reads and gets the SAME timeout error back immediately, with no
// wait: it spins, increments gorilla's read-error count, and panics ("repeated
// read on failed websocket connection") within milliseconds of the first
// timeout. Because Discord is silent for ~41s between heartbeats and
// gatewayReadPoll is 5s, an idle gateway hits that first timeout right after
// READY — so the loop panicked the whole navi in every real deployment.
//
// The test runs over a REAL in-process websocket — an httptest server that
// upgrades, sends one HELLO frame, then goes silent — so it exercises the
// gorilla error path the fake transport cannot reproduce. readPoll is short so
// the deadline arrives in ~100ms.
func TestDiscordGorillaConnReadTimeoutIsNotRetried(t *testing.T) {
	const hello = `{"op":10,"d":{"heartbeat_interval":45000}}`

	upgrader := websocket.Upgrader{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if err := c.WriteMessage(websocket.TextMessage, []byte(hello)); err != nil {
			return
		}
		// Stay silent: hold the socket open and read whatever the client sends,
		// but write no further frame. An idle gateway looks exactly like this
		// between dispatches.
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer ts.Close()

	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	c, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	gc := &gorillaConn{conn: c, readPoll: 100 * time.Millisecond}
	defer gc.Close()

	// The first read carries the HELLO frame the server sent.
	data, err := gc.ReadMessage(context.Background())
	if err != nil {
		t.Fatalf("first ReadMessage = %v, want the HELLO frame", err)
	}
	if !strings.Contains(string(data), `"op":10`) {
		t.Fatalf("first ReadMessage = %q, want the HELLO frame", data)
	}

	// The server is now silent, so this read reaches the deadline. It must come
	// back as a timeout error the session can act on — and it must come back at
	// all. (On the old retry loop this call never returned an error: it spun and
	// gorilla panicked.)
	done := make(chan error, 1)
	go func() {
		_, err := gc.ReadMessage(context.Background())
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("second ReadMessage = nil, want a timeout error")
		}
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("second ReadMessage = %v, want a timeout error (errors.As net.Error && Timeout())", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second ReadMessage did not return within 2s: the read timeout is being retried")
	}
}
