package server_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/server"
	"github.com/flintwillow-software/opennavi/tool"
)

// ── an in-test client over the frame codec ───────────────────────────────
//
// The serving core is transport-neutral, so the client here speaks the wire
// directly over a net.Pipe. This is the "tests drive the server with an
// in-test client" the unit calls for, and it exercises the handshake, the
// version negotiation, the caller verification and the dispatch with no libp2p
// in the loop.

type client struct {
	conn net.Conn
}

// dial opens a connection to s, performs the hello/welcome handshake, and
// returns the client plus the service's declared version.
func dial(t *testing.T, s *server.Server) (*client, service.Declaration) {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	go func() { _ = s.Serve(context.Background(), serverConn) }()
	c := &client{conn: clientConn}
	t.Cleanup(func() { _ = clientConn.Close() })
	if err := service.WriteFrame(clientConn, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	frame, err := service.ReadFrame(clientConn, 0)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	if frame.Type != service.FrameWelcome {
		t.Fatalf("welcome frame = %q, want %q (err %q)", frame.Type, service.FrameWelcome, frame.Error)
	}
	if frame.Declaration == nil {
		t.Fatal("welcome carried no declaration")
	}
	return c, *frame.Declaration
}

// send writes one call frame and reads the answer.
func (c *client) send(t *testing.T, call *service.Call) *service.Frame {
	t.Helper()
	if err := service.WriteFrame(c.conn, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
		t.Fatalf("write call: %v", err)
	}
	frame, err := service.ReadFrame(c.conn, 0)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return frame
}

// ── fixtures ─────────────────────────────────────────────────────────────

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

// keyedVerifier verifies signatures against a fixed pinned key — the trust
// store a service already holds (ADR 0042 decision 2).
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

type fixture struct {
	server  *server.Server
	ref     principal.Ref
	priv    ed25519.PrivateKey
	backend *recordingBackend
}

type recordingBackend struct {
	calls    int
	lastOp   string
	lastArgs map[string]any
	lastCall principal.Ref
	err      error
}

func (b *recordingBackend) Call(_ context.Context, caller principal.Ref, op string, args map[string]any) (string, error) {
	b.calls++
	b.lastCall = caller
	b.lastOp = op
	b.lastArgs = args
	if b.err != nil {
		return "", b.err
	}
	return "result:" + op, nil
}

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
	s, err := server.New(server.Config{
		Declaration: testDeclaration(t),
		Backend:     be,
		Verify:      keyedVerifier(ref, pub),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return &fixture{server: s, ref: ref, priv: priv, backend: be}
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

// ── tests ────────────────────────────────────────────────────────────────

func TestHandshakeDeliversTheDeclaration(t *testing.T) {
	f := newFixture(t)
	_, decl := dial(t, f.server)
	if decl.Name != "demo" || decl.Version != "1.2.3" {
		t.Fatalf("declaration = %+v", decl)
	}
	if len(decl.Operations) != 1 || decl.Operations[0].Name != "search" {
		t.Fatalf("operations = %+v", decl.Operations)
	}
	// The operation's schema must survive the wire intact (not be flattened
	// to `{}` by the unexported tool.Schema field).
	if got := string(decl.Operations[0].Def.InputSchema.Raw()); !strings.Contains(got, `"q"`) {
		t.Fatalf("operation schema lost over the wire: %s", got)
	}
}

func TestUnsupportedVersionIsRefused(t *testing.T) {
	f := newFixture(t)
	serverConn, clientConn := net.Pipe()
	go func() { _ = f.server.Serve(context.Background(), serverConn) }()
	defer clientConn.Close()

	if err := service.WriteFrame(clientConn, &service.Frame{Version: 999, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	frame, err := service.ReadFrame(clientConn, 0)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	if frame.Type != service.FrameError || frame.Code != service.CodeVersion {
		t.Fatalf("refusal = %+v, want an error frame with code %q", frame, service.CodeVersion)
	}
}

func TestCallBeforeHandshakeIsRefused(t *testing.T) {
	f := newFixture(t)
	serverConn, clientConn := net.Pipe()
	go func() { _ = f.server.Serve(context.Background(), serverConn) }()
	defer clientConn.Close()

	// A call frame where the hello belongs: the server refuses it as malformed
	// rather than serving it.
	call := f.signedCall(t, "search", map[string]any{"q": "x"})
	if err := service.WriteFrame(clientConn, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
		t.Fatalf("write call: %v", err)
	}
	frame, err := service.ReadFrame(clientConn, 0)
	if err != nil {
		t.Fatalf("read refusal: %v", err)
	}
	if frame.Type != service.FrameError || frame.Code != service.CodeMalformed {
		t.Fatalf("refusal = %+v, want code %q", frame, service.CodeMalformed)
	}
}

func TestCallIsDispatchedToTheBackend(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	answer := c.send(t, f.signedCall(t, "search", map[string]any{"q": "hello"}))
	if answer.Type != service.FrameResult {
		t.Fatalf("answer = %+v, want a result", answer)
	}
	if answer.Result != "result:search" {
		t.Fatalf("result = %q", answer.Result)
	}
	if answer.Re == "" {
		t.Fatal("result frame did not name the call it answers")
	}
	if f.backend.calls != 1 || f.backend.lastOp != "search" {
		t.Fatalf("backend saw %d calls, op %q", f.backend.calls, f.backend.lastOp)
	}
	if f.backend.lastCall != f.ref {
		t.Fatalf("backend saw caller %s, want %s", f.backend.lastCall, f.ref)
	}
	if f.backend.lastArgs["q"] != "hello" {
		t.Fatalf("backend args = %+v", f.backend.lastArgs)
	}
}

func TestTamperedCallIsRefusedAndNotDispatched(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	call := f.signedCall(t, "search", map[string]any{"q": "hello"})
	call.Args["q"] = "tampered" // the signature no longer covers the args
	answer := c.send(t, call)
	if answer.Type != service.FrameError || answer.Code != service.CodeUnverified {
		t.Fatalf("answer = %+v, want an unverified refusal", answer)
	}
	if f.backend.calls != 0 {
		t.Fatalf("backend was called %d times for a tampered call", f.backend.calls)
	}
}

func TestUnknownCallerIsRefused(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	// A well-formed, self-consistent call from a principal the service does
	// not pin: the signature is valid but the pin has no such caller.
	other, err := principal.New(principal.KindNavi, "stranger")
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	call, err := service.NewCall(other, "demo", "search", map[string]any{"q": "x"}, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, other, otherPriv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	answer := c.send(t, call)
	if answer.Type != service.FrameError || answer.Code != service.CodeUnverified {
		t.Fatalf("answer = %+v, want an unverified refusal", answer)
	}
}

func TestExpiredCallIsRefused(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	call, err := service.NewCall(f.ref, "demo", "search", map[string]any{"q": "x"}, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, f.ref, f.priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	// Sent an hour in the past: outside the skew on the expired side only if
	// it set an expiry. Give it one in the past.
	call.ExpiresAt = time.Now().Add(-time.Minute)
	// Re-sign, since ExpiresAt is covered by the signature.
	if err := service.SignCall(call, f.ref, f.priv); err != nil {
		t.Fatalf("re-sign: %v", err)
	}
	answer := c.send(t, call)
	if answer.Type != service.FrameError || answer.Code != service.CodeExpired {
		t.Fatalf("answer = %+v, want an expired refusal", answer)
	}
}

func TestFutureDatedCallIsRefused(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	call, err := service.NewCall(f.ref, "demo", "search", map[string]any{"q": "x"}, time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, f.ref, f.priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	answer := c.send(t, call)
	if answer.Type != service.FrameError || answer.Code != service.CodeExpired {
		t.Fatalf("answer = %+v, want an expired refusal", answer)
	}
}

func TestUnknownOperationIsRefused(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	answer := c.send(t, f.signedCall(t, "nope", map[string]any{"q": "x"}))
	if answer.Type != service.FrameError || answer.Code != service.CodeUnknownOperation {
		t.Fatalf("answer = %+v, want an unknown-operation refusal", answer)
	}
	if f.backend.calls != 0 {
		t.Fatalf("backend was called for an undeclared operation")
	}
}

func TestInvalidArgumentsAreRefused(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	// `q` is required and must be a string.
	answer := c.send(t, f.signedCall(t, "search", map[string]any{}))
	if answer.Type != service.FrameError || answer.Code != service.CodeMalformed {
		t.Fatalf("answer = %+v, want a malformed refusal", answer)
	}
	if f.backend.calls != 0 {
		t.Fatalf("backend was called with invalid arguments")
	}
}

func TestServiceGateRefusesAVerifiedCaller(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, _ := principal.New(principal.KindNavi, "caller")
	be := &recordingBackend{}
	s, err := server.New(server.Config{
		Declaration: testDeclaration(t),
		Backend:     be,
		Verify:      keyedVerifier(ref, pub),
		Allow: func(principal.Ref, string) error {
			return errors.New("not on the guest list")
		},
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	c, _ := dial(t, s)

	call, err := service.NewCall(ref, "demo", "search", map[string]any{"q": "x"}, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, ref, priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	answer := c.send(t, call)
	if answer.Type != service.FrameError || answer.Code != service.CodeRefused {
		t.Fatalf("answer = %+v, want a refused refusal", answer)
	}
	if be.calls != 0 {
		t.Fatalf("backend was called despite the gate")
	}
}

func TestBackendErrorTravelsBackAsARefusal(t *testing.T) {
	f := newFixture(t)
	f.backend.err = errors.New("backend said no")
	c, _ := dial(t, f.server)

	answer := c.send(t, f.signedCall(t, "search", map[string]any{"q": "x"}))
	if answer.Type != service.FrameError || answer.Code != service.CodeRefused {
		t.Fatalf("answer = %+v, want a refused refusal", answer)
	}
	if !strings.Contains(answer.Error, "backend said no") {
		t.Fatalf("refusal %q did not carry the backend's reason", answer.Error)
	}
}

func TestWrongServiceNameIsRefused(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	call, err := service.NewCall(f.ref, "other", "search", map[string]any{"q": "x"}, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, f.ref, f.priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	answer := c.send(t, call)
	if answer.Type != service.FrameError || answer.Code != service.CodeUnknownOperation {
		t.Fatalf("answer = %+v, want an unknown-operation refusal", answer)
	}
}

func TestNewRejectsAnOpenDoor(t *testing.T) {
	if _, err := server.New(server.Config{
		Declaration: testDeclaration(t),
		Backend:     &recordingBackend{},
	}); err == nil {
		t.Fatal("New accepted a server with no caller verifier")
	}
	if _, err := server.New(server.Config{
		Declaration: service.Declaration{Name: "x"},
		Backend:     &recordingBackend{},
		Verify:      keyedVerifier(principal.Ref{}, nil),
	}); err == nil {
		t.Fatal("New accepted a declaration with no operations")
	}
}

func TestMultipleCallsOnOneConnection(t *testing.T) {
	f := newFixture(t)
	c, _ := dial(t, f.server)

	for i := 0; i < 3; i++ {
		answer := c.send(t, f.signedCall(t, "search", map[string]any{"q": "x"}))
		if answer.Type != service.FrameResult {
			t.Fatalf("call %d answer = %+v", i, answer)
		}
	}
	if f.backend.calls != 3 {
		t.Fatalf("backend saw %d calls, want 3", f.backend.calls)
	}
}

// ── declared streams (ADR 0063) ──────────────────────────────────────────
//
// These falsify the four claims U5 makes about streaming over the service
// protocol: the handshake DECLARES which operations stream; a non-streaming
// operation cannot emit chunks; a cut stream is SIGNALLED, not silent; and no
// resumption state exists (a re-subscription is a new call).

// streamDeclaration declares one request/response operation and one stream.
func streamDeclaration(t *testing.T) service.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"topic":{"type":"string"}}}`))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	return service.Declaration{
		Name:    "demo",
		Version: "1.2.3",
		Operations: []service.Operation{
			{
				Name: "search",
				Kind: service.OpKindResponse,
				Def: tool.Def{
					Name: "demo_search", InputSchema: schema, OutputFormat: "text",
					Access: tool.AccessReadOnly, Recovery: "none",
				},
			},
			{
				Name: "watch",
				Kind: service.OpKindStream,
				Def: tool.Def{
					Name: "demo_watch", InputSchema: schema, OutputFormat: "text",
					Access: tool.AccessReadOnly, Recovery: "none",
				},
			},
		},
	}
}

// streamBackend is a Backend that ALSO streams: the two seams are separate, so
// one backend may serve both shapes (ADR 0063 decision 1).
type streamBackend struct {
	*recordingBackend
	// chunks is what Stream yields before returning. If cut is non-nil, Stream
	// yields the chunks then returns cut — a CUT stream, not a clean end.
	chunks []string
	cut    error
	// streams counts Stream invocations, to show a re-subscription is a new
	// call rather than a resumed one.
	streams int
}

func (b *streamBackend) Stream(_ context.Context, _ principal.Ref, _ string, _ map[string]any, sink server.StreamSink) error {
	b.streams++
	for _, c := range b.chunks {
		if err := sink(c); err != nil {
			return err
		}
	}
	return b.cut
}

// newStreamFixture stands up a server whose backend serves both shapes, over
// the stream declaration.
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
	s, err := server.New(server.Config{
		Declaration: streamDeclaration(t),
		Backend:     be,
		Verify:      keyedVerifier(ref, pub),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return &fixture{server: s, ref: ref, priv: priv, backend: be.recordingBackend}, be
}

// sendStream writes a call and reads frames until the terminal end (or error)
// frame, returning every frame read. It fails if the stream ends without a
// terminal frame, so a silent cut is a test failure, not a pass.
func (c *client) sendStream(t *testing.T, call *service.Call) []*service.Frame {
	t.Helper()
	if err := service.WriteFrame(c.conn, &service.Frame{Version: service.WireVersion, Type: service.FrameCall, Call: call}, 0); err != nil {
		t.Fatalf("write call: %v", err)
	}
	var frames []*service.Frame
	for {
		frame, err := service.ReadFrame(c.conn, 0)
		if err != nil {
			t.Fatalf("read stream frame after %d frames: %v (a stream must end with an end frame)", len(frames), err)
		}
		frames = append(frames, frame)
		if frame.Type == service.FrameEnd {
			return frames
		}
	}
}

// TestHandshakeDeclaresWhichOperationsStream pins decision 1: the welcome
// carries the declaration, and the declaration says which operations stream —
// BEFORE a consumer calls one. A consumer never guesses from frames.
func TestHandshakeDeclaresWhichOperationsStream(t *testing.T) {
	f, _ := newStreamFixture(t)
	_, decl := dial(t, f.server)

	search, ok := decl.Operation("search")
	if !ok {
		t.Fatal("declared operation search is missing from the welcome")
	}
	if search.Streams() {
		t.Fatalf("search is declared a stream: %+v", search)
	}
	watch, ok := decl.Operation("watch")
	if !ok {
		t.Fatal("declared operation watch is missing from the welcome")
	}
	if !watch.Streams() || watch.Kind != service.OpKindStream {
		t.Fatalf("watch kind over the wire = %q, want %q", watch.Kind, service.OpKindStream)
	}
}

// TestNonStreamingOperationCannotEmitChunks pins that the declared kind is
// what decides the dispatch: a request/response operation is answered by
// exactly one result frame even when the backend can stream.
func TestNonStreamingOperationCannotEmitChunks(t *testing.T) {
	f, be := newStreamFixture(t)
	be.chunks = []string{"a", "b", "c"}
	c, _ := dial(t, f.server)

	call := f.signedCall(t, "search", map[string]any{"topic": "x"})
	// send() writes the call and reads exactly one answer frame.
	answer := c.send(t, call)
	if answer.Type != service.FrameResult {
		t.Fatalf("answer = %+v, want a single result frame (no chunk path for a response op)", answer)
	}
	if answer.Result != "result:search" {
		t.Fatalf("result = %q", answer.Result)
	}
	// Nothing else is on the wire: the next read would block, so prove the
	// backend was never asked to stream.
	if be.streams != 0 {
		t.Fatalf("backend.Stream ran %d times for a non-streaming operation", be.streams)
	}
}

// TestStreamOpAgainstANonStreamingBackendIsRefused pins the other half: a
// service that DECLARES a stream but whose backend cannot stream refuses with
// the named error rather than silently answering nothing.
func TestStreamOpAgainstANonStreamingBackendIsRefused(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, err := principal.New(principal.KindNavi, "caller")
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	be := &recordingBackend{} // implements Backend only, never StreamBackend
	s, err := server.New(server.Config{
		Declaration: streamDeclaration(t),
		Backend:     be,
		Verify:      keyedVerifier(ref, pub),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	c, _ := dial(t, s)

	call, err := service.NewCall(ref, "demo", "watch", map[string]any{"topic": "x"}, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, ref, priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	answer := c.send(t, call)
	if answer.Type != service.FrameError || answer.Code != service.CodeNotStreaming {
		t.Fatalf("answer = %+v, want a not_streaming refusal", answer)
	}
	if !strings.Contains(answer.Error, service.ErrNotStreaming.Error()) {
		t.Fatalf("refusal %q did not name ErrNotStreaming", answer.Error)
	}
}

// TestStreamOpYieldsChunksThenEnd pins the clean stream: one chunk frame per
// sink call, each correlated to the call, then a terminal end frame.
func TestStreamOpYieldsChunksThenEnd(t *testing.T) {
	f, be := newStreamFixture(t)
	be.chunks = []string{"one", "two", "three"}
	c, _ := dial(t, f.server)

	call := f.signedCall(t, "watch", map[string]any{"topic": "x"})
	frames := c.sendStream(t, call)

	if len(frames) != 4 {
		t.Fatalf("frames = %d (%+v), want 3 chunks and an end", len(frames), frames)
	}
	want := []string{"one", "two", "three"}
	for i, w := range want {
		if frames[i].Type != service.FrameChunk {
			t.Fatalf("frame %d = %q, want %q", i, frames[i].Type, service.FrameChunk)
		}
		if frames[i].Result != w {
			t.Fatalf("chunk %d = %q, want %q", i, frames[i].Result, w)
		}
		if frames[i].Re != call.ID {
			t.Fatalf("chunk %d correlates to %q, want call %q", i, frames[i].Re, call.ID)
		}
	}
	if last := frames[3]; last.Type != service.FrameEnd || last.Re != call.ID {
		t.Fatalf("terminal frame = %+v, want an end correlated to %q", last, call.ID)
	}
}

// TestCutStreamIsSignalledNotSilent pins decision 3: a stream that is CUT is
// told to the consumer — an error frame and then a terminal end frame — rather
// than left looking like a clean end.
func TestCutStreamIsSignalledNotSilent(t *testing.T) {
	f, be := newStreamFixture(t)
	be.chunks = []string{"one"}
	be.cut = errors.New("provider lost the upstream")
	c, _ := dial(t, f.server)

	frames := c.sendStream(t, f.signedCall(t, "watch", map[string]any{"topic": "x"}))
	if len(frames) != 3 {
		t.Fatalf("frames = %d (%+v), want a chunk, an error, and an end", len(frames), frames)
	}
	if frames[0].Type != service.FrameChunk {
		t.Fatalf("frame 0 = %q, want a chunk", frames[0].Type)
	}
	if frames[1].Type != service.FrameError || frames[1].Code != service.CodeRefused {
		t.Fatalf("frame 1 = %+v, want an error frame signalling the cut", frames[1])
	}
	if !strings.Contains(frames[1].Error, "provider lost the upstream") {
		t.Fatalf("the cut's reason was not carried: %q", frames[1].Error)
	}
	if frames[2].Type != service.FrameEnd {
		t.Fatalf("frame 2 = %q, want a terminal end frame after the error", frames[2].Type)
	}
}

// TestNoResumeStateExists pins decision 3's other half: a cut stream ends the
// subscription and there is NO cursor, no resumption and no server-side state.
// A second call is a NEW call that starts the sequence from the beginning.
func TestNoResumeStateExists(t *testing.T) {
	f, be := newStreamFixture(t)
	be.chunks = []string{"one", "two"}
	be.cut = errors.New("cut")
	c, _ := dial(t, f.server)

	first := c.sendStream(t, f.signedCall(t, "watch", map[string]any{"topic": "x"}))
	if first[len(first)-1].Type != service.FrameEnd {
		t.Fatalf("first stream did not terminate: %+v", first)
	}
	// The cut changed nothing on the server: a fresh call starts over, and the
	// second call's id differs from the first's — there is no subscription to
	// resume.
	be.cut = nil
	second := c.sendStream(t, f.signedCall(t, "watch", map[string]any{"topic": "x"}))
	if len(second) != 3 {
		t.Fatalf("second stream = %d frames (%+v), want the full sequence again", len(second), second)
	}
	if second[0].Result != "one" {
		t.Fatalf("second stream resumed at %q; a re-subscription must start over", second[0].Result)
	}
	if be.streams != 2 {
		t.Fatalf("Stream ran %d times, want 2 (one per call, no shared state)", be.streams)
	}
}

// TestChunkBeyondTheFrameBoundEndsTheStream pins decision 2's bound: a chunk
// larger than the frame bound is refused by the sink (checked before
// allocation), the backend's Stream returns that error, and the consumer sees
// an error frame then a terminal end frame.
func TestChunkBeyondTheFrameBoundEndsTheStream(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, _ := principal.New(principal.KindNavi, "caller")
	// The chunk is larger than the DEFAULT frame bound, so the sink's own
	// WriteFrame refuses it before writing a byte (the bound is checked before
	// allocation in both directions). The server keeps the default bound so the
	// handshake — whose declaration is itself a frame — still succeeds.
	be := &streamBackend{recordingBackend: &recordingBackend{}, chunks: []string{strings.Repeat("x", service.DefaultMaxFrame+1)}}
	s, err := server.New(server.Config{
		Declaration: streamDeclaration(t),
		Backend:     be,
		Verify:      keyedVerifier(ref, pub),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	c, _ := dial(t, s)

	call, err := service.NewCall(ref, "demo", "watch", map[string]any{"topic": "x"}, time.Now())
	if err != nil {
		t.Fatalf("new call: %v", err)
	}
	if err := service.SignCall(call, ref, priv); err != nil {
		t.Fatalf("sign call: %v", err)
	}
	frames := c.sendStream(t, call)
	if len(frames) != 2 {
		t.Fatalf("frames = %d (%+v), want an error then an end (no chunk ever written)", len(frames), frames)
	}
	if frames[0].Type != service.FrameError || frames[1].Type != service.FrameEnd {
		t.Fatalf("frames = %+v, want error-then-end", frames)
	}
}
