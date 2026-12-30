package discord

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite" // the repo's pure-Go SQLite driver, for the persisted seen-set test

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// ── fakes ───────────────────────────────────────────────────────────────
// fakeTS is a thought.ThoughtSystem that records what is enqueued. It is
// mutex-guarded because the gateway loop runs in a goroutine.
type fakeTS struct {
	mu       sync.Mutex
	queued   []*thought.Thought
	attempts map[string]int // enqueue attempts per thought id
	failFor  map[string]int // outstanding forced failures per thought id

	// thoughts is the settable view GetThought serves, so a test can hand the
	// connector a REAL thought in a chosen lifecycle state (an awaiting_input
	// conversation, a running one) instead of always getting not-found.
	thoughts map[string]*thought.Thought
	// The recorders below capture the conversation path: Respond is what a
	// later message of a thread becomes when its thought is awaiting input,
	// RouteMessage is what it becomes in any other live state, and
	// CloseAwaiting is what /end reaches. cancelCalls counts Cancel, so a test
	// can assert that ending a conversation is NOT a cancellation.
	responded     []recordedMessage
	routed        []recordedMessage
	closeAwaiting []recordedClose
	cancelCalls   int
}

// recordedMessage is one Respond or RouteMessage delivery.
type recordedMessage struct{ id, msg string }

// recordedClose is one CloseAwaiting call.
type recordedClose struct{ id, source string }

// setThought installs (or replaces) the thought GetThought will serve.
func (f *fakeTS) setThought(t *thought.Thought) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.thoughts == nil {
		f.thoughts = make(map[string]*thought.Thought)
	}
	f.thoughts[t.ID] = t
}

// responds and routes report how many deliveries of each kind were recorded.
func (f *fakeTS) responds() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.responded)
}

func (f *fakeTS) routes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.routed)
}

func (f *fakeTS) closes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.closeAwaiting)
}

// errFakeEnqueue is the error a forced enqueue failure returns. It is not a
// duplicate, so the caller must treat the event as unhandled.
var errFakeEnqueue = errors.New("fake thought system: enqueue refused")

func (f *fakeTS) Enqueue(t *thought.Thought) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attempts == nil {
		f.attempts = make(map[string]int)
	}
	f.attempts[t.ID]++
	if n := f.failFor[t.ID]; n > 0 {
		f.failFor[t.ID] = n - 1
		return errFakeEnqueue
	}
	f.queued = append(f.queued, t)
	return nil
}

// failNextEnqueue makes the next n enqueues of id fail.
func (f *fakeTS) failNextEnqueue(id string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failFor == nil {
		f.failFor = make(map[string]int)
	}
	f.failFor[id] = n
}

// enqueueAttempts reports how many times id has been offered to Enqueue,
// whether or not the enqueue succeeded.
func (f *fakeTS) enqueueAttempts(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.attempts[id]
}
func (f *fakeTS) RouteMessage(id, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routed = append(f.routed, recordedMessage{id: id, msg: text})
	return nil
}
func (f *fakeTS) Respond(id, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responded = append(f.responded, recordedMessage{id: id, msg: text})
	return nil
}
func (f *fakeTS) CloseAwaiting(id, source string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeAwaiting = append(f.closeAwaiting, recordedClose{id: id, source: source})
	return nil
}
func (f *fakeTS) Pause(id string) error  { return nil }
func (f *fakeTS) Resume(id string) error { return nil }
func (f *fakeTS) Cancel(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancelCalls++
	return nil
}
func (f *fakeTS) BumpPriority(id string, prio int) error { return nil }
func (f *fakeTS) Retry(id string) error                  { return nil }
func (f *fakeTS) Complete(id, result string) error       { return nil }
func (f *fakeTS) Fail(id, detail string) error           { return nil }
func (f *fakeTS) GetThought(id string) (*thought.Thought, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.thoughts[id]; ok {
		return t, nil
	}
	return nil, thought.ErrThoughtNotFound
}
func (f *fakeTS) GetThoughts() []*thought.Thought {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*thought.Thought(nil), f.queued...)
}
func (f *fakeTS) OnEvent(fn func(thought.Event)) {}

func (f *fakeTS) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.queued)
}

func (f *fakeTS) first() *thought.Thought {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queued) == 0 {
		return nil
	}
	return f.queued[0]
}

// fakeGateway is a scripted gatewayConn behind gateway.go's socket seam. It
// yields the frames of a gateway handshake and then blocks in ReadMessage
// until the context is done or Close is called, which is the contract the
// seam documents (and what makes stopGateway interrupt a blocked read).
type fakeGateway struct {
	mu       sync.Mutex
	frames   [][]byte
	sent     []map[string]any
	closes   int
	closed   chan struct{}
	closeOne sync.Once

	// readDeadline records the liveness the session negotiated. The scripted fake
	// has no real socket, so nothing enforces it.
	readDeadline time.Duration
	// deliveredAt records the hand-out time of each scripted frame, keyed by
	// its exact bytes, so a test can measure the client's reaction from the
	// moment a frame actually reached the session — not from the moment the
	// test happened to look.
	deliveredAt []deliveredFrame
}

func newFakeGateway(frames ...string) *fakeGateway {
	f := &fakeGateway{closed: make(chan struct{})}
	for _, s := range frames {
		f.frames = append(f.frames, []byte(s))
	}
	return f
}

func (f *fakeGateway) ReadMessage(ctx context.Context) ([]byte, error) {
	f.mu.Lock()
	if len(f.frames) > 0 {
		next := f.frames[0]
		f.frames = f.frames[1:]
		// Record under the SAME lock as the hand-out, so the timestamp is the
		// delivery, not a later observation of it.
		f.deliveredAt = append(f.deliveredAt, deliveredFrame{frame: next, at: time.Now()})
		f.mu.Unlock()
		return next, nil
	}
	f.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.closed:
		return nil, io.EOF
	}
}

func (f *fakeGateway) WriteMessage(ctx context.Context, data []byte) error {
	var v map[string]any
	if err := json.Unmarshal(data, &v); err != nil {
		return fmt.Errorf("fake gateway: undecodable frame %q: %w", data, err)
	}
	f.mu.Lock()
	f.sent = append(f.sent, v)
	f.mu.Unlock()
	return nil
}

// SetReadDeadline records the session's negotiated liveness deadline.
func (f *fakeGateway) SetReadDeadline(d time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readDeadline = d
	return nil
}

func (f *fakeGateway) Close() error {
	f.mu.Lock()
	f.closes++
	f.mu.Unlock()
	f.closeOne.Do(func() { close(f.closed) })
	return nil
}

// closedOnce reports whether Close has been called.
func (f *fakeGateway) closedOnce() bool {
	select {
	case <-f.closed:
		return true
	default:
		return false
	}
}

// dialer returns the seam's dialer, handing out this fake.
func (f *fakeGateway) dialer() gatewayDialer {
	return func(ctx context.Context, url string) (gatewayConn, error) {
		return f, nil
	}
}

// roomThreadID is the thought id the conversation wiring derives for a message
// in guild g1 with no parent channel and no thread id — the shape of
// frameMesg1/frameOther, and of the events the pre-thread tests build by hand.
// It is computed rather than hardcoded so the test pins the RELATIONSHIP (a
// redelivery collides; a message id is not an ingredient) instead of a digest.
func roomThreadID() string { return threadThoughtID("room", "g1", "", "c1") }

// ── fixtures ────────────────────────────────────────────────────────────

// discordCredConfig is a Config whose credential resolves to a token, so the
// gateway loop is not inert (a missing credential warns and starts nothing).
func discordCredConfig() Config {
	return Config{
		Credential: "DISCORD_BOT_TOKEN",
		Env:        func(string) string { return "bot-token" },
	}
}

const (
	frameHello      = `{"op":10,"d":{"heartbeat_interval":250}}`
	frameReady      = `{"op":0,"t":"READY","d":{"user":{"id":"bot-1"}}}`
	frameMesg1      = `{"op":0,"t":"MESSAGE_CREATE","d":{"id":"msg-1","channel_id":"c1","guild_id":"g1","content":"hi","author":{"id":"u1","username":"alice","bot":false}}}`
	frameBotMsg     = `{"op":0,"t":"MESSAGE_CREATE","d":{"id":"msg-bot","channel_id":"c1","guild_id":"g1","content":"beep","author":{"id":"b2","username":"helper","bot":true}}}`
	frameOther      = `{"op":0,"t":"MESSAGE_CREATE","d":{"id":"msg-other","channel_id":"c9","guild_id":"g9","content":"elsewhere","author":{"id":"u2","username":"bob","bot":false}}}`
	frameThreadMsg1 = `{"op":0,"t":"MESSAGE_CREATE","d":{"id":"msg-t1","channel_id":"t1","guild_id":"g1","content":"hi","author":{"id":"u1","username":"alice","bot":false}}}`
	frameThreadMsg2 = `{"op":0,"t":"MESSAGE_CREATE","d":{"id":"msg-t2","channel_id":"t1","guild_id":"g1","content":"second message","author":{"id":"u1","username":"alice","bot":false}}}`
	frameThreadEnd  = `{"op":0,"t":"MESSAGE_CREATE","d":{"id":"msg-t3","channel_id":"t1","guild_id":"g1","content":"/end","author":{"id":"u1","username":"alice","bot":false}}}`
	frameThreadEnd2 = `{"op":0,"t":"MESSAGE_CREATE","d":{"id":"msg-t4","channel_id":"t1","guild_id":"g1","content":"/end","author":{"id":"u1","username":"alice","bot":false}}}`
)

