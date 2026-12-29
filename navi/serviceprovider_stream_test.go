package navi

import (
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	connsvc "github.com/flintwillow-software/opennavi/connector/service"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// A navi provider's DECLARED STREAM operation over the real wire (NAVI-946
// stage 2). Stage 1 landed the declaration, the registry's streaming dispatch
// and the provider's server.StreamBackend; this file drives the remaining
// claims the issue lists, over REAL in-process libp2p and through the navi's
// own serve path:
//
//   (1) a stream-declared navi tool emits chunks then an end frame, SEEN by a
//       consumer's connector/service Config.Subscriptions consumption — the
//       chunk becomes a thought on connector.Deps.ThoughtSystem, and Stop
//       stops cleanly;
//   (2) the policy gate refuses an unpinned or ungranted caller on the STREAM
//       exactly as on a request — the same call:<service>.<op> lookup on the
//       existing CallerAllowed seam, one vocabulary, no new admission path;
//   (3) a CUT stream is SIGNALLED, not silent: error-then-end (ADR 0063
//       decision 3), no resumption (a re-subscription is a NEW call), and
//       backpressure is the transport's own flow control (decision 2).

// ── fixtures ─────────────────────────────────────────────────────────────

// streamIdentity is a structural connector/service.Identity (ADR 0004 rule 2)
// built from a caller's keypair, so a consumer connector calls the provider as
// the principal the provider pins.
type streamIdentity struct{ c *caller }

func (i streamIdentity) Ref() principal.Ref           { return i.c.ref }
func (i streamIdentity) PublicKey() ed25519.PublicKey { return i.c.pub }
func (i streamIdentity) Sign(m []byte) []byte         { return ed25519.Sign(i.c.priv, m) }

// streamTS is a structural thought.ThoughtSystem (ADR 0004 rule 2) recording
// what a consumer's inbound half enqueued, so a test reads the thoughts a
// subscription produced without a datastore in the loop.
type streamTS struct {
	mu     sync.Mutex
	queued []*thought.Thought
}

func (s *streamTS) Enqueue(t *thought.Thought) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = append(s.queued, t)
	return nil
}
func (s *streamTS) RouteMessage(string, string) error { return nil }
func (s *streamTS) Pause(string) error                { return nil }
func (s *streamTS) Resume(string) error               { return nil }
func (s *streamTS) Cancel(string) error               { return nil }
func (s *streamTS) BumpPriority(string, int) error    { return nil }
func (s *streamTS) Retry(string) error                { return nil }
func (s *streamTS) Complete(string, string) error     { return nil }
func (s *streamTS) Fail(string, string) error         { return nil }
func (s *streamTS) OnEvent(func(thought.Event))       {}
func (s *streamTS) GetThought(string) (*thought.Thought, error) {
	return nil, thought.ErrThoughtNotFound
}
func (s *streamTS) GetThoughts() []*thought.Thought {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*thought.Thought(nil), s.queued...)
}
func (s *streamTS) thoughts() []*thought.Thought { return s.GetThoughts() }

// waitForStream polls until cond holds or the deadline passes, so a test waits
// on the consumer's subscription goroutine rather than on a fixed sleep.
func waitForStream(t *testing.T, d time.Duration, cond func() bool) bool {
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

// buildStreamWatchNavi assembles a navi that serves `demo` with one
// request/response operation (opPing) and one declared STREAM operation
// (opWatch) whose tool's subscription half is `watch`. The provider pins the
// granted caller's key and grants it both `call:demo.demo_ping` and
// `call:demo.demo_watch`, so the policy tests can vary the caller while the
// wire stays fixed.
func buildStreamWatchNavi(t *testing.T, granted *caller, pinned []*caller, watch tool.StreamHandler) *Navi {
	t.Helper()
	clearProviderEnv(t)
	pins := make([]*Principal, 0, len(pinned))
	for _, c := range pinned {
		pins = append(pins, c.pinnedPrincipal(t))
	}
	trust, err := NewPrincipals(pins...)
	if err != nil {
		t.Fatalf("trust: %v", err)
	}
	n := New("provider",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1), WithPlanCloseCheck(false),
		WithVersion("9.9.9"),
		WithIdentity(filepath.Join(t.TempDir(), "provider.pem")),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithTrustSource(trust),
		WithService("demo", Op(opPing), Stream(opWatch)),
	)
	withDatastore(t, n)
	if err := n.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool %s: %v", opPing, err)
	}
	w := serviceTool(t, opWatch, svcStringArg)
	w.StreamHandler = watch
	if err := n.Tools.Add(w); err != nil {
		t.Fatalf("add tool %s: %v", opWatch, err)
	}
	role, err := NewRole("caller",
		TrustPolicy{Principals: []principal.Ref{granted.ref}},
		CapabilitySet{Allow: Allows(CallOp("demo", opPing), CallOp("demo", opWatch))})
	if err != nil {
		t.Fatalf("role: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("roles: %v", err)
	}
	return n
}

