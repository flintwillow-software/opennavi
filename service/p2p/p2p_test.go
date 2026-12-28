package p2p_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/p2p"
	"github.com/flintwillow-software/opennavi/service/server"
	"github.com/flintwillow-software/opennavi/tool"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// This file gates the libp2p adapter (U1b): the thin bridge from an inbound
// libp2p stream on service.ProtocolID to the transport-neutral serving core.
// The properties that matter: a declared operation round-trips end to end over
// a REAL libp2p connection, and a peer speaking an unknown wire version is
// refused at the handshake — the adapter adding no protocol of its own.

// testHost builds a libp2p host on loopback (QUIC + TCP, ephemeral ports), the
// same shape navi/peerhost.go and internal/relay/relay_test.go use.
func testHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings(
			"/ip4/127.0.0.1/udp/0/quic-v1",
			"/ip4/127.0.0.1/tcp/0",
		),
	)
	if err != nil {
		t.Fatalf("libp2p host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// ── fixtures (mirroring service/server's own test fixtures) ──────────────

func testDeclaration(t *testing.T) service.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	return service.Declaration{
		Name:    "demo",
		Version: "1.2.3",
		Operations: []service.Operation{{
			Name: "search",
			Def: tool.Def{
				Name:         "demo_search",
				Description:  "Search the demo service.",
				InputSchema:  schema,
				OutputFormat: "text",
				Access:       tool.AccessReadOnly,
				Recovery:     "none",
			},
		}},
	}
}

// keyedVerifier verifies a call's signature against the one key the service
// pins (ADR 0042 decision 2).
func keyedVerifier(ref principal.Ref, pub ed25519.PublicKey) service.CallerVerifier {
	return func(caller principal.Ref, payload, sig []byte) error {
		if caller != ref {
			return errors.New("unknown caller")
		}
		if !ed25519.Verify(pub, payload, sig) {
			return errors.New("bad signature")
		}
		return nil
	}
}

// recordingBackend records what the server dispatched. Call runs on the
// server's handler goroutine while the test goroutine reads the record, so the
// mutable fields are guarded by a mutex and read back through accessors —
// without this the race detector (which CI runs) flags the test itself.
type recordingBackend struct {
	mu     sync.Mutex
	nCalls int
	op     string
	args   map[string]any
}

func (b *recordingBackend) Call(_ context.Context, _ principal.Ref, op string, args map[string]any) (string, error) {
	b.mu.Lock()
	b.nCalls++
	b.op = op
	b.args = args
	b.mu.Unlock()
	return "result:" + op, nil
}

func (b *recordingBackend) calls() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.nCalls
}

func (b *recordingBackend) lastOp() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.op
}

func (b *recordingBackend) lastArgs() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make(map[string]any, len(b.args))
	for k, v := range b.args {
		cp[k] = v
	}
	return cp
}

type fixture struct {
	adapter *p2p.Adapter
	host    host.Host
	ref     principal.Ref
	priv    ed25519.PrivateKey
	backend *recordingBackend
}

// newFixture stands up a serving host, a server over a recording backend, and
// the adapter registered on the host.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, err := principal.New(principal.KindNavi, "caller")
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	be := &recordingBackend{}
	srv, err := server.New(server.Config{
		Declaration: testDeclaration(t),
		Backend:     be,
		Verify:      keyedVerifier(ref, pub),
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
	if a.ProtocolID() != service.ProtocolID {
		t.Fatalf("adapter protocol = %q, want %q", a.ProtocolID(), service.ProtocolID)
	}
	return &fixture{adapter: a, host: h, ref: ref, priv: priv, backend: be}
}

func (f *fixture) signedCall(t *testing.T, op string, args map[string]any) *service.Call {
	t.Helper()
	call, err := service.NewCall(f.ref, "demo", op, args, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, f.ref, f.priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	return call
}

// dial opens a libp2p stream to the serving host on service.ProtocolID.
func dial(t *testing.T, from host.Host, to host.Host) network.Stream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	info := peer.AddrInfo{ID: to.ID(), Addrs: to.Addrs()}
	if err := from.Connect(ctx, info); err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := from.NewStream(ctx, to.ID(), service.ProtocolID)
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	return s
}

// ── tests ────────────────────────────────────────────────────────────────

// TestDeclaredOperationRoundTripsOverLibp2p is the headline test: a real
// libp2p stream carries the handshake and a signed call, and the declared
// operation's result comes back. It would fail without the adapter — the
// serving core has nothing to hand a libp2p stream to.
func TestDeclaredOperationRoundTripsOverLibp2p(t *testing.T) {
	f := newFixture(t)
	caller := testHost(t)
	s := dial(t, caller, f.host)
	defer s.Close()

	// The handshake: hello in, welcome (with the declaration) back.
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	welcome, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	if welcome.Type != service.FrameWelcome {
		t.Fatalf("welcome frame = %q (err %q), want %q", welcome.Type, welcome.Error, service.FrameWelcome)
	}
	if welcome.Declaration == nil || welcome.Declaration.Name != "demo" {
		t.Fatalf("welcome declaration = %+v", welcome.Declaration)
	}
	// The operation's schema must survive the libp2p hop intact (not be
	// flattened to `{}` by the unexported tool.Schema field).
	if got := string(welcome.Declaration.Operations[0].Def.InputSchema.Raw()); !strings.Contains(got, `"q"`) {
		t.Fatalf("operation schema lost over libp2p: %s", got)
	}

	// A signed call for the declared operation.
	call := f.signedCall(t, "search", map[string]any{"q": "hello"})
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
		t.Fatalf("write call: %v", err)
	}
	answer, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	if answer.Type != service.FrameResult {
		t.Fatalf("answer = %+v, want a result", answer)
	}
	if answer.Result != "result:search" {
		t.Fatalf("result = %q", answer.Result)
	}
	if answer.Re != call.ID {
		t.Fatalf("result names call %q, want %q", answer.Re, call.ID)
	}
	if f.backend.calls() != 1 || f.backend.lastOp() != "search" {
		t.Fatalf("backend saw %d calls, op %q", f.backend.calls(), f.backend.lastOp())
	}
	if f.backend.lastArgs()["q"] != "hello" {
		t.Fatalf("backend args = %+v", f.backend.lastArgs())
	}
}