// frameHelloLong is HELLO with a six-minute heartbeat interval, used ONLY by
// the server-beat subtest. At the shared frameHello's 250ms the client's own
// jittered timer fires inside any window a test can measure, which is what
// made that subtest vacuously pass; at six minutes the only op-1 frame it can
// see is the answer to the server's beat.
const frameHelloLong = `{"op":10,"d":{"heartbeat_interval":600000}}`

// roomSubscription declares guild g1 with the message-create kind.
func roomSubscription() Subscription {
	return Subscription{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}}
}

// fakeResolver is a GatewayConfig.ResolveChannel with a scripted answer: t1 is
// a public thread under c1, everything else is an ordinary channel. It records
// every id it was asked about, so a test can pin the resolve-once cache.
type fakeResolver struct {
	mu    sync.Mutex
	calls []string
}

func (f *fakeResolver) resolve(_ context.Context, id string) (ChannelInfo, error) {
	f.mu.Lock()
	f.calls = append(f.calls, id)
	f.mu.Unlock()
	if id == "t1" {
		return ChannelInfo{Type: 11, ParentID: "c1"}, nil
	}
	return ChannelInfo{Type: 0}, nil
}

// resolved counts the resolutions of one channel id.
func (f *fakeResolver) resolved(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == id {
			n++
		}
	}
	return n
}

// gatewayTestConnector starts a connector over a scripted gateway with the
// given subscriptions, and returns the recording thought system.
func gatewayTestConnector(t *testing.T, gw *fakeGateway, subs ...Subscription) (*Connector, *fakeTS) {
	t.Helper()
	cfg := discordCredConfig()
	cfg.Subscriptions = subs
	cfg.Gateway = GatewayConfig{Dial: gw.dialer(), BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: (&fakeResolver{}).resolve}
	ts := &fakeTS{}
	c := New(cfg)
	deps := connector.Deps{Log: discardLogger(), ThoughtSystem: ts}
	if err := c.Start(context.Background(), deps); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return c, ts
}

// waitFor polls a condition, so the test never depends on a sleep being long
// enough.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ── the dispatch path ───────────────────────────────────────────────────

func TestDiscordGatewayEnqueuesADeclaredMessage(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady, frameMesg1)
	_, ts := gatewayTestConnector(t, gw, roomSubscription())

	waitFor(t, "one enqueued thought", func() bool { return ts.count() == 1 })

	got := ts.first()
	if got.ID != roomThreadID() {
		t.Errorf("thought id = %q, want %q", got.ID, roomThreadID())
	}
	if got.Status != thought.ThoughtPending {
		t.Errorf("status = %q, want pending", got.Status)
	}
	if got.Priority != connector.DefaultPriority {
		t.Errorf("priority = %d, want the default %d", got.Priority, connector.DefaultPriority)
	}
	if got.Prompt == "" {
		t.Error("prompt is empty; a spawned thought needs one")
	}
	want := map[string]string{
		"connector":    "discord",
		"subscription": "room",
		"event":        "message_create",
		"guild":        "g1",
		"channel":      "c1",
		"event_id":     "msg-1",
		"author":       "alice",
	}
	for k, v := range want {
		if got.Metadata[k] != v {
			t.Errorf("metadata[%q] = %q, want %q", k, got.Metadata[k], v)
		}
	}
	// The zero principal selects the connector's own service principal, so
	// inbound work is attributed to the connector and not laundered into the
	// navi's service principal (ADR 0021 decision 10).
	p := got.Metadata["principal"]
	if !strings.Contains(p, "discord") || !strings.Contains(p, "connector") {
		t.Errorf("metadata[principal] = %q, want the connector's own principal", p)
	}
	if got.Context == "" {
		t.Error("context is empty; the event's where belongs in it")
	}
}

func TestDiscordGatewaySuppressesAReplayedMessage(t *testing.T) {
	// The same message id twice: the second dispatch is suppressed by the
	// seen-set, so the queue sees exactly one thought.
	gw := newFakeGateway(frameHello, frameReady, frameMesg1, frameMesg1)
	_, ts := gatewayTestConnector(t, gw, roomSubscription())

	waitFor(t, "one enqueued thought", func() bool { return ts.count() == 1 })
	waitFor(t, "the replay to be read", func() bool { return len(gw.sentFrames()) >= 2 })
	// Give the loop a moment to have handled the second frame.
	time.Sleep(50 * time.Millisecond)
	if n := ts.count(); n != 1 {
		t.Fatalf("enqueued %d thoughts, want 1 (a replayed id must be suppressed)", n)
	}
}

func TestDiscordGatewaySuppressesAReplayedMessageAcrossAStateStore(t *testing.T) {
	// A REAL restart: the first connector handles msg-1 over a state-store
	// PATH, is stopped, and a FRESH connector is built over the SAME path. The
	// redelivered msg-1 must still be suppressed — that is the whole point of
	// persisting the seen-set (ADR 0023 decision 5), and an in-memory-only
	// store would fail this test.
	path := filepath.Join(t.TempDir(), "state.db")

	open := func(what string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("sql.Open (%s): %v", what, err)
		}
		// One connection: the gateway goroutine reads and writes the seen-set
		// while the test polls it, and a pooled second connection makes
		// SQLite return SQLITE_BUSY on the INSERT — which seenStore.mark
		// ignores, so the mark silently never lands (NAVI-736 CI flake).
		// The other DB tests in this repo do the same.
		db.SetMaxOpenConns(1)
		return db
	}
	gwConfig := func(gw *fakeGateway) GatewayConfig {
		return GatewayConfig{Dial: gw.dialer(), BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: (&fakeResolver{}).resolve}
	}

	// ── first run: handle msg-1, so the mark is persisted ───────────────
	db1 := open("first run")
	gw1 := newFakeGateway(frameHello, frameReady, frameMesg1)
	cfg1 := discordCredConfig()
	cfg1.Subscriptions = []Subscription{roomSubscription()}
	cfg1.Gateway = gwConfig(gw1)
	c1 := New(cfg1, WithStateStore(db1))
	ts1 := &fakeTS{}
	if err := c1.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: ts1}); err != nil {
		t.Fatalf("Start (first run): %v", err)
	}
	waitFor(t, "the first run to enqueue msg-1", func() bool { return ts1.count() == 1 })
	// The mark is written after the enqueue returns, so poll the store itself
	// rather than assume the ordering.
	waitFor(t, "the mark to reach the state store", func() bool {
		var one int
		err := db1.QueryRow(`SELECT 1 FROM discord_seen_events WHERE subscription = ? AND event_id = ?`, "room", "msg-1").Scan(&one)
		return err == nil
	})
	if err := c1.Stop(); err != nil {
		t.Fatalf("Stop (first run): %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("Close (first run): %v", err)
	}

	// ── second run: a FRESH connector over the same path ────────────────
	db2 := open("second run")
	defer func() { _ = db2.Close() }()
	seen2, err := newSeenStore(db2)
	if err != nil {
		t.Fatalf("newSeenStore (second run): %v", err)
	}
	if !seen2.has("room", "msg-1") {
		t.Fatal("the fresh store lost the mark; the restart forgot what it had handled")
	}
	// The scope is per subscription, so another subscription is unaffected.
	if seen2.has("other", "msg-1") {
		t.Fatal("the seen-set is not scoped per subscription")
	}

	gw2 := newFakeGateway(frameHello, frameReady, frameMesg1)
	cfg2 := discordCredConfig()
	cfg2.Subscriptions = []Subscription{roomSubscription()}
	cfg2.Gateway = gwConfig(gw2)
	c2 := New(cfg2, WithStateStore(db2))
	ts2 := &fakeTS{}
	if err := c2.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: ts2}); err != nil {
		t.Fatalf("Start (second run): %v", err)
	}
	defer func() { _ = c2.Stop() }()

	// The session is established and the redelivery read; the persisted mark
	// must keep the queue empty.
	waitFor(t, "the session to be established", func() bool { return len(gw2.sentFrames()) >= 2 })
	waitFor(t, "the redelivery to be read", func() bool { return len(gw2.sentFrames()) >= 3 })
	time.Sleep(50 * time.Millisecond)
	if n := ts2.count(); n != 0 {
		t.Fatalf("the restarted connector enqueued %d thoughts, want 0 (a persisted mark must survive a restart)", n)
	}
}

