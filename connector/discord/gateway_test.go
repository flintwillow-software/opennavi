package discord

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
	cfg.Gateway = GatewayConfig{ResolveChannel: (&fakeResolver{}).resolve}
	c := New(cfg)
	ts := &fakeTS{}
	deps := connector.Deps{Log: discardLogger(), ThoughtSystem: ts}
	seen, err := newSeenStore(nil) // db nil: the in-memory seen-set
	if err != nil {
		t.Fatalf("newSeenStore: %v", err)
	}

	// (a) @everyone with no mention of the bot: not addressed to it.
	everyone := json.RawMessage(`{"id":"msg-everyone","channel_id":"c1","guild_id":"g1","content":"@everyone standup","author":{"id":"u1","username":"alice","bot":false},"mentions":[],"mention_everyone":true}`)
	c.dispatch(context.Background(), deps, seen, "bot-1", everyone)
	if n := ts.count(); n != 0 {
		t.Fatalf("enqueued %d thoughts for an @everyone message, want 0 — @everyone does not mention the bot", n)
	}

	// (b) a real mention of the bot: this is inbound work. A distinct message
	// id, because the seen-set dedupes by (subscription, event id).
	mention := json.RawMessage(`{"id":"msg-mention","channel_id":"c1","guild_id":"g1","content":"<@bot-1> hello","author":{"id":"u1","username":"alice","bot":false},"mentions":[{"id":"bot-1"}],"mention_everyone":false}`)
	c.dispatch(context.Background(), deps, seen, "bot-1", mention)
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

// gwCounts records what the loop did against a silent in-process gateway.
type gwCounts struct {
	mu         sync.Mutex
	dials      int
	identifies int
	beats      int
}

func (g *gwCounts) add(f func(*gwCounts)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(g)
}

func (g *gwCounts) snapshot() (dials, identifies, beats int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dials, g.identifies, g.beats
}

// TestDiscordGatewayIdleSocketDoesNotRedial is the loop-level guard for the
// idle-teardown blocker (the isolated gorillaConn test above cannot see it).
//
// The gateway is silent the way a real one is: it sends HELLO and then only
// reads, answering nothing unsolicited. The client's heartbeat interval is 250ms
// and the poll override is 100ms, so on the pre-fix code the read hit the 5s poll
// as a session error roughly ten times a second, the loop redialled, and because
// the session reached READY the backoff reset to min each time — one IDENTIFY per
// redial, which is the real deployment's IDENTIFY-budget burn. After the fix the
// liveness deadline is two heartbeat intervals with a gatewayReadPoll floor, so
// an idle-but-healthy socket stays up: one dial, one IDENTIFY.
func TestDiscordGatewayIdleSocketDoesNotRedial(t *testing.T) {
	const hello = `{"op":10,"d":{"heartbeat_interval":250}}`

	counts := &gwCounts{}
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
		// Silent from here: read whatever the client sends and answer nothing.
		for {
			_, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			var p gatewayPayload
			if json.Unmarshal(data, &p) != nil {
				continue
			}
			switch p.Op {
			case opIdentify:
				counts.add(func(g *gwCounts) { g.identifies++ })
			case opHeartbeat:
				counts.add(func(g *gwCounts) { g.beats++ })
			}
		}
	}))
	defer ts.Close()

	url := "ws" + strings.TrimPrefix(ts.URL, "http")
	dial := func(ctx context.Context, u string) (gatewayConn, error) {
		counts.add(func(g *gwCounts) { g.dials++ })
		d := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
		conn, _, err := d.DialContext(ctx, u, nil)
		if err != nil {
			return nil, err
		}
		// The REAL gorilla transport stays in the path; readPoll only shortens
		// the fallback so the pre-fix teardown would show up inside the test.
		return &gorillaConn{conn: conn, readPoll: 100 * time.Millisecond}, nil
	}

	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{roomSubscription()}
	cfg.Gateway = GatewayConfig{URL: url, Dial: dial, BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond}
	c := New(cfg)
	if err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: &fakeTS{}}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitFor(t, "one IDENTIFY", func() bool {
		_, identifies, _ := counts.snapshot()
		return identifies == 1
	})
	// About twenty heartbeat intervals: long enough for several pre-fix teardowns.
	time.Sleep(1200 * time.Millisecond)

	dials, identifies, beats := counts.snapshot()
	if dials != 1 {
		t.Errorf("dials = %d, want 1: an idle healthy socket must not be torn down and redialled", dials)
	}
	if identifies != 1 {
		t.Errorf("IDENTIFY frames = %d, want 1: each redial spends IDENTIFY budget", identifies)
	}
	if beats < 1 {
		t.Errorf("heartbeats sent = %d, want >= 1: liveness is carried by the heartbeat", beats)
	}

	// And the shutdown path must not wait out the (now longer) liveness deadline:
	// cancelling the context closes the socket, which unblocks the read.
	done := make(chan struct{})
	go func() {
		_ = c.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not return promptly: a blocked read is not interrupted on cancel")
	}
}