// TestUnknownVersionIsRefusedOverLibp2p pins that the adapter adds no protocol
// of its own: a peer speaking a wire version the service does not speak is
// refused AT THE HANDSHAKE, with the version error code, exactly as the
// transport-neutral core refuses it over net.Pipe.
func TestUnknownVersionIsRefusedOverLibp2p(t *testing.T) {
	f := newFixture(t)
	caller := testHost(t)
	s := dial(t, caller, f.host)
	defer s.Close()

	if err := service.WriteFrame(s, &service.Frame{Version: 999, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	frame, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	if frame.Type != service.FrameError || frame.Code != service.CodeVersion {
		t.Fatalf("refusal = %+v, want an error frame with code %q", frame, service.CodeVersion)
	}
	// The refusal is at the handshake: no call was ever dispatched.
	if f.backend.calls() != 0 {
		t.Fatalf("backend was called %d times for a refused handshake", f.backend.calls())
	}
}

// TestManyCallsOnOneStream pins that the adapter does not end a connection
// after one call: the core serves calls in order until the stream ends.
func TestManyCallsOnOneStream(t *testing.T) {
	f := newFixture(t)
	caller := testHost(t)
	s := dial(t, caller, f.host)
	defer s.Close()

	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if _, err := service.ReadFrame(s, 0); err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	for i, q := range []string{"one", "two", "three"} {
		call := f.signedCall(t, "search", map[string]any{"q": q})
		if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
			t.Fatalf("write call %d: %v", i, err)
		}
		answer, err := service.ReadFrame(s, 0)
		if err != nil {
			t.Fatalf("read answer %d: %v", i, err)
		}
		if answer.Type != service.FrameResult || answer.Re != call.ID {
			t.Fatalf("answer %d = %+v, want a result for %q", i, answer, call.ID)
		}
	}
	if f.backend.calls() != 3 {
		t.Fatalf("backend saw %d calls, want 3", f.backend.calls())
	}
}

// TestNewRefusesAWiringMistake pins the fail-closed construction: a nil host
// or a nil server is refused at New rather than panicking at the first
// connection.
func TestNewRefusesAWiringMistake(t *testing.T) {
	srv, err := server.New(server.Config{
		Declaration: testDeclaration(t),
		Backend:     &recordingBackend{},
		Verify:      func(principal.Ref, []byte, []byte) error { return nil },
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if _, err := p2p.New(nil, srv); err == nil {
		t.Fatal("New with a nil host must fail")
	}
	if _, err := p2p.New(testHost(t), nil); err == nil {
		t.Fatal("New with a nil server must fail")
	}
}

// TestStopRemovesTheHandler pins that Stop unregisters the protocol, so a
// stopped adapter accepts no new stream.
func TestStopRemovesTheHandler(t *testing.T) {
	f := newFixture(t)
	caller := testHost(t)
	f.adapter.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := caller.Connect(ctx, peer.AddrInfo{ID: f.host.ID(), Addrs: f.host.Addrs()}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	// With no handler the negotiation fails: the host has no such protocol.
	if _, err := caller.NewStream(ctx, f.host.ID(), service.ProtocolID); err == nil {
		t.Fatal("a stopped adapter must accept no stream on the service protocol")
	}
}

// ── declared streams over a real libp2p stream (ADR 0063) ────────────────

// streamBackend is a Backend that also streams, so the same fixture serves
// both shapes.
type streamBackend struct {
	*recordingBackend
	chunks []string
	cut    error
}

func (b *streamBackend) Stream(_ context.Context, _ principal.Ref, _ string, _ map[string]any, sink server.StreamSink) error {
	for _, c := range b.chunks {
		if err := sink(c); err != nil {
			return err
		}
	}
	return b.cut
}

// streamDeclaration declares one request/response operation and one stream.
func streamDeclaration(t *testing.T) service.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	op := func(name, toolName string, kind service.OpKind) service.Operation {
		return service.Operation{Name: name, Kind: kind, Def: tool.Def{
			Name: toolName, Description: "demo.", InputSchema: schema,
			OutputFormat: "text", Access: tool.AccessReadOnly, Recovery: "none",
		}}
	}
	return service.Declaration{
		Name: "demo", Version: "1.2.3",
		Operations: []service.Operation{
			op("search", "demo_search", service.OpKindResponse),
			op("watch", "demo_watch", service.OpKindStream),
		},
	}
}

// newStreamFixture stands up the adapter over a backend that serves both
// shapes, on the stream declaration.
func newStreamFixture(t *testing.T) (*fixture, *streamBackend) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, err := principal.New(principal.KindNavi, "caller")
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	be := &streamBackend{recordingBackend: &recordingBackend{}}
	srv, err := server.New(server.Config{
		Declaration: streamDeclaration(t),
		Backend:     be,
		Verify:      keyedVerifier(ref, pub),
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
	return &fixture{adapter: a, host: h, ref: ref, priv: priv, backend: be.recordingBackend}, be
}

// TestStreamRoundTripsOverLibp2p pins that the declared stream rides the REAL
// libp2p adapter unchanged: the welcome declares which operation streams, the
// call is answered by chunk frames then a terminal end frame, and each chunk
// is correlated to the call.
func TestStreamRoundTripsOverLibp2p(t *testing.T) {
	f, be := newStreamFixture(t)
	be.chunks = []string{"one", "two"}
	caller := testHost(t)
	s := dial(t, caller, f.host)
	defer s.Close()

	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	welcome, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	watch, ok := welcome.Declaration.Operation("watch")
	if !ok || !watch.Streams() {
		t.Fatalf("welcome did not declare watch as a stream: %+v", welcome.Declaration.Operations)
	}
	search, _ := welcome.Declaration.Operation("search")
	if search.Streams() {
		t.Fatalf("welcome declared search as a stream: %+v", search)
	}

	call := f.signedCall(t, "watch", map[string]any{"q": "x"})
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
		t.Fatalf("write call: %v", err)
	}
	for i, want := range []string{"one", "two"} {
		frame, err := service.ReadFrame(s, 0)
		if err != nil {
			t.Fatalf("read chunk %d: %v", i, err)
		}
		if frame.Type != service.FrameChunk || frame.Result != want || frame.Re != call.ID {
			t.Fatalf("chunk %d = %+v, want %q correlated to %q", i, frame, want, call.ID)
		}
	}
	end, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read end: %v", err)
	}
	if end.Type != service.FrameEnd || end.Re != call.ID {
		t.Fatalf("terminal frame = %+v, want an end correlated to %q", end, call.ID)
	}
}

// TestCutStreamIsSignalledOverLibp2p pins decision 3 across the adapter: a
// stream the provider cuts is SIGNALLED — an error frame then a terminal end
// frame — never left looking like a clean end.
func TestCutStreamIsSignalledOverLibp2p(t *testing.T) {
	f, be := newStreamFixture(t)
	be.chunks = []string{"one"}
	be.cut = errors.New("upstream gone")
	caller := testHost(t)
	s := dial(t, caller, f.host)
	defer s.Close()

	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if _, err := service.ReadFrame(s, 0); err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	call := f.signedCall(t, "watch", map[string]any{"q": "x"})
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
		t.Fatalf("write call: %v", err)
	}
	if frame, err := service.ReadFrame(s, 0); err != nil || frame.Type != service.FrameChunk {
		t.Fatalf("first frame = %+v (err %v), want a chunk", frame, err)
	}
	errFrame, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read error frame: %v", err)
	}
	if errFrame.Type != service.FrameError || !strings.Contains(errFrame.Error, "upstream gone") {
		t.Fatalf("cut was not signalled: %+v", errFrame)
	}
	end, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read end: %v", err)
	}
	if end.Type != service.FrameEnd {
		t.Fatalf("terminal frame = %q, want an end after the error", end.Type)
	}
}