func TestDiscordThreadRestartRemembersTheConversation(t *testing.T) {
	// The thread->thought mapping is persisted, not just the seen-set: a FRESH
	// connector over the SAME database path must route into the SAME thought
	// instead of opening a second conversation.
	path := filepath.Join(t.TempDir(), "state.db")

	open := func(what string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatalf("sql.Open (%s): %v", what, err)
		}
		// One connection: the gateway goroutine reads and writes the seen-set
		// while the test polls it, and a pooled second connection makes
		// SQLite return SQLITE_BUSY on the INSERT — which seenStore.mark
		// ignores, so the mark silently never lands (NAVI-736 CI flake).
		// The other DB tests in this repo do the same.
		db.SetMaxOpenConns(1)
		return db
	}
	cfgFor := func(gw *fakeGateway) Config {
		cfg := discordCredConfig()
		cfg.Subscriptions = []Subscription{roomSubscription()}
		cfg.Gateway = GatewayConfig{Dial: gw.dialer(), BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: (&fakeResolver{}).resolve}
		return cfg
	}

	threadID := threadThoughtID("room", "g1", "c1", "t1")

	// --- first run: the conversation is opened and the row persisted ---
	db1 := open("first run")
	c1 := New(cfgFor(newFakeGateway(frameHello, frameReady)), WithStateStore(db1))
	if err := c1.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: &fakeTS{}}); err != nil {
		t.Fatalf("Start (first run): %v", err)
	}
	// The thread store is assigned inside Start, so the row can only be seeded
	// once Start has returned; before that c.threads is nil and putThreadThought
	// silently no-ops at its nil-store guard.
	c1.threads.putThreadThought("room", "g1", "c1", "t1", threadID, time.Now())
	if err := c1.Stop(); err != nil {
		t.Fatalf("Stop (first run): %v", err)
	}
	if err := db1.Close(); err != nil {
		t.Fatalf("Close (first run): %v", err)
	}

	// --- second run: a FRESH connector over the same path ---
	db2 := open("second run")
	defer func() { _ = db2.Close() }()
	c2 := New(cfgFor(newFakeGateway(frameHello, frameReady)), WithStateStore(db2))
	if err := c2.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: &fakeTS{}}); err != nil {
		t.Fatalf("Start (second run): %v", err)
	}
	defer func() { _ = c2.Stop() }()

	row, ok := c2.threads.threadThought("room", "g1", "c1", "t1")
	if !ok {
		t.Fatal("the restarted connector lost the thread->thought mapping; the conversation was forgotten across the restart")
	}
	if row.ThoughtID != threadID {
		t.Errorf("thought id = %q, want %q", row.ThoughtID, threadID)
	}
	if row.Status != threadOpen {
		t.Errorf("status = %q, want %q (a restart must not close a live conversation)", row.Status, threadOpen)
	}
	// The mapping is scoped by subscription (blocker 7 / 4141a15): the same
	// (guild,channel,thread) under another declaration is a DIFFERENT row.
	if other, ok := c2.threads.threadThought("other", "g1", "c1", "t1"); ok {
		t.Errorf("the thread->thought mapping is not scoped by subscription: another declaration's thread answered with %+v", other)
	}
}
func TestDiscordGatewayIgnoresAnUndeclaredMessage(t *testing.T) {
	// msg-other arrives in a guild/channel the declaration does not reach.
	gw := newFakeGateway(frameHello, frameReady, frameOther)
	_, ts := gatewayTestConnector(t, gw, roomSubscription())

	waitFor(t, "the undeclared dispatch to be read", func() bool { return len(gw.sentFrames()) >= 2 })
	time.Sleep(50 * time.Millisecond)
	if n := ts.count(); n != 0 {
		t.Fatalf("enqueued %d thoughts, want 0 (the subscription does not declare g9/c9)", n)
	}
}

func TestDiscordGatewayIgnoresBotAuthoredMessages(t *testing.T) {
	// A bot answering a bot is a loop, so another bot's message is not inbound
	// work even in a declared channel.
	gw := newFakeGateway(frameHello, frameReady, frameBotMsg)
	_, ts := gatewayTestConnector(t, gw, roomSubscription())

	waitFor(t, "the bot message to be read", func() bool { return len(gw.sentFrames()) >= 2 })
	time.Sleep(50 * time.Millisecond)
	if n := ts.count(); n != 0 {
		t.Fatalf("enqueued %d thoughts, want 0 (a bot-authored message is dropped)", n)
	}
}

func TestDiscordGatewayStopClosesTheSocket(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady)
	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{roomSubscription()}
	cfg.Gateway = GatewayConfig{Dial: gw.dialer()}
	c := New(cfg)
	deps := connector.Deps{Log: discardLogger(), ThoughtSystem: &fakeTS{}}
	if err := c.Start(context.Background(), deps); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Wait until the session is established, so the loop is blocked in a read
	// rather than still dialing.
	waitFor(t, "the session to be established", func() bool { return len(gw.sentFrames()) >= 2 })

	// Stop cancels the loop's context and WAITS for the goroutine (gwWG), so
	// returning from Stop at all is the assertion that the goroutine returned.
	c.Stop()

	if !gw.closedOnce() {
		t.Fatal("Close was never called; cancelling the context must close the socket")
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("a second Stop must be harmless: %v", err)
	}
}

// ── composition ─────────────────────────────────────────────────────────

func TestDiscordGatewaySubscriptionsNeedAThoughtSystem(t *testing.T) {
	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{roomSubscription()}
	c := New(cfg)
	err := c.Start(context.Background(), connector.Deps{Log: discardLogger()})
	if err != errNoThoughtSystem {
		t.Fatalf("Start error = %v, want errNoThoughtSystem", err)
	}
}

func TestDiscordGatewayWithoutASubscriptionStartsNoLoop(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady)
	cfg := discordCredConfig()
	cfg.Gateway = GatewayConfig{Dial: gw.dialer()}
	c := New(cfg)
	if err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: &fakeTS{}}); err != nil {
		t.Fatalf("Start with no subscriptions: %v", err)
	}
	defer func() { _ = c.Stop() }()
	time.Sleep(20 * time.Millisecond)
	if n := len(gw.sentFrames()); n != 0 {
		t.Fatalf("the gateway was dialed (%d frames) with no subscription declared", n)
	}
}

// ── validateSubscription ────────────────────────────────────────────────

func TestDiscordValidateSubscriptionAcceptsADeclaration(t *testing.T) {
	valid := []Subscription{
		{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}},
		{Name: "dm", Channels: []string{"c1"}, Events: []EventKind{EventMessageCreate}, Intent: IntentSpawn},
		{Name: "loud", Channels: []string{"c1"}, Events: []EventKind{EventMessageCreate}, MentionOnly: true},
	}
	for _, s := range valid {
		if err := validateSubscription(s, true); err != nil {
			t.Errorf("validateSubscription(%q) = %v, want nil", s.Name, err)
		}
	}
	// A declared priority inside the scale is served verbatim.
	hint := 0
	s := Subscription{Name: "urgent", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}, Priority: &hint}
	if err := validateSubscription(s, true); err != nil {
		t.Errorf("validateSubscription with priority 0 = %v, want nil", err)
	}
}

func TestDiscordValidateSubscriptionRejectsBadDeclarations(t *testing.T) {
	bad := 42
	cases := []struct {
		name string
		sub  Subscription
	}{
		{"empty name", Subscription{Name: "  ", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}}},
		{"priority outside the scale", Subscription{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}, Priority: &bad}},
		{"neither guild nor channel", Subscription{Name: "room", Events: []EventKind{EventMessageCreate}}},
		{"intent not served here", Subscription{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}, Intent: IntentSteer}},
		{"unknown event kind", Subscription{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{"message_delete"}}},
	}
	for _, tc := range cases {
		if err := validateSubscription(tc.sub, true); err == nil {
			t.Errorf("%s: validateSubscription = nil, want an error", tc.name)
		}
	}
}

// TestDiscordValidateSubscriptionRejectsBlankScope pins the second half of ADR
// 0054 d5: a scope ENTRY is the declaration, so a blank one must be refused at
// composition time.
//
// Guilds: []string{""} is exactly what an unset env var yields, and validateSubscription
// used to accept it — the len==0 check only caught the empty LIST. covers() then
// compared ids exactly, so that blank entry matched every message with an empty
// guild_id: every direct message, i.e. reach the author never declared. The
// whitespace cases are refused for the same reason (a " " id matches nothing
// real, so it is a declaration that does not declare anything).
//
// The control case is the shape the declaration is supposed to have.
func TestDiscordValidateSubscriptionRejectsBlankScope(t *testing.T) {
	cases := []struct {
		name string
		sub  Subscription
		want string // "" means the declaration must be accepted
	}{
		{"blank guild id", Subscription{Name: "room", Guilds: []string{""}, Events: []EventKind{EventMessageCreate}}, "blank"},
		{"whitespace guild id", Subscription{Name: "room", Guilds: []string{"  "}, Events: []EventKind{EventMessageCreate}}, "blank"},
		{"blank channel id", Subscription{Name: "room", Channels: []string{""}, Events: []EventKind{EventMessageCreate}}, "blank"},
		{"whitespace channel id", Subscription{Name: "room", Channels: []string{"\t"}, Events: []EventKind{EventMessageCreate}}, "blank"},
		{"a real guild id", Subscription{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}}, ""},
	}
	for _, tc := range cases {
		err := validateSubscription(tc.sub, true)
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: validateSubscription = %v, want nil", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: validateSubscription = nil, want an error", tc.name)
			continue
		}
		// The message must name the offending subscription: the author has to be
		// able to find it among the declared bindings.
		if !strings.Contains(err.Error(), tc.sub.Name) {
			t.Errorf("%s: error %q does not name the subscription %q", tc.name, err, tc.sub.Name)
		}
	}

	// The hazard this refusal closes, stated directly: a blank guild entry DOES
	// match the empty guild_id every direct message carries, so a subscription
	// left with one would route all of them. That is why composition must refuse
	// the entry rather than let it reach covers().
	blank := Subscription{Name: "room", Guilds: []string{""}, Events: []EventKind{EventMessageCreate}}
	if !blank.covers("", "c1") {
		t.Error("covers(\"\", \"c1\") = false for a blank-guild subscription: the blank entry does match an empty guild id, which is exactly why validateSubscription must refuse it")
	}
}