// watchChunks is the plain streaming half: emit each chunk, then close (return)
// — sink-per-chunk, return on close.
func watchChunks(chunks ...string) tool.StreamHandler {
	return func(_ context.Context, _ map[string]any, sink func(string) error) error {
		for _, c := range chunks {
			if err := sink(c); err != nil {
				return err
			}
		}
		return nil
	}
}

// openStreamCall dials the navi, performs the handshake and sends one signed
// subscription call for `operation`, returning the open stream and the call.
// A fresh stream per call keeps each call's correlation unambiguous.
func openStreamCall(t *testing.T, n *Navi, c *caller, operation string) (network.Stream, *service.Call) {
	t.Helper()
	target := n.PeerHost()
	if target == nil {
		t.Fatal("the navi runs no peer host")
	}
	h := callerHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	if err := h.Connect(ctx, peer.AddrInfo{ID: target.ID(), Addrs: target.Addrs()}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := h.NewStream(ctx, target.ID(), service.ProtocolID)
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	welcome, err := service.ReadFrame(s, 0)
	if err != nil || welcome.Type != service.FrameWelcome {
		t.Fatalf("handshake = %+v (err %v), want a welcome", welcome, err)
	}
	call, err := service.NewCall(c.ref, "demo", operation, map[string]any{"q": "x"}, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, c.ref, c.priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
		t.Fatalf("write call: %v", err)
	}
	return s, call
}

// readUntilEnd reads frames until the terminal end frame (or a result), so a
// test sees the WHOLE answer including the end frame that terminates a stream.
func readUntilEnd(t *testing.T, s network.Stream) []*service.Frame {
	t.Helper()
	var frames []*service.Frame
	for i := 0; i < 16; i++ {
		f, err := service.ReadFrame(s, 0)
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}
		frames = append(frames, f)
		if f.Type == service.FrameEnd || f.Type == service.FrameResult {
			return frames
		}
	}
	t.Fatalf("no terminal frame after %d frames: %+v", len(frames), frames)
	return nil
}

// ── (1) the wire: chunks then an end frame, consumed as thoughts ──────────

// TestStreamDeclaredNaviToolIsConsumedByTheConnector is the headline: a
// stream-declared navi tool emits chunks then a terminal end frame over REAL
// in-process libp2p, and a consumer's connector/service Config.Subscriptions
// consumption turns each chunk into a thought on connector.Deps.ThoughtSystem
// — the connector's existing inbound path, not a new component (ADR 0063
// decision 4). It also pins the clean stop: Stop cancels and waits, so the
// stopped connector leaves no reader behind.
func TestStreamDeclaredNaviToolIsConsumedByTheConnector(t *testing.T) {
	granted := newCaller(t, "granted")
	n := serveProvider(t, buildStreamWatchNavi(t, granted, []*caller{granted}, watchChunks("one", "two", "three")))

	decl := *n.ServiceDeclaration()
	if op, ok := decl.Operation(opWatch); !ok || !op.Streams() {
		t.Fatalf("served %s is not a declared stream: %+v", opWatch, op)
	}

	ts := &streamTS{}
	c := connsvc.New(connsvc.Config{
		Declaration: decl,
		Peer:        providerAddr(t, n),
		Host:        func() host.Host { return callerHost(t) },
		Identity:    streamIdentity{granted},
		Subscriptions: []connsvc.Subscription{{
			Name:      "watch-demo",
			Operation: opWatch,
			Args:      map[string]any{"q": "x"},
			Prompt:    "Handle a demo event",
		}},
	})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if !waitForStream(t, 5*time.Second, func() bool { return len(ts.thoughts()) == 3 }) {
		t.Fatalf("want 3 thoughts from 3 chunks, got %d", len(ts.thoughts()))
	}
	got := ts.thoughts()
	for i, want := range []string{"one", "two", "three"} {
		if got[i].Context != want {
			t.Errorf("thought %d context = %q, want %q", i, got[i].Context, want)
		}
		if got[i].Metadata["operation"] != opWatch {
			t.Errorf("thought %d operation = %q, want %q", i, got[i].Metadata["operation"], opWatch)
		}
	}

	// Stop stops the subscription cleanly: the connector's Stop cancels and
	// waits for the supervisor, so it returns rather than leaking a reader.
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// The provider finished the subscription with a clean end frame, so the
	// supervisor did NOT re-subscribe: no further thoughts arrive.
	nThoughts := len(ts.thoughts())
	time.Sleep(50 * time.Millisecond)
	if got := len(ts.thoughts()); got != nThoughts {
		t.Errorf("thoughts grew from %d to %d after a clean end; the supervisor re-subscribed", nThoughts, got)
	}
}

