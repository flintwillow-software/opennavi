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
		Allow: func(principal.Ref) error {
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