// TestDiscordValidateSubscriptionsRejectsADuplicateName pins the slice-level
// rule: the name is the subscription's identity (the seen-set keys on it and the
// thought id derives from it), so the same name declared twice is refused at
// composition time rather than colliding at runtime. A nameless declaration is
// left to validateSubscription's own message.
func TestDiscordValidateSubscriptionsRejectsADuplicateName(t *testing.T) {
	ok := []Subscription{
		{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}},
		{Name: "dm", Channels: []string{"c1"}, Events: []EventKind{EventMessageCreate}},
	}
	if err := validateSubscriptions(ok, true); err != nil {
		t.Fatalf("validateSubscriptions(distinct names) = %v, want nil", err)
	}
	dupe := append(append([]Subscription{}, ok...),
		Subscription{Name: " room ", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}})
	err := validateSubscriptions(dupe, true)
	if err == nil || !strings.Contains(err.Error(), "names must be unique") {
		t.Fatalf("validateSubscriptions(duplicate name) = %v, want the uniqueness error", err)
	}
}

func TestDiscordValidateSubscriptionIsEnforcedAtStart(t *testing.T) {
	cfg := discordCredConfig()
	// No scope at all: refused at composition rather than listening everywhere.
	cfg.Subscriptions = []Subscription{{Name: "everywhere", Events: []EventKind{EventMessageCreate}}}
	c := New(cfg)
	err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: &fakeTS{}})
	if err == nil {
		t.Fatal("Start accepted a subscription with no guild or channel declared")
	}
	if err == errNoThoughtSystem {
		t.Fatalf("Start reported %v, want the declaration error", errNoThoughtSystem)
	}
}

// TestDiscordRequireKnownAuthorNeedsAResolver pins the composition-time refusal
// (ADR 0068 decisions 4 and 6): a subscription that requires a known author but
// is composed without an identity resolver would drop every event, so Start
// refuses it rather than serving a silently-empty inbound path.
func TestDiscordRequireKnownAuthorNeedsAResolver(t *testing.T) {
	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		ResolveAuthor: true, RequireKnownAuthor: true,
	}}
	c := New(cfg)
	// No resolver in Deps: the declaration cannot be served.
	err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: &fakeTS{}})
	if err == nil {
		t.Fatal("Start accepted RequireKnownAuthor with no resolver composed")
	}
	if !strings.Contains(err.Error(), "RequireKnownAuthor") {
		t.Fatalf("Start error = %v, want the RequireKnownAuthor refusal", err)
	}

	// With a resolver composed the same declaration is served: the refusal is
	// about the missing resolver, not the flag. A fake gateway keeps the loop
	// off the network.
	cfg.Gateway = GatewayConfig{Dial: newFakeGateway(frameHello, frameReady).dialer()}
	c2 := New(cfg)
	deps := connector.Deps{
		Log:           discardLogger(),
		ThoughtSystem: &fakeTS{},
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.Ref{}, false, nil
		}),
	}
	if err := c2.Start(context.Background(), deps); err != nil {
		t.Fatalf("Start with a resolver composed: %v", err)
	}
	defer func() { _ = c2.Stop() }()
}

// ── the enqueue path itself ─────────────────────────────────────────────

func TestDiscordEnqueueEventUsesTheDeclaredPromptAndPrincipal(t *testing.T) {
	c := New(discordCredConfig())
	ts := &fakeTS{}
	deps := connector.Deps{Log: discardLogger(), ThoughtSystem: ts}
	sub := Subscription{Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate}, Prompt: "handle it"}
	ev := inboundEvent{ID: "msg-7", Guild: "g1", Channel: "c1", ThreadID: "c1", Author: "alice", Content: "hi"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	got := ts.first()
	if got.Prompt != "handle it" {
		t.Errorf("prompt = %q, want the declared prompt", got.Prompt)
	}
	if got.ID != roomThreadID() {
		t.Errorf("id = %q, want %q", got.ID, roomThreadID())
	}
}

// sentFrames returns the frames the loop has written so far (a copy).
func (f *fakeGateway) sentFrames() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.sent...)
}

// deliveredFrame is one scripted frame and the moment ReadMessage handed it to
// the session.
type deliveredFrame struct {
	frame []byte
	at    time.Time
}

// deliveredCount reports how many times the given frame has been handed out.
func (f *fakeGateway) deliveredCount(want string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, d := range f.deliveredAt {
		if string(d.frame) == want {
			n++
		}
	}
	return n
}

// deliveredAtOf returns the hand-out time of the LAST occurrence of the given
// frame, which is the delivery the test measures the reply against.
func (f *fakeGateway) deliveredAtOf(want string) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	var at time.Time
	for _, d := range f.deliveredAt {
		if string(d.frame) == want {
			at = d.at
		}
	}
	return at
}

// ── the gateway handshake, over the injected transport ──────────────────

// dialSequence returns a dialer that hands out one scripted fake per dial, so
// a test can say what a redial connects to. The fixed dialer() cannot express
// this: it returns the same fake on every call, and the reconnect path only
// becomes observable when the second dial yields a different socket.
func dialSequence(fakes ...*fakeGateway) gatewayDialer {
	var mu sync.Mutex
	i := 0
	return func(ctx context.Context, url string) (gatewayConn, error) {
		mu.Lock()
		defer mu.Unlock()
		if i >= len(fakes) {
			return nil, errors.New("fake gateway: no further dial is scripted")
		}
		f := fakes[i]
		i++
		return f, nil
	}
}

// startGatewayConnector starts a connector over the given dialer and recording
// thought system. It backs the tests that must prepare the thought system (a
// forced enqueue failure) or the dialer (a redial) before Start.
func startGatewayConnector(t *testing.T, dial gatewayDialer, ts *fakeTS, subs ...Subscription) *Connector {
	t.Helper()
	cfg := discordCredConfig()
	cfg.Subscriptions = subs
	cfg.Gateway = GatewayConfig{Dial: dial, BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: (&fakeResolver{}).resolve}
	c := New(cfg)
	if err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	return c
}

// TestDiscordGatewayIdentifiesWithTheRawToken asserts IDENTIFY carries the
// credential's own value — Discord's gateway takes the bare token, unlike the
// REST API's "Bot " scheme — and the configured intents.
func TestDiscordGatewayIdentifiesWithTheRawToken(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady)
	_, ts := gatewayTestConnector(t, gw, roomSubscription())

	waitFor(t, "an IDENTIFY frame", func() bool { return len(gw.sentFrames()) >= 1 })
	sent := gw.sentFrames()
	if got := sent[0]["op"]; got != float64(opIdentify) {
		t.Fatalf("first frame op = %v, want IDENTIFY (%d)", got, opIdentify)
	}
	d, ok := sent[0]["d"].(map[string]any)
	if !ok {
		t.Fatalf("IDENTIFY frame carries no d object: %v", sent[0])
	}
	token, _ := d["token"].(string)
	if token != "bot-token" {
		t.Errorf("identify token = %q, want the raw credential value %q", token, "bot-token")
	}
	if strings.HasPrefix(token, "Bot ") {
		t.Errorf("identify token = %q, must not carry the REST \"Bot \" prefix", token)
	}
	if got := d["intents"]; got != float64(DefaultGatewayIntents) {
		t.Errorf("identify intents = %v, want the default %d", got, DefaultGatewayIntents)
	}
	if ts.count() != 0 {
		t.Errorf("a handshake enqueued %d thoughts, want 0", ts.count())
	}
}

// TestDiscordGatewayResolversFallBackToTheDefaults covers the three pure
// resolvers: an unset field takes the declared default, an explicit one wins,
// and a backoff ceiling below the floor is clamped up so the loop can never
// tighten instead of widen.
func TestDiscordGatewayResolversFallBackToTheDefaults(t *testing.T) {
	bare := New(discordCredConfig())

	if got := bare.gatewayURL(); got != DefaultGatewayURL {
		t.Errorf("gatewayURL() = %q, want the default %q", got, DefaultGatewayURL)
	}
	if got := New(Config{Gateway: GatewayConfig{URL: "wss://example.invalid/?v=10"}}).gatewayURL(); got != "wss://example.invalid/?v=10" {
		t.Errorf("gatewayURL() = %q, want the configured URL", got)
	}
	if got := bare.gatewayIntents(); got != DefaultGatewayIntents {
		t.Errorf("gatewayIntents() = %d, want the default %d", got, DefaultGatewayIntents)
	}
	if got := New(Config{Gateway: GatewayConfig{Intents: IntentGuilds}}).gatewayIntents(); got != IntentGuilds {
		t.Errorf("gatewayIntents() = %d, want the configured %d", got, IntentGuilds)
	}

	for _, tc := range []struct {
		name             string
		min, max         time.Duration
		wantMin, wantMax time.Duration
	}{
		{"unset takes both defaults", 0, 0, DefaultGatewayBackoffMin, DefaultGatewayBackoffMax},
		{"negative takes both defaults", -1, -1, DefaultGatewayBackoffMin, DefaultGatewayBackoffMax},
		{"a ceiling below the floor is clamped up", 5 * time.Millisecond, time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond},
		{"explicit values win", 2 * time.Second, 30 * time.Second, 2 * time.Second, 30 * time.Second},
	} {
		t.Run("backoff/"+tc.name, func(t *testing.T) {
			c := New(Config{Gateway: GatewayConfig{BackoffMin: tc.min, BackoffMax: tc.max}})
			min, max := c.gatewayBackoff()
			if min != tc.wantMin || max != tc.wantMax {
				t.Errorf("gatewayBackoff(%s, %s) = (%s, %s), want (%s, %s)", tc.min, tc.max, min, max, tc.wantMin, tc.wantMax)
			}
		})
	}
}