// providerAddr renders the running navi's dialable multiaddr.
func providerAddr(t *testing.T, n *Navi) string {
	t.Helper()
	addrs := n.PeerHostAddrs()
	if len(addrs) == 0 {
		t.Fatal("the navi's peer host has no listen address")
	}
	return addrs[0] + "/p2p/" + n.PeerHostID()
}

// ── (2) the policy gate is the same on a stream as on a request ───────────

// TestUnpinnedCallerIsRefusedOnAStream pins ADR 0064 decision 3 on the STREAM
// path: identity is verified FIRST, before the kind is even consulted, so an
// unpinned caller is refused with `unverified` exactly as it is on a request.
// The gate is one seam and one vocabulary; a stream opens no second one.
func TestUnpinnedCallerIsRefusedOnAStream(t *testing.T) {
	granted := newCaller(t, "granted")
	stranger := newCaller(t, "stranger")
	n := serveProvider(t, buildStreamWatchNavi(t, granted, []*caller{granted}, watchChunks("one")))

	s, _ := openStreamCall(t, n, stranger, opWatch)
	got, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	if got.Type != service.FrameError {
		t.Fatalf("unpinned caller on a stream = %+v, want a refusal", got)
	}
	if got.Code != service.CodeUnverified {
		t.Errorf("refusal code = %q, want %q", got.Code, service.CodeUnverified)
	}
}

// TestPinnedButUngrantedCallerIsRefusedOnAStream pins that a stream is
// authorized by the SAME `call:<service>.<op>` lookup on the existing
// CallerAllowed seam as a request (ADR 0064 decision 3): a pinned caller with
// no grant of the operation is refused by the compiled policy — default deny,
// an allow is required — and the refusal NAMES the capability it refused, so
// the stream and the request speak one vocabulary.
func TestPinnedButUngrantedCallerIsRefusedOnAStream(t *testing.T) {
	granted := newCaller(t, "granted")
	ungranted := newCaller(t, "ungranted")
	n := serveProvider(t, buildStreamWatchNavi(t, granted, []*caller{granted, ungranted}, watchChunks("one")))

	// The granted caller streams, so the refusal below is about the GRANT and
	// not about the transport or the declared kind.
	frames := readUntilEnd(t, mustOpen(t, n, granted))
	if len(frames) == 0 || frames[0].Type != service.FrameChunk {
		t.Fatalf("granted caller's stream = %+v, want a chunk", frames)
	}

	s, _ := openStreamCall(t, n, ungranted, opWatch)
	got, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	if got.Type != service.FrameError {
		t.Fatalf("ungranted caller on a stream = %+v, want a refusal", got)
	}
	if got.Code != service.CodeRefused {
		t.Errorf("refusal code = %q, want %q", got.Code, service.CodeRefused)
	}
	if !strings.Contains(got.Error, "call:demo.demo_watch") {
		t.Errorf("refusal %q should name the capability it refused", got.Error)
	}
}

// mustOpen is openStreamCall's stream half, for a test that only needs frames.
func mustOpen(t *testing.T, n *Navi, c *caller) network.Stream {
	t.Helper()
	s, _ := openStreamCall(t, n, c, opWatch)
	return s
}

// ── (3) a cut is SIGNALLED, never silent ─────────────────────────────────

// TestACutStreamIsSignalledByErrorThenEnd pins ADR 0063 decision 3 over the
// wire: a tool's subscription half that FAILS after some chunks is not a silent
// EOF. The serving core writes an ERROR frame and then a terminal END frame, so
// a consumer sees the fault AND a terminal frame rather than a truncated answer
// it might mistake for a clean finish.
func TestACutStreamIsSignalledByErrorThenEnd(t *testing.T) {
	granted := newCaller(t, "granted")
	n := serveProvider(t, buildStreamWatchNavi(t, granted, []*caller{granted},
		func(_ context.Context, _ map[string]any, sink func(string) error) error {
			if err := sink("a"); err != nil {
				return err
			}
			if err := sink("b"); err != nil {
				return err
			}
			return errTestCut // the backend cuts the stream mid-subscription
		}))

	frames := readUntilEnd(t, mustOpen(t, n, granted))
	if len(frames) != 4 {
		t.Fatalf("frames = %d (%+v), want 2 chunks, an error and an end", len(frames), frames)
	}
	for i, want := range []string{"a", "b"} {
		if frames[i].Type != service.FrameChunk || frames[i].Result != want {
			t.Fatalf("frame %d = %+v, want a %q chunk", i, frames[i], want)
		}
	}
	if frames[2].Type != service.FrameError {
		t.Fatalf("frame 2 = %+v, want the error frame that SIGNALS the cut", frames[2])
	}
	if frames[3].Type != service.FrameEnd {
		t.Fatalf("terminal frame = %+v, want an end frame after the error (error-then-end)", frames[3])
	}
}

