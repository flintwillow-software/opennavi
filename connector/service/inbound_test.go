package service_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/connector/service"
	"github.com/flintwillow-software/opennavi/principal"
	svc "github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/p2p"
	"github.com/flintwillow-software/opennavi/service/server"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
)

// This file gates the service connector's INBOUND half (ADR 0063 decision 4):
// a declared STREAM operation consumed into thoughts through
// connector.Deps.ThoughtSystem — the connector's existing inbound path, not a
// new component and not a second seam beside connector.Deps.Webhooks. The
// claims falsified here are the ones decision 4 rests on: chunks become
// thoughts; a subscription stops cleanly at Stop (no reader, no goroutine);
// and a CUT stream is SIGNALLED to the consumer, never silent.

// streamDeclaration builds a declaration with one request/response op and one
// declared STREAM op, so a test can pin that only a declared stream may be
// subscribed to.
func streamDeclaration(t *testing.T) svc.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}}}`))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	def := func(name string) tool.Def {
		return tool.Def{
			Name:         "demo_" + name,
			Description:  "Demo operation.",
			InputSchema:  schema,
			OutputFormat: "text",
			Access:       tool.AccessReadOnly,
			Recovery:     "none",
		}
	}
	return svc.Declaration{
		Name: "demo",
		Operations: []svc.Operation{
			{Name: "search", Kind: svc.OpKindResponse, Def: def("search")},
			{Name: "watch", Kind: svc.OpKindStream, Def: def("watch")},
		},
	}
}

// ── the inbound fixtures ─────────────────────────────────────────────────

// streamBackend is a StreamBackend the test drives: it yields a scripted set of
// chunks through the sink, and its behaviour is chosen per subscription call
// (a clean end, a cut after N chunks, or a provider refusal).
type streamBackend struct {
	mu       sync.Mutex
	calls    int
	chunks   []string
	cutAfter int    // >0: cut the stream after this many chunks
	refuse   string // non-empty: refuse the call with this error before any chunk
	hold     chan struct{}
}

func (b *streamBackend) Call(context.Context, principal.Ref, string, map[string]any) (string, error) {
	return "", errors.New("streamBackend serves no request/response operation")
}

func (b *streamBackend) Stream(ctx context.Context, _ principal.Ref, _ string, _ map[string]any, sink server.StreamSink) error {
	b.mu.Lock()
	b.calls++
	chunks := append([]string(nil), b.chunks...)
	cutAfter := b.cutAfter
	refuse := b.refuse
	hold := b.hold
	b.mu.Unlock()

	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if refuse != "" {
		return errors.New(refuse)
	}
	for i, ch := range chunks {
		if cutAfter > 0 && i == cutAfter {
			// A CUT: the backend returns an error, so the server writes an
			// error frame then an end frame (error-then-end, decision 3).
			return errors.New("backend cut the stream")
		}
		if err := sink(ch); err != nil {
			return err
		}
	}
	return nil
}

func (b *streamBackend) callCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls
}

// providerWithStream stands up U1's serving core over a streamBackend on a real
// libp2p host via service/p2p, returning the provider's dialable address.
func providerWithStream(t *testing.T, id testIdentity, decl svc.Declaration, be *streamBackend) string {
	t.Helper()
	srv, err := server.New(server.Config{
		Declaration: decl,
		Backend:     be,
		Verify:      keyedVerifier(id.Ref(), id.PublicKey()),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	h := testHost(t)
	a, err := p2p.New(h, srv)
	if err != nil {
		t.Fatalf("new adapter: %v", err)
	}
	a.Start()
	t.Cleanup(a.Stop)
	info := peer.AddrInfo{ID: h.ID(), Addrs: h.Addrs()}
	return info.Addrs[0].String() + "/p2p/" + h.ID().String()
}

// recordingTS is a structural thought.ThoughtSystem (ADR 0004 rule 2) that
// records what the inbound half enqueued, so a test reads the thoughts a
// subscription produced without a datastore in the loop.
type recordingTS struct {
	mu     sync.Mutex
	queued []*thought.Thought
}

func (s *recordingTS) Enqueue(t *thought.Thought) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = append(s.queued, t)
	return nil
}

func (s *recordingTS) RouteMessage(string, string) error { return nil }
func (s *recordingTS) Pause(string) error                { return nil }
func (s *recordingTS) Resume(string) error               { return nil }
func (s *recordingTS) Cancel(string) error               { return nil }
func (s *recordingTS) BumpPriority(string, int) error    { return nil }
func (s *recordingTS) Retry(string) error                { return nil }
func (s *recordingTS) Complete(string, string) error     { return nil }
func (s *recordingTS) Fail(string, string) error         { return nil }
func (s *recordingTS) GetThought(string) (*thought.Thought, error) {
	return nil, thought.ErrThoughtNotFound
}
func (s *recordingTS) GetThoughts() []*thought.Thought {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*thought.Thought(nil), s.queued...)
}
func (s *recordingTS) OnEvent(func(thought.Event)) {}

func (s *recordingTS) thoughts() []*thought.Thought {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*thought.Thought(nil), s.queued...)
}

// waitFor polls until cond holds or the deadline passes, so a test waits on the
// subscription goroutine rather than on a fixed sleep.
func waitFor(t *testing.T, d time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
}

// newInboundConnector builds a connector declaring one stream subscription.
func newInboundConnector(t *testing.T, id testIdentity, decl svc.Declaration, addr string, sub service.Subscription) *service.Connector {
	t.Helper()
	caller := testHost(t)
	return service.New(service.Config{
		Declaration:   decl,
		Peer:          addr,
		Host:          func() host.Host { return caller },
		Identity:      id,
		Subscriptions: []service.Subscription{sub},
	})
}

// ── tests ────────────────────────────────────────────────────────────────

// TestInboundTurnsChunksIntoThoughts is the headline test of decision 4: a
// declared stream operation is subscribed at Start, and each chunk arrives as a
// thought on connector.Deps.ThoughtSystem — the connector's existing inbound
// path. It pins the thought's identity (connector/service metadata, the
// deterministic id, the subscription's prompt and priority) so the inbound half
// is answerable from the queue.
func TestInboundTurnsChunksIntoThoughts(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	be := &streamBackend{chunks: []string{"one", "two", "three"}}
	addr := providerWithStream(t, id, decl, be)

	ts := &recordingTS{}
	c := newInboundConnector(t, id, decl, addr, service.Subscription{
		Name:      "watch-demo",
		Operation: "watch",
		Prompt:    "Handle a demo event",
		Priority:  connector.PriorityValue(2),
	})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	if !waitFor(t, 5*time.Second, func() bool { return len(ts.thoughts()) == 3 }) {
		t.Fatalf("want 3 thoughts from 3 chunks, got %d", len(ts.thoughts()))
	}
	got := ts.thoughts()
	for i, want := range []string{"one", "two", "three"} {
		if got[i].Context != want {
			t.Fatalf("thought %d context = %q, want %q", i, got[i].Context, want)
		}
		if got[i].Prompt != "Handle a demo event" {
			t.Fatalf("thought %d prompt = %q", i, got[i].Prompt)
		}
		if got[i].Priority != 2 {
			t.Fatalf("thought %d priority = %d, want the subscription hint 2", i, got[i].Priority)
		}
		if got[i].Status != thought.ThoughtPending {
			t.Fatalf("thought %d status = %q, want pending", i, got[i].Status)
		}
		md := got[i].Metadata
		if md["connector"] != "service" || md["subscription"] != "watch-demo" || md["operation"] != "watch" {
			t.Fatalf("thought %d metadata = %+v", i, md)
		}
		if md["call_id"] == "" {
			t.Fatalf("thought %d carries no call_id; the chunk is not correlated to its subscription", i)
		}
		// The id is deterministic from the subscription, the call id and the
		// chunk's ordinal (see enqueueChunk): one call's chunk N is always one
		// thought.
		if !strings.HasPrefix(got[i].ID, "service-watch-demo-") || !strings.HasSuffix(got[i].ID, fmt.Sprintf("-%d", i+1)) {
			t.Fatalf("thought %d id = %q, want service-watch-demo-<callid>-%d", i, got[i].ID, i+1)
		}
	}
}

// TestInboundRefusesARequestResponseSubscription pins the declared-kind half of
// decision 4: a subscription naming a request/response operation is refused at
// Start — a declaration error, not a runtime surprise — because the declared
// kind is what decides the shape (ADR 0063 decision 1).
func TestInboundRefusesARequestResponseSubscription(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	addr := providerWithStream(t, id, decl, &streamBackend{})

	c := newInboundConnector(t, id, decl, addr, service.Subscription{
		Name:      "bad",
		Operation: "search", // declared request/response, not a stream
	})
	err := c.Start(context.Background(), connector.Deps{ThoughtSystem: &recordingTS{}})
	if err == nil {
		t.Fatal("Start must refuse a subscription to a request/response operation")
	}
	if !strings.Contains(err.Error(), "not a stream") {
		t.Fatalf("error = %v, want a not-a-stream refusal", err)
	}
}

// TestInboundRefusesAnUndeclaredSubscriptionOperation pins the other half: an
// operation the navi did not declare cannot be subscribed to, so the inbound
// surface is a build-time declaration like the egress one (ADR 0032 decision 8).
func TestInboundRefusesAnUndeclaredSubscriptionOperation(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	addr := providerWithStream(t, id, decl, &streamBackend{})

	c := newInboundConnector(t, id, decl, addr, service.Subscription{Name: "bad", Operation: "nope"})
	err := c.Start(context.Background(), connector.Deps{ThoughtSystem: &recordingTS{}})
	if err == nil {
		t.Fatal("Start must refuse a subscription to an undeclared operation")
	}
	if !strings.Contains(err.Error(), "not declared") {
		t.Fatalf("error = %v, want an undeclared-operation refusal", err)
	}
}

// TestInboundRequiresAThoughtSystem pins the fail-closed default: a connector
// declaring subscriptions in a navi composed without a thought system fails
// Start rather than subscribing into nowhere.
func TestInboundRequiresAThoughtSystem(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	addr := providerWithStream(t, id, decl, &streamBackend{})

	c := newInboundConnector(t, id, decl, addr, service.Subscription{Name: "watch-demo", Operation: "watch"})
	if err := c.Start(context.Background(), connector.Deps{}); err == nil {
		t.Fatal("Start must fail when subscriptions are declared but no thought system is supplied")
	}
}

// TestInboundStopsCleanly pins decision 4's clean stop: Stop cancels the
// subscription and WAITS, so a stopped connector leaves no reader. The provider
// is holding its subscription open (its Stream blocks on ctx), and Stop returns
// only once the reader has gone — and the subscription is CANCELLED, not left
// running.
func TestInboundStopsCleanly(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	hold := make(chan struct{})
	be := &streamBackend{hold: hold}
	addr := providerWithStream(t, id, decl, be)

	ts := &recordingTS{}
	c := newInboundConnector(t, id, decl, addr, service.Subscription{Name: "watch-demo", Operation: "watch"})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Wait until the subscription has been opened (the backend is holding it).
	if !waitFor(t, 5*time.Second, func() bool { return be.callCount() >= 1 }) {
		t.Fatal("the subscription was never opened")
	}

	done := make(chan error, 1)
	go func() { done <- c.Stop() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return: the subscription reader is not being waited on")
	}
	close(hold)

	// A stop is terminal: nothing re-subscribes after it.
	after := be.callCount()
	time.Sleep(150 * time.Millisecond)
	if be.callCount() != after {
		t.Fatalf("the connector re-subscribed after Stop (%d -> %d calls)", after, be.callCount())
	}
}

// TestInboundSignalsACutStream pins decision 3's signal: a stream the provider
// cut (an error frame) is NOT mistaken for a clean end. The consumer's
// subscription is cut and RE-SUBSCRIBED (a new call, no resume), and the cut is
// surfaced rather than swallowed.
func TestInboundSignalsACutStream(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	be := &streamBackend{chunks: []string{"a", "b", "c"}, cutAfter: 1}
	addr := providerWithStream(t, id, decl, be)

	ts := &recordingTS{}
	var logs syncBuffer
	c := service.New(service.Config{
		Declaration:        decl,
		Peer:               addr,
		Host:               func() host.Host { return testHost(t) },
		Identity:           id,
		Subscriptions:      []service.Subscription{{Name: "watch-demo", Operation: "watch"}},
		ResubscribeBackoff: 20 * time.Millisecond,
		Log:                testLogger(&logs),
	})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	// The first chunk arrives, then the cut: the subscription re-subscribes,
	// which is a NEW call (callCount grows), so the cut was SEEN rather than
	// treated as a clean finish.
	if !waitFor(t, 5*time.Second, func() bool { return be.callCount() >= 2 }) {
		t.Fatalf("the cut was not signalled: the subscription was never re-opened (calls=%d)", be.callCount())
	}
	// The chunk before the cut still became a thought.
	if len(ts.thoughts()) == 0 {
		t.Fatal("the chunk before the cut did not become a thought")
	}
	// The cut is LOGGED — the consumer is TOLD, not left believing the
	// subscription finished cleanly.
	if !waitFor(t, 2*time.Second, func() bool { return strings.Contains(logs.String(), "subscription cut") }) {
		t.Fatalf("the cut was not surfaced in the log: %q", logs.String())
	}
}

// TestInboundShedsAChunkTheQueueRefuses pins decision 4's backpressure policy:
// a chunk the queue refuses is SHED — logged and dropped, exactly as a busy
// webhook's rate-limited delivery is — and the subscription is NOT stopped by
// it. The remaining chunks still arrive.
func TestInboundShedsAChunkTheQueueRefuses(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	be := &streamBackend{chunks: []string{"one", "two"}}
	addr := providerWithStream(t, id, decl, be)

	// A thought system that refuses the first enqueue (a full queue, say) and
	// accepts the rest.
	ts := &refusingThenAcceptingTS{refuseN: 1}
	var logs syncBuffer
	c := service.New(service.Config{
		Declaration:   decl,
		Peer:          addr,
		Host:          func() host.Host { return testHost(t) },
		Identity:      id,
		Subscriptions: []service.Subscription{{Name: "watch-demo", Operation: "watch"}},
		Log:           testLogger(&logs),
	})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	// The second chunk (accepted) proves the subscription continued past the
	// shed one.
	if !waitFor(t, 5*time.Second, func() bool { return len(ts.thoughts()) >= 1 }) {
		t.Fatal("the chunk after the shed one did not arrive: the shed stopped the subscription")
	}
	if !waitFor(t, 2*time.Second, func() bool { return strings.Contains(logs.String(), "chunk shed") }) {
		t.Fatalf("the shed chunk was not logged: %q", logs.String())
	}
	if got := ts.thoughts()[0].Context; got != "two" {
		t.Fatalf("the surviving thought carries %q, want the second chunk", got)
	}
}

// refusingThenAcceptingTS refuses the first refuseN enqueues, then accepts.
type refusingThenAcceptingTS struct {
	recordingTS
	mu      sync.Mutex
	seen    int
	refuseN int
}

func (s *refusingThenAcceptingTS) Enqueue(t *thought.Thought) error {
	s.mu.Lock()
	s.seen++
	refuse := s.seen <= s.refuseN
	s.mu.Unlock()
	if refuse {
		return errors.New("queue full")
	}
	return s.recordingTS.Enqueue(t)
}

// syncBuffer is a mutex-guarded log sink. The subscription goroutine writes it
// while the test goroutine polls it with String(), so the two must be
// serialized: a bare strings.Builder here is a data race under -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// testLogger is a logger writing into buf, so a test can assert the inbound
// half SURFACED a cut or a shed rather than swallowing it.
func testLogger(buf io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

// TestInboundCleanEndDoesNotResubscribe pins the OTHER half of decision 3: the
// two ends are DISTINGUISHED. A provider that finishes the subscription with a
// clean end frame has ENDED it, so the supervisor stops — it does not
// resurrect a subscription the provider finished (only a CUT re-subscribes,
// and that is the fault case).
func TestInboundCleanEndDoesNotResubscribe(t *testing.T) {
	id := newTestIdentity(t)
	decl := streamDeclaration(t)
	be := &streamBackend{chunks: []string{"only"}}
	addr := providerWithStream(t, id, decl, be)

	ts := &recordingTS{}
	c := newInboundConnector(t, id, decl, addr, service.Subscription{Name: "watch-demo", Operation: "watch"})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	if !waitFor(t, 5*time.Second, func() bool { return len(ts.thoughts()) == 1 }) {
		t.Fatal("the chunk did not become a thought")
	}
	// A clean end is terminal: the subscription is not re-opened.
	time.Sleep(250 * time.Millisecond)
	if be.callCount() != 1 {
		t.Fatalf("a clean end re-subscribed (%d calls); the two ends are not distinguished", be.callCount())
	}
}