// TestDiscordGatewayHeartbeats covers the heartbeat from both ends. The
// interval is deliberately short in the fixtures, so the counts here are
// loose on purpose: a beat may fire on the jittered timer while the test is
// still looking.
func TestDiscordGatewayHeartbeats(t *testing.T) {
	hasHeartbeat := func(sent []map[string]any) bool {
		for _, f := range sent {
			if f["op"] == float64(opHeartbeat) {
				return true
			}
		}
		return false
	}

	t.Run("the client beats on its own timer", func(t *testing.T) {
		gw := newFakeGateway(frameHello, frameReady)
		gatewayTestConnector(t, gw, roomSubscription())
		waitFor(t, "an op-1 heartbeat frame", func() bool { return hasHeartbeat(gw.sentFrames()) })
	})

	t.Run("a server beat is answered", func(t *testing.T) {
		// The large interval is the whole point of the fixture: at 250ms the
		// client's own jittered timer satisfies any positive assertion, so the
		// previous version passed whether or not the server's beat was ever
		// answered. At six minutes the only op-1 frame in the window is the
		// reply to the beat.
		//
		// Falsification: delete the `case opHeartbeat:` reply in gateway.go
		// (~:501-505) and this test MUST FAIL ("no op-1 frame within 500ms of
		// the server beat"); the previous version still passed, because the
		// jittered timer fired on its own.
		const serverBeat = `{"op":1}`
		gw := newFakeGateway(frameHelloLong, frameReady, serverBeat)
		gatewayTestConnector(t, gw, roomSubscription())

		// Measure from the hand-out of the beat, NOT from waitFor's bare 3s
		// deadline: a deadline only says the frame showed up eventually, which
		// a jittered timer can also do.
		waitFor(t, "the scripted server beat to be delivered", func() bool { return gw.deliveredCount(serverBeat) >= 1 })
		delivered := gw.deliveredAtOf(serverBeat)

		deadline := delivered.Add(500 * time.Millisecond)
		var beat map[string]any
		for beat == nil && time.Now().Before(deadline) {
			for _, f := range gw.sentFrames() {
				if f["op"] == float64(opHeartbeat) {
					beat = f
					break
				}
			}
			if beat == nil {
				time.Sleep(2 * time.Millisecond)
			}
		}
		if beat == nil {
			t.Fatalf("no op-1 frame within 500ms of the server beat delivered at %s: the beat was not answered", delivered.Format(time.RFC3339Nano))
		}
		// Discord requires the payload be JSON null, so the reply carries no d.
		if beat["d"] != nil {
			t.Errorf("heartbeat d = %v, want null", beat["d"])
		}
		beats := 0
		for _, f := range gw.sentFrames() {
			if f["op"] == float64(opHeartbeat) {
				beats++
			}
		}
		// Exactly one: a six-minute interval means the jittered timer cannot
		// have contributed, so more than one would be a real finding.
		if beats != 1 {
			t.Errorf("wrote %d heartbeats after the server beat, want exactly 1 (the reply)", beats)
		}
	})
}