// errTestCut is an unclassified backend failure — a cut, not a refusal. It is
// the shape a tool's streaming half returns when the subscription breaks.
var errTestCut = errors.New("the tool's subscription half cut the stream")

// TestACutStreamIsResubscribedAsANewCall pins the NO-RESUMPTION half of
// decision 3 through the consumer: a stream the provider cut is SIGNALLED to the
// consumer (the connector's ErrStreamCut), so the supervisor re-subscribes — a
// NEW call with a new id, carrying no cursor, because there is no resume state.
// The chunks before the cut still became thoughts, and the second call (which
// ends cleanly) proves the cut was SEEN rather than treated as a clean finish.
func TestACutStreamIsResubscribedAsANewCall(t *testing.T) {
	granted := newCaller(t, "granted")
	var calls atomic.Int32
	n := serveProvider(t, buildStreamWatchNavi(t, granted, []*caller{granted},
		func(_ context.Context, _ map[string]any, sink func(string) error) error {
			// The FIRST subscription is cut after one chunk; every later one
			// ends cleanly — a re-subscription is a new call, not a resume.
			if calls.Add(1) == 1 {
				if err := sink("a"); err != nil {
					return err
				}
				return errTestCut
			}
			return sink("b")
		}))

	ts := &streamTS{}
	c := connsvc.New(connsvc.Config{
		Declaration:        *n.ServiceDeclaration(),
		Peer:               providerAddr(t, n),
		Host:               func() host.Host { return callerHost(t) },
		Identity:           streamIdentity{granted},
		ResubscribeBackoff: 20 * time.Millisecond,
		Subscriptions:      []connsvc.Subscription{{Name: "watch-demo", Operation: opWatch, Args: map[string]any{"q": "x"}}},
	})
	if err := c.Start(context.Background(), connector.Deps{ThoughtSystem: ts}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	// The cut was SEEN: the provider was called again (a new call), which is
	// only possible if the consumer distinguished the cut from a clean end.
	if !waitForStream(t, 5*time.Second, func() bool { return calls.Load() >= 2 }) {
		t.Fatalf("the cut was not signalled: the subscription was never re-opened (calls=%d)", calls.Load())
	}
	// The chunk before the cut still became a thought.
	if !waitForStream(t, 5*time.Second, func() bool {
		for _, x := range ts.thoughts() {
			if x.Context == "a" {
				return true
			}
		}
		return false
	}) {
		t.Fatal("the chunk before the cut did not become a thought")
	}
}

// ── (3b) backpressure is the transport's own flow control ────────────────

// TestAStreamsBackpressureIsTransportFlowControl pins ADR 0063 decision 2: the
// serving core keeps NO queue and NO server-side subscription state — the sink
// writes the chunk SYNCHRONOUSLY and blocks when the consumer is not reading, so
// a producer cannot run ahead of its consumer without bound. The test does not
// read the stream, and observes that the tool's subscription half is still
// blocked part-way through a large answer; draining the stream then lets it
// finish. If the server buffered the whole answer, the handler would reach the
// end regardless.
func TestAStreamsBackpressureIsTransportFlowControl(t *testing.T) {
	granted := newCaller(t, "granted")
	const total = 400
	chunk := strings.Repeat("x", 32<<10) // 32 KiB per chunk: enough to exceed any transport window

	var emitted atomic.Int32
	n := serveProvider(t, buildStreamWatchNavi(t, granted, []*caller{granted},
		func(ctx context.Context, _ map[string]any, sink func(string) error) error {
			for i := 0; i < total; i++ {
				if err := sink(chunk); err != nil {
					return err
				}
				emitted.Add(1)
			}
			return nil
		}))

	s, _ := openStreamCall(t, n, granted, opWatch)

	// Read exactly one frame, then STOP reading. The handler must block: the
	// transport's window fills and the synchronous sink cannot write past it.
	if f, err := service.ReadFrame(s, 0); err != nil || f.Type != service.FrameChunk {
		t.Fatalf("first frame = %+v (err %v), want a chunk", f, err)
	}
	time.Sleep(300 * time.Millisecond)
	blocked := emitted.Load()
	if blocked >= total {
		t.Fatalf("the handler emitted all %d chunks while nothing was read; the server buffered the stream rather than applying flow control", total)
	}

	// Drain the rest: the subscription completes and the handler reaches the end.
	for {
		f, err := service.ReadFrame(s, 0)
		if err != nil {
			t.Fatalf("drain: %v", err)
		}
		if f.Type == service.FrameEnd {
			break
		}
	}
	if got := emitted.Load(); got != total {
		t.Fatalf("handler emitted %d of %d chunks after the stream drained", got, total)
	}
}