// TestDiscordGatewayRedialsAfterTheServerDropsTheSession asserts a session
// ending on op 7 (reconnect) or op 9 (invalid session) produces a fresh dial
// and a fresh IDENTIFY: there is no RESUME in this cut, so the second socket
// must identify itself from scratch.
func TestDiscordGatewayRedialsAfterTheServerDropsTheSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		last string
	}{
		{"op 7 asks for a new session", `{"op":7}`},
		{"op 9 invalidates the session", `{"op":9}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := newFakeGateway(frameHello, frameReady, tc.last)
			second := newFakeGateway(frameHello, frameReady, frameMesg1)
			ts := &fakeTS{}
			startGatewayConnector(t, dialSequence(first, second), ts, roomSubscription())

			waitFor(t, "the second connection to IDENTIFY", func() bool {
				sent := second.sentFrames()
				return len(sent) >= 1 && sent[0]["op"] == float64(opIdentify)
			})
			waitFor(t, "the frame delivered after the redial to enqueue", func() bool { return ts.count() == 1 })
			if got := ts.first().ID; got != roomThreadID() {
				t.Errorf("thought id = %q, want discord-room-msg-1", got)
			}
			if !first.closedOnce() {
				t.Errorf("the dropped session's socket was never closed")
			}
		})
	}
}

// TestDiscordGatewayRetriesAnEventWhoseEnqueueFailed pins the retry path: a
// refusal that is neither nil nor a duplicate leaves the event unmarked, so
// the next delivery of the same id is attempted again and succeeds. If the
// failure had marked the event seen, the replay would be suppressed and the
// thought would be lost.
func TestDiscordGatewayRetriesAnEventWhoseEnqueueFailed(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady, frameMesg1, frameMesg1)
	ts := &fakeTS{}
	ts.failNextEnqueue(roomThreadID(), 1)
	startGatewayConnector(t, gw.dialer(), ts, roomSubscription())

	waitFor(t, "a second enqueue attempt for the refused event", func() bool {
		return ts.enqueueAttempts(roomThreadID()) == 2
	})
	if got := ts.count(); got != 1 {
		t.Errorf("queued %d thoughts, want exactly 1", got)
	}
	if got := ts.first().ID; got != roomThreadID() {
		t.Errorf("thought id = %q, want discord-room-msg-1", got)
	}
}
func TestDiscordThreadEnqueuesExactlyOneThoughtForItsFirstMessage(t *testing.T) {
	threadID := threadThoughtID("room", "g1", "c1", "t1")

	gw := newFakeGateway(frameHello, frameReady, frameThreadMsg1)
	ts := &fakeTS{}
	startGatewayConnector(t, gw.dialer(), ts, roomSubscription())

	waitFor(t, "one enqueued thought for the thread", func() bool {
		return ts.count() == 1
	})
	got := ts.first()
	if got.ID != threadID {
		t.Errorf("thought id = %q, want %q", got.ID, threadID)
	}
	if got.Metadata["channel"] != "t1" {
		t.Errorf("metadata channel = %q, want t1", got.Metadata["channel"])
	}
	if got.Metadata["guild"] != "g1" {
		t.Errorf("metadata guild = %q, want g1", got.Metadata["guild"])
	}
	if got.Metadata[thought.MetadataRole] != thought.RoleConversation {
		t.Errorf("metadata role = %q, want %q", got.Metadata[thought.MetadataRole], thought.RoleConversation)
	}
}

// TestDiscordThreadSecondMessageRespondsToTheAwaitingThought asserts the
// conversation door proper: a message arriving in a thread whose thought is
// waiting for input is RESPONDED to — pushed into the running conversation —
// rather than opening a second thought or being routed as fresh work.
func TestDiscordThreadSecondMessageRespondsToTheAwaitingThought(t *testing.T) {
	threadID := threadThoughtID("room", "g1", "c1", "t1")

	gw := newFakeGateway(frameHello, frameReady, frameThreadMsg1, frameThreadMsg2)
	ts := &fakeTS{}
	ts.setThought(&thought.Thought{ID: threadID, Status: thought.ThoughtAwaitingInput})
	startGatewayConnector(t, gw.dialer(), ts, roomSubscription())

	waitFor(t, "a response to the awaiting thought", func() bool {
		return ts.responds() == 1
	})
	if got := ts.count(); got != 1 {
		t.Errorf("enqueued %d thoughts, want exactly 1", got)
	}
	if got := ts.routes(); got != 0 {
		t.Errorf("routed %d messages, want 0", got)
	}
}

// TestDiscordThreadMessageWhileRunningIsRoutedNotEnqueued asserts the other
// half of the same door: a thread whose thought is still RUNNING has nowhere to
// put a message, so it is routed (and the queue's own input door decides what
// to do with it) instead of being enqueued as a second conversation.
func TestDiscordThreadMessageWhileRunningIsRoutedNotEnqueued(t *testing.T) {
	threadID := threadThoughtID("room", "g1", "c1", "t1")

	gw := newFakeGateway(frameHello, frameReady, frameThreadMsg1, frameThreadMsg2)
	ts := &fakeTS{}
	ts.setThought(&thought.Thought{ID: threadID, Status: thought.ThoughtRunning})
	startGatewayConnector(t, gw.dialer(), ts, roomSubscription())

	waitFor(t, "the message routed into the running thought", func() bool {
		return ts.routes() == 1
	})
	if got := ts.count(); got != 1 {
		t.Errorf("enqueued %d thoughts, want exactly 1", got)
	}
	if got := ts.responds(); got != 0 {
		t.Errorf("responded %d times, want 0", got)
	}
}

// TestDiscordThreadIdentityComesFromTheResolvedChannel pins blockers 1 and 2
// together: MESSAGE_CREATE carries neither thread_id nor parent_id, so the
// thread identity has to be ASKED FOR, and the declaration that reaches it is
// the resolved PARENT channel (c1), not the thread id itself. The subscription
// here declares only channel c1, so a message in t1 is reached through nothing
// but the resolved parent — if the parent were still read from the frame (where
// it never was) this test would see zero thoughts. It also pins the cache: two
// messages in the same thread resolve the channel exactly once.
func TestDiscordThreadIdentityComesFromTheResolvedChannel(t *testing.T) {
	res := &fakeResolver{}
	gw := newFakeGateway(frameHello, frameReady, frameThreadMsg1, frameThreadMsg2)
	cfg := discordCredConfig()
	// Only the PARENT channel is declared: t1 is reached via resolution alone.
	cfg.Subscriptions = []Subscription{{Name: "room", Guilds: []string{"g1"}, Channels: []string{"c1"}, Events: []EventKind{EventMessageCreate}}}
	cfg.Gateway = GatewayConfig{Dial: gw.dialer(), BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: res.resolve}
	ts := &fakeTS{}
	// The thread thought is LIVE: handleEnd and continueThread now look the
	// thought up, so a fake that answers not-found would make the SECOND
	// message look like a stale row and open a fresh conversation instead of
	// being delivered into the one already carrying the thread.
	ts.setThought(&thought.Thought{ID: threadThoughtID("room", "g1", "c1", "t1"), Status: thought.ThoughtRunning})
	c := New(cfg)
	if err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	waitFor(t, "the thread message to be routed through its resolved parent", func() bool { return ts.count() == 1 })

	// The thought is keyed on the thread id the resolved parent implies.
	if got, want := ts.first().ID, threadThoughtID("room", "g1", "c1", "t1"); got != want {
		t.Errorf("thought id = %q, want %q (the parent must come from resolution, not the frame)", got, want)
	}
	// Two messages in t1, one resolution: the answer is memoised.
	if got := res.resolved("t1"); got != 1 {
		t.Errorf("resolved t1 %d times, want exactly 1 (the channel answer must be cached)", got)
	}
}

// startRealQueueThreadConnector builds a connector over a REAL thought queue
// rather than the recording fake, because the /end entry point closes the
// thought through the queue's own CloseAwaiting door and there is nothing to
// assert against unless the real door runs. It returns the queue and the thread
// thought's id, with the thread row pre-registered: handleEnd reads the thread
// store, so a seeded queue alone would leave the row unknown and /end would
// warn and return without ever reaching the closer.
func startRealQueueThreadConnector(t *testing.T, gw *fakeGateway, log *slog.Logger, frames ...string) (*thought.Queue, string) {
	t.Helper()
	q, err := thought.NewQueue(thought.Config{MaxConcurrent: 4, SlotExhaustion: thought.PolicyQueue}, thought.NewMemoryStore())
	if err != nil {
		t.Fatalf("NewQueue: %v", err)
	}
	threadID := threadThoughtID("room", "g1", "c1", "t1")
	// Reach awaiting_input the way the queue itself does — a pending
	// conversation, claimed, then its turn ended — so the seed is a real
	// lifecycle state and not a status poked into a struct.
	if err := q.Enqueue(&thought.Thought{
		ID:       threadID,
		Metadata: map[string]string{thought.MetadataRole: thought.RoleConversation},
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatalf("Dequeue: the seeded conversation was not claimable")
	}
	if err := q.EndTurn(threadID, ""); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}
	if got, err := q.GetThought(threadID); err != nil || got.Status != thought.ThoughtAwaitingInput {
		t.Fatalf("seeded conversation status = %v (err %v), want awaiting_input", got, err)
	}

	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{roomSubscription()}
	cfg.Gateway = GatewayConfig{Dial: gw.dialer(), BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: (&fakeResolver{}).resolve}
	c := New(cfg)
	// The thread store is assigned inside Start, so the row can only be
	// seeded once Start has returned — before that c.threads is nil and
	// putThreadThought silently no-ops at its nil-store guard.
	if err := c.Start(context.Background(), connector.Deps{Log: log, ThoughtSystem: q}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	c.threads.putThreadThought("room", "g1", "c1", "t1", threadID, time.Now())
	t.Cleanup(func() { _ = c.Stop() })
	return q, threadID
}

// TestDiscordEndCommandClosesTheAwaitingThought asserts /end closes the
// conversation the thread was carrying, through the queue's own CloseAwaiting
// door, and records the closing source.
func TestDiscordEndCommandClosesTheAwaitingThought(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady, frameThreadEnd)
	q, threadID := startRealQueueThreadConnector(t, gw, discardLogger())

	waitFor(t, "the awaiting thought closed", func() bool {
		got, err := q.GetThought(threadID)
		return err == nil && got.Status == thought.ThoughtComplete
	})
	got, err := q.GetThought(threadID)
	if err != nil {
		t.Fatalf("GetThought: %v", err)
	}
	if got.Status != thought.ThoughtComplete {
		t.Errorf("status = %s, want complete", got.Status)
	}
	if got.Metadata[thought.MetadataClosedBy] != "discord" {
		t.Errorf("closed_by = %q, want discord", got.Metadata[thought.MetadataClosedBy])
	}
}

// showBuf renders a captured log for a failure message.
func showBuf(s string) string {
	if s == "" {
		return "(nothing logged)"
	}
	return s
}

// TestDiscordSecondEndIsRefused asserts a second /end in the same thread is
// swallowed rather than acted on twice: the thread row is no longer open, so
// the entry point warns and returns. The seen-set is keyed on the event id, so
// a byte-identical repeat would be dropped before ever reaching this path —
// hence the second fixture carries its own message id.
func TestDiscordSecondEndIsRefused(t *testing.T) {
	// The gateway loop logs while this test reads, so the sink is mutex-guarded.
	buf := &syncBuffer{} // the second /end's refusal must be READ, not assumed
	gw := newFakeGateway(frameHello, frameReady, frameThreadEnd, frameThreadEnd2)
	q, threadID := startRealQueueThreadConnector(t, gw, capturingSyncLogger(buf))

	waitFor(t, "the awaiting thought closed once", func() bool {
		got, err := q.GetThought(threadID)
		return err == nil && got.Status == thought.ThoughtComplete
	})
	// Give the second /end a bounded window to do any damage it is going to.
	waitFor(t, "the second /end to be handled", func() bool {
		got, err := q.GetThought(threadID)
		return err == nil && got.Metadata[thought.MetadataClosedBy] == "discord"
	})
	got, err := q.GetThought(threadID)
	if err != nil {
		t.Fatalf("GetThought: %v", err)
	}
	if got.Status != thought.ThoughtComplete {
		t.Errorf("status = %s, want complete", got.Status)
	}
	if got.Metadata[thought.MetadataClosedBy] != "discord" {
		t.Errorf("closed_by = %q, want discord", got.Metadata[thought.MetadataClosedBy])
	}

	// The refusal must be OBSERVABLE: the second /end found the row closed and
	// warned instead of reaching the closer a second time. Without this the test
	// is vacuous — one /end alone satisfies every assertion above.
	if n := strings.Count(buf.String(), "no open conversation"); n != 1 {
		t.Errorf("the second /end logged the no-open-conversation warning %d times, want exactly 1 (log: %q)", n, showBuf(buf.String()))
	}
	if strings.Contains(buf.String(), "could not close the conversation") {
		t.Error("the second /end reached the closer and failed there; it must be refused before the close")
	}
}

// TestDiscordThreadRestartDoesNotSpawnASecondThought asserts the deterministic
// thread id is the backstop a restart leans on: a fresh connector has forgotten
// the thread row entirely (the in-memory seen-set forgets with it), so the
// redelivered first message takes the fresh-conversation path — and derives the
// same id, which the queue's own duplicate door refuses. The thread still
// carries exactly one conversation.
func TestDiscordThreadRestartDoesNotSpawnASecondThought(t *testing.T) {
	threadID := threadThoughtID("room", "g1", "c1", "t1")
	q, err := thought.NewQueue(thought.Config{MaxConcurrent: 4, SlotExhaustion: thought.PolicyQueue}, thought.NewMemoryStore())
	if err != nil {
		t.Fatalf("NewQueue: %v", err)
	}
	// The thought the FIRST connector opened for this thread, before the
	// restart: pending, waiting to be claimed, keyed on the deterministic id.
	if err := q.Enqueue(&thought.Thought{
		ID:       threadID,
		Prompt:   "conversation",
		Status:   thought.ThoughtPending,
		Metadata: map[string]string{thought.MetadataRole: thought.RoleConversation},
	}); err != nil {
		t.Fatalf("Enqueue (first run): %v", err)
	}

	gw := newFakeGateway(frameHello, frameReady, frameThreadMsg1)
	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{roomSubscription()}
	cfg.Gateway = GatewayConfig{Dial: gw.dialer(), BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: (&fakeResolver{}).resolve}
	c := New(cfg)
	if err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: q}); err != nil {
		t.Fatalf("Start (restart): %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	waitFor(t, "the session to be established", func() bool { return len(gw.sentFrames()) >= 2 })
	// Give the redelivery a bounded window to spawn anything it is going to.
	time.Sleep(100 * time.Millisecond)
	if got := len(q.GetThoughts()); got != 1 {
		t.Fatalf("the restarted connector holds %d thoughts, want 1 (the deterministic id must refuse the second)", got)
	}
	one, err := q.GetThought(threadID)
	if err != nil {
		t.Fatalf("GetThought: %v", err)
	}
	if one.ID != threadID {
		t.Errorf("thought id = %q, want %q", one.ID, threadID)
	}
}

// TestDiscordQuietThreadStaysAwaitingIndefinitely asserts nothing but /end
// closes a conversation: a thread whose thought is awaiting input, with no
// further message and no end command, is still awaiting input after a window
// and its connector is still running. There is no idle timeout to race.
func TestDiscordQuietThreadStaysAwaitingIndefinitely(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady)
	q, threadID := startRealQueueThreadConnector(t, gw, discardLogger())

	time.Sleep(150 * time.Millisecond)
	got, err := q.GetThought(threadID)
	if err != nil {
		t.Fatalf("GetThought: %v", err)
	}
	if got.Status != thought.ThoughtAwaitingInput {
		t.Errorf("status = %s, want awaiting_input (a quiet thread must not be closed by anything but /end)", got.Status)
	}
	if src := got.Metadata[thought.MetadataClosedBy]; src != "" {
		t.Errorf("closed_by = %q, want empty", src)
	}
	if gw.closedOnce() {
		t.Error("the connector's session was closed; a quiet thread must leave it running")
	}
}

// TestDiscordGatewayRefusedCredentialIsInertNotFatal asserts a credential the
// environment will not resolve warns and starts NOTHING, rather than failing
// Start or half-starting a loop. The declaration is otherwise valid, so the
// credential is the only reason there is no gateway.
func TestDiscordGatewayRefusedCredentialIsInertNotFatal(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady, frameThreadMsg1)
	cfg := Config{
		Credential: "DISCORD_BOT_TOKEN",
		Env:        func(string) string { return "" },
	}
	cfg.Subscriptions = []Subscription{roomSubscription()}
	cfg.Gateway = GatewayConfig{Dial: gw.dialer(), BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, ResolveChannel: (&fakeResolver{}).resolve}
	ts := &fakeTS{}
	buf := &syncBuffer{}
	c := New(cfg)
	if err := c.Start(context.Background(), connector.Deps{Log: capturingSyncLogger(buf), ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v (an unresolved credential is inert, not fatal)", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	time.Sleep(50 * time.Millisecond)
	if n := ts.count(); n != 0 {
		t.Errorf("enqueued %d thoughts with no credential, want 0", n)
	}
	if buf.String() == "" {
		t.Error("nothing was logged; an inert start must say why")
	}
	if gw.closedOnce() {
		t.Error("the gateway was dialled despite the missing credential; the loop should never have started")
	}
	// NAVI-736 / ADR 0054 d7: the refused credential is reported through the
	// SDK health self-report capability, so the navi's health view names it.
	if got := c.HealthReason(); strings.Contains(got, "credential") == false {
		t.Errorf("HealthReason() = %q, want a reason naming the missing credential", got)
	}
}

// TestDiscordGatewayHealthFailureIsInertNotFatal asserts a gateway that cannot
// be reached does not take the connector down with it: Start still returns nil,
// the loop stays inert, nothing is enqueued and nothing panics.
func TestDiscordGatewayHealthFailureIsInertNotFatal(t *testing.T) {
	cfg := discordCredConfig()
	cfg.Subscriptions = []Subscription{roomSubscription()}
	cfg.Gateway = GatewayConfig{
		Dial: func(context.Context, string) (gatewayConn, error) {
			return nil, errors.New("dial refused")
		},
		BackoffMin: time.Millisecond,
		BackoffMax: 5 * time.Millisecond,
	}
	ts := &fakeTS{}
	c := New(cfg)
	if err := c.Start(context.Background(), connector.Deps{Log: discardLogger(), ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v (an unreachable gateway is inert, not fatal)", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	time.Sleep(50 * time.Millisecond)
	if n := ts.count(); n != 0 {
		t.Errorf("enqueued %d thoughts with no gateway, want 0", n)
	}
	if err := c.Stop(); err != nil {
		t.Errorf("Stop: %v", err)
	}
}

// TestDiscordEndOnAConversationThatLeftAwaitingClosesTheRow pins the wedge the
// /end review item found: a thread row that still says "open" while its thought
// is no longer awaiting_input (the runtime completed/failed/cancelled it) made
// CloseAwaiting return ErrInvalidTransition and the row stay open forever —
// every later message in that thread landed on the dead thought. Such a /end
// must close the row and the next message opens a fresh conversation.
func TestDiscordEndOnAConversationThatLeftAwaitingClosesTheRow(t *testing.T) {
	// Frame 1 opens the conversation; before the /end frame the runtime
	// completes the awaiting thought out of band (as a conversation that was
	// closed elsewhere), so the /end finds a non-awaiting thought.
	gw := newFakeGateway(frameHello, frameReady, frameThreadMsg1, frameThreadEnd, frameThreadMsg2)
	buf := &syncBuffer{}
	q, threadID := startRealQueueThreadConnector(t, gw, capturingSyncLogger(buf))

	waitFor(t, "the thread conversation was opened", func() bool {
		got, err := q.GetThought(threadID)
		return err == nil && got != nil
	})
	// Drive the conversation out of awaiting_input behind the connector's back:
	// CloseAwaiting with a different source, exactly as another closer would.
	if err := q.CloseAwaiting(threadID, "elsewhere"); err != nil {
		t.Fatalf("CloseAwaiting: %v", err)
	}

	// The /end arrives after the thought is no longer awaiting. The row must be
	// closed rather than left pointing at a thought that can never close again:
	// the next message then opens a fresh conversation thought (a new id) rather
	// than being routed to the completed one.
	waitFor(t, "the row was closed and a fresh conversation opened", func() bool {
		all := q.GetThoughts()
		return len(all) > 1
	})
	if n := strings.Count(buf.String(), "could not close the conversation"); n != 0 {
		t.Errorf("/end logged a close failure %d times, want 0: an already-left conversation must close the row, not fail", n)
	}
}

// TestDiscordEnqueueSetsOriginFromTheSubscriptionPrincipal is the NAVI-939
// Origin fix (ADR 0068 decisions 5 and 10): an inbound thought records the
// verified principal that caused it instead of leaving Origin zero, which made
// the navi credit itself with what a person did.
func TestDiscordEnqueueSetsOriginFromTheSubscriptionPrincipal(t *testing.T) {
	c := New(discordCredConfig())
	ts := &fakeTS{}
	deps := connector.Deps{Log: discardLogger(), ThoughtSystem: ts}
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		Principal: principal.MustParse("connector:discord"),
	}
	ev := inboundEvent{ID: "msg-9", Guild: "g1", Channel: "c1", ThreadID: "c1", Author: "alice", AuthorID: "42", Content: "hi"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	got := ts.first()
	if got.Origin.String() != "connector:discord" {
		t.Errorf("origin = %q, want the declared service principal", got.Origin)
	}
	if got.OriginInfo.Transport != "discord" || got.OriginInfo.Channel != connector.ChannelConnector {
		t.Errorf("origin info = %+v, want transport discord and channel connector", got.OriginInfo)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != "" {
		t.Errorf("author_principal = %q, want absent without a resolver", got.Metadata[connector.MetadataAuthorPrincipal])
	}
}

// TestDiscordEnqueueResolvesALinkedAuthor pins ADR 0068 decision 5 end to end
// for the Discord connector: a linked author makes the thought act as the human
// and is recorded as author_principal, while the declared prompt still names the
// display author.
func TestDiscordEnqueueResolvesALinkedAuthor(t *testing.T) {
	c := New(discordCredConfig())
	ts := &fakeTS{}
	human := principal.MustParse("user:alice@example.com")
	deps := connector.Deps{
		Log:           discardLogger(),
		ThoughtSystem: ts,
		Identity: connector.IdentityResolverFunc(func(_ context.Context, id connector.ExternalIdentity) (principal.Ref, bool, error) {
			if id.Provider != "discord" || id.Subject != "42" {
				t.Errorf("evidence = %+v, want the author's snowflake", id)
			}
			return human, true, nil
		}),
	}
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		Principal: principal.MustParse("connector:discord"), ResolveAuthor: true,
	}
	ev := inboundEvent{ID: "msg-10", Guild: "g1", Channel: "c1", ThreadID: "c1", Author: "alice", AuthorID: "42", Content: "hi"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	got := ts.first()
	if got.Origin != human {
		t.Errorf("origin = %q, want the resolved human", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != human.String() {
		t.Errorf("author_principal = %q, want %q", got.Metadata[connector.MetadataAuthorPrincipal], human)
	}
	if got.Metadata["principal"] != human.String() {
		t.Errorf("principal = %q, want the acting principal", got.Metadata["principal"])
	}
	if got.Metadata["author"] != "alice" {
		t.Errorf("author = %q, want the display name kept for the prompt", got.Metadata["author"])
	}
}

// TestDiscordEnqueueRequireKnownAuthorDropsAnUnlinkedEvent pins ADR 0068
// decision 6: a subscription that requires a known author drops an unlinked
// event rather than attributing it to the connector, and the drop is HANDLED,
// not an error (so the event is not retried forever).
func TestDiscordEnqueueRequireKnownAuthorDropsAnUnlinkedEvent(t *testing.T) {
	c := New(discordCredConfig())
	ts := &fakeTS{}
	deps := connector.Deps{
		Log:           discardLogger(),
		ThoughtSystem: ts,
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.Ref{}, false, nil
		}),
	}
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		ResolveAuthor: true, RequireKnownAuthor: true,
	}
	ev := inboundEvent{ID: "msg-11", Guild: "g1", Channel: "c1", ThreadID: "c1", Author: "stranger", AuthorID: "99", Content: "hi"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent returned %v, want a handled drop", err)
	}
	if ts.count() != 0 {
		t.Errorf("enqueued %d thoughts, want 0 (dropped)", ts.count())
	}
}

// TestDiscordEnqueueMissKeepsTheSubscriptionPrincipal pins the MISS half of
// ADR 0068 decision 6 (NAVI-942): a resolver IS composed and the subscription
// DOES resolve authors, but no link matches the speaker, so the thought falls
// back to the declared service principal and records NO author_principal —
// absence is what tells a reader the event fell back rather than resolved.
func TestDiscordEnqueueMissKeepsTheSubscriptionPrincipal(t *testing.T) {
	c := New(discordCredConfig())
	ts := &fakeTS{}
	deps := connector.Deps{
		Log:           discardLogger(),
		ThoughtSystem: ts,
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.Ref{}, false, nil // a miss, not a failure
		}),
	}
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		Principal: principal.MustParse("connector:discord"), ResolveAuthor: true,
	}
	ev := inboundEvent{ID: "msg-miss", Guild: "g1", Channel: "c1", ThreadID: "c1", Author: "stranger", AuthorID: "77", Content: "hi"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	got := ts.first()
	if got == nil {
		t.Fatal("no thought enqueued; a miss without RequireKnownAuthor must fall back, not drop")
	}
	if got.Origin.String() != "connector:discord" {
		t.Errorf("origin = %q, want the declared service principal on a miss", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != "" {
		t.Errorf("author_principal = %q, want absent on a miss", got.Metadata[connector.MetadataAuthorPrincipal])
	}
	if got.OriginInfo.Transport != "discord" || got.OriginInfo.Channel != connector.ChannelConnector {
		t.Errorf("origin info = %+v, want the binding facts even on a miss", got.OriginInfo)
	}
}

// TestDiscordEnqueueResolveAuthorOffIgnoresTheResolver pins ADR 0068 decision
// 4's off-by-default (NAVI-942): with ResolveAuthor unset the connector behaves
// exactly as it did before the seam existed — the declared service principal
// and no author_principal — and the composed resolver is never consulted.
func TestDiscordEnqueueResolveAuthorOffIgnoresTheResolver(t *testing.T) {
	c := New(discordCredConfig())
	ts := &fakeTS{}
	called := 0
	deps := connector.Deps{
		Log:           discardLogger(),
		ThoughtSystem: ts,
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			called++
			return principal.MustParse("user:alice@example.com"), true, nil
		}),
	}
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		Principal: principal.MustParse("connector:discord"), // ResolveAuthor NOT set
	}
	ev := inboundEvent{ID: "msg-off", Guild: "g1", Channel: "c1", ThreadID: "c1", Author: "alice", AuthorID: "42", Content: "hi"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	if called != 0 {
		t.Errorf("resolver consulted %d times with ResolveAuthor off, want 0", called)
	}
	got := ts.first()
	if got.Origin.String() != "connector:discord" {
		t.Errorf("origin = %q, want the declared service principal when resolution is off", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != "" {
		t.Errorf("author_principal = %q, want absent when resolution is off", got.Metadata[connector.MetadataAuthorPrincipal])
	}
}

// TestDiscordEnqueueNilResolverIsUnchanged pins the no-resolver half of ADR
// 0068 decision 4 (NAVI-942): a subscription declaring ResolveAuthor against a
// navi that composed no resolver behaves exactly as it did before the seam —
// the declared service principal, no author_principal — because
// AttributeAuthor short-circuits on a nil resolver rather than failing.
func TestDiscordEnqueueNilResolverIsUnchanged(t *testing.T) {
	c := New(discordCredConfig())
	ts := &fakeTS{}
	deps := connector.Deps{Log: discardLogger(), ThoughtSystem: ts} // Identity nil
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		Principal: principal.MustParse("connector:discord"), ResolveAuthor: true,
	}
	ev := inboundEvent{ID: "msg-nil", Guild: "g1", Channel: "c1", ThreadID: "c1", Author: "alice", AuthorID: "42", Content: "hi"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	got := ts.first()
	if got.Origin.String() != "connector:discord" {
		t.Errorf("origin = %q, want the declared service principal with no resolver", got.Origin)
	}
	if got.Metadata[connector.MetadataAuthorPrincipal] != "" {
		t.Errorf("author_principal = %q, want absent with no resolver", got.Metadata[connector.MetadataAuthorPrincipal])
	}
}

// openThreadConnector builds a connector over a recording thought system with
// an OPEN thread row for t1 pointing at thoughtID, so the continuation path in
// enqueueEvent is reachable. It returns the connector and the fake, and
// installs thoughtID as a live awaiting_input thought unless live is false.
func openThreadConnector(t *testing.T, ts *fakeTS, thoughtID string, live bool) *Connector {
	t.Helper()
	c := New(discordCredConfig())
	store, err := newThreadStore(nil)
	if err != nil {
		t.Fatalf("newThreadStore: %v", err)
	}
	c.threads = store
	c.threads.putThreadThought("room", "g1", "c1", "t1", thoughtID, time.Now())
	if live {
		ts.setThought(&thought.Thought{ID: thoughtID, Status: thought.ThoughtAwaitingInput})
	}
	return c
}

// TestDiscordRequireKnownAuthorDropsAnUnlinkedContinuation is the NAVI-942
// decision that the RequireKnownAuthor drop is decided BEFORE the thread
// lookup: a message from an UNLINKED speaker in a thread that already has an
// open conversation is refused rather than delivered into it, so a shared
// channel's declared control is not silently narrowed to first messages only.
// The companion below shows the same continuation IS delivered when the
// subscription does not require a known author, so this is the declaration's
// effect and not a broken continuation path.
func TestDiscordRequireKnownAuthorDropsAnUnlinkedContinuation(t *testing.T) {
	ts := &fakeTS{}
	threadID := threadThoughtID("room", "g1", "c1", "t1")
	c := openThreadConnector(t, ts, threadID, true)
	deps := connector.Deps{
		Log:           discardLogger(),
		ThoughtSystem: ts,
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.Ref{}, false, nil // the second speaker is not linked
		}),
	}
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		Principal: principal.MustParse("connector:discord"), ResolveAuthor: true, RequireKnownAuthor: true,
	}
	ev := inboundEvent{ID: "msg-cont", Guild: "g1", Channel: "c1", ParentChannel: "c1", ThreadID: "t1", Author: "stranger", AuthorID: "99", Content: "me too"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent returned %v, want a handled drop", err)
	}
	if got := ts.responds() + ts.routes(); got != 0 {
		t.Errorf("delivered %d messages into the conversation, want 0 (the unlinked speaker is dropped)", got)
	}
	if got := ts.count(); got != 0 {
		t.Errorf("enqueued %d thoughts, want 0 (dropped, not reopened)", got)
	}
}

// TestDiscordUnlinkedContinuationIsDeliveredWithoutRequireKnown is the control
// for the drop above: the SAME unlinked continuation, in a subscription that
// does not require a known author, falls back to the declared service principal
// and is delivered into the open conversation. It proves the drop is the
// declaration's doing and not a continuation path that never worked.
func TestDiscordUnlinkedContinuationIsDeliveredWithoutRequireKnown(t *testing.T) {
	ts := &fakeTS{}
	threadID := threadThoughtID("room", "g1", "c1", "t1")
	c := openThreadConnector(t, ts, threadID, true)
	deps := connector.Deps{
		Log:           discardLogger(),
		ThoughtSystem: ts,
		Identity: connector.IdentityResolverFunc(func(context.Context, connector.ExternalIdentity) (principal.Ref, bool, error) {
			return principal.Ref{}, false, nil
		}),
	}
	sub := Subscription{
		Name: "room", Guilds: []string{"g1"}, Events: []EventKind{EventMessageCreate},
		Principal: principal.MustParse("connector:discord"), ResolveAuthor: true, // no RequireKnownAuthor
	}
	ev := inboundEvent{ID: "msg-cont-ok", Guild: "g1", Channel: "c1", ParentChannel: "c1", ThreadID: "t1", Author: "stranger", AuthorID: "99", Content: "me too"}
	if err := c.enqueueEvent(context.Background(), deps, sub, EventMessageCreate, ev, time.Now()); err != nil {
		t.Fatalf("enqueueEvent: %v", err)
	}
	if got := ts.responds(); got != 1 {
		t.Errorf("responded %d times, want 1 (a miss falls back and the continuation is delivered)", got)
	}
	if got := ts.count(); got != 0 {
		t.Errorf("enqueued %d thoughts, want 0 (a continuation never opens a second thought)", got)
	}
}
