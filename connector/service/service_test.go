package service_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/connector/service"
	"github.com/flintwillow-software/opennavi/principal"
	svc "github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/p2p"
	"github.com/flintwillow-software/opennavi/service/server"
	"github.com/flintwillow-software/opennavi/tool"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// This file gates the p2p service connector (U2): the client half of ADR 0032
// decision 2. It drives the connector against U1's serving core (server +
// service/p2p) over REAL in-process libp2p hosts, so the properties that
// matter are the ones a navi actually relies on: a declared operation
// round-trips through a tool, the served declaration is VERIFIED against the
// navi's own declaration (never adopted), and the lifecycle gate holds.

// testHost builds a libp2p host on loopback (QUIC + TCP, ephemeral ports), the
// same shape service/p2p and navi/peerhost.go use.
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

// testIdentity is a structural navi.Identity for the tests (ADR 0004 rule 2:
// the connector's Identity interface is satisfied structurally).
type testIdentity struct {
	ref  principal.Ref
	priv ed25519.PrivateKey
}

func newTestIdentity(t *testing.T) testIdentity {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, err := principal.New(principal.KindNavi, "bastilli")
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	return testIdentity{ref: ref, priv: priv}
}

func (i testIdentity) Ref() principal.Ref           { return i.ref }
func (i testIdentity) PublicKey() ed25519.PublicKey { return i.priv.Public().(ed25519.PublicKey) }
func (i testIdentity) Sign(m []byte) []byte         { return ed25519.Sign(i.priv, m) }

func testDeclaration(t *testing.T) svc.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`))
	if err != nil {
		t.Fatalf("parse schema: %v", err)
	}
	return svc.Declaration{
		Name:    "demo",
		Version: "1.2.3",
		Operations: []svc.Operation{{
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
func keyedVerifier(ref principal.Ref, pub ed25519.PublicKey) svc.CallerVerifier {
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
// mutable fields are guarded by a mutex (CI runs the race detector).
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

// provider stands up U1's serving core (server over a recording backend) on a
// real libp2p host via service/p2p, and returns the provider's dialable
// multiaddr and the backend.
func provider(t *testing.T, id testIdentity, decl svc.Declaration) (addr string, be *recordingBackend) {
	t.Helper()
	be = &recordingBackend{}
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
	return info.Addrs[0].String() + "/p2p/" + h.ID().String(), be
}

// newConnector builds a service connector speaking from a fresh caller host
// and returns it plus the tools.
func newConnector(t *testing.T, id testIdentity, decl svc.Declaration, addr string) *service.Connector {
	t.Helper()
	caller := testHost(t)
	c := service.New(service.Config{
		Declaration: decl,
		Peer:        addr,
		Host:        func() host.Host { return caller },
		Identity:    id,
	})
	return c
}

// ── tests ────────────────────────────────────────────────────────────────

// TestSendToolsMapsDeclaredOperations pins ADR 0032 decision 1/2: one tool per
// declared operation, named by the operation's Def.Name, so the consumer's tool
// name and schema are exactly the provider's — one schema, not two.
func TestSendToolsMapsDeclaredOperations(t *testing.T) {
	decl := testDeclaration(t)
	c := service.New(service.Config{
		Declaration: decl,
		Peer:        "/ip4/127.0.0.1/udp/4001/quic-v1",
		Identity:    newTestIdentity(t),
	})
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	if len(tools) != 1 {
		t.Fatalf("got %d tools, want 1", len(tools))
	}
	if tools[0].Def.Name != "demo_search" {
		t.Fatalf("tool name = %q, want demo_search", tools[0].Def.Name)
	}
	if string(tools[0].Def.InputSchema.Raw()) == "" {
		t.Fatal("tool lost its input schema")
	}
}

// TestDeclaredOperationRoundTrips is the headline test: Start negotiates the
// version and verifies the served declaration, and a tool call carries a signed
// request to the provider and returns the operation's result — over a REAL
// libp2p connection, with no libp2p vocabulary in the connector's own code.
func TestDeclaredOperationRoundTrips(t *testing.T) {
	id := newTestIdentity(t)
	decl := testDeclaration(t)
	addr, be := provider(t, id, decl)

	c := newConnector(t, id, decl, addr)
	if err := c.Start(context.Background(), connector.Deps{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	got, err := tools[0].Handler(context.Background(), map[string]any{"q": "hello"})
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	if got != "result:search" {
		t.Fatalf("result = %q, want result:search", got)
	}
	if be.calls() != 1 || be.lastOp() != "search" {
		t.Fatalf("backend saw %d calls, op %q", be.calls(), be.lastOp())
	}
	if be.lastArgs()["q"] != "hello" {
		t.Fatalf("backend args = %+v", be.lastArgs())
	}
}

// TestStartFailsWhenProviderServesDifferentDeclaration pins that the handshake
// VERIFIES the served contract against the navi's declared one — it never
// adopts. A provider that no longer serves the declared operation is a Start
// failure, not a call-time surprise.
func TestStartFailsWhenProviderServesDifferentDeclaration(t *testing.T) {
	id := newTestIdentity(t)
	// The provider serves a DIFFERENT operation than the caller declares.
	served := testDeclaration(t)
	served.Operations[0].Name = "other"
	served.Operations[0].Def.Name = "demo_other"
	addr, _ := provider(t, id, served)

	c := newConnector(t, id, testDeclaration(t), addr)
	err := c.Start(context.Background(), connector.Deps{})
	if err == nil {
		t.Fatal("Start must fail when the served declaration drops the declared operation")
	}
	if !strings.Contains(err.Error(), "missing declared operation") {
		t.Fatalf("error = %v, want a missing-operation refusal", err)
	}
}

// TestStartFailsWhenProviderUnreachable pins that Start probes the provider, so
// an unreachable one is a Start failure rather than a mid-task surprise.
func TestStartFailsWhenProviderUnreachable(t *testing.T) {
	id := newTestIdentity(t)
	decl := testDeclaration(t)
	// A host that is closed immediately: nothing is listening on its addrs.
	dead := testHost(t)
	addr := dead.Addrs()[0].String() + "/p2p/" + dead.ID().String()
	_ = dead.Close()

	c := newConnector(t, id, decl, addr)
	if err := c.Start(context.Background(), connector.Deps{}); err == nil {
		t.Fatal("Start must fail when the provider is unreachable")
	}
}

// TestStartRequiresHost pins the fail-closed default: a connector with no host
// to speak on fails Start rather than opening a socket of its own (ADR 0004 —
// the navi's host is the transport identity).
func TestStartRequiresHost(t *testing.T) {
	id := newTestIdentity(t)
	c := service.New(service.Config{
		Declaration: testDeclaration(t),
		Peer:        "/ip4/127.0.0.1/udp/4001/quic-v1",
		Identity:    id,
	})
	if err := c.Start(context.Background(), connector.Deps{}); err == nil {
		t.Fatal("Start must fail without a Host")
	}
}

// TestToolRefusesBeforeStart pins ADR 0014's lifecycle gate: a tool bound at
// authoring time is a clean error, never a nil dereference, while the connector
// is not serving.
func TestToolRefusesBeforeStart(t *testing.T) {
	c := service.New(service.Config{
		Declaration: testDeclaration(t),
		Peer:        "/ip4/127.0.0.1/udp/4001/quic-v1",
		Identity:    newTestIdentity(t),
	})
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	if _, err := tools[0].Handler(context.Background(), map[string]any{"q": "x"}); !errors.Is(err, connector.ErrNotStarted) {
		t.Fatalf("a tool call before Start must fail with ErrNotStarted, got %v", err)
	}
}

// TestToolRefusesAfterStop pins that Stop clears the gate: a call after Stop
// fails the same way a call before Start does.
func TestToolRefusesAfterStop(t *testing.T) {
	id := newTestIdentity(t)
	decl := testDeclaration(t)
	addr, _ := provider(t, id, decl)

	c := newConnector(t, id, decl, addr)
	if err := c.Start(context.Background(), connector.Deps{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	tools, err := c.SendTools()
	if err != nil {
		t.Fatalf("SendTools: %v", err)
	}
	if _, err := tools[0].Handler(context.Background(), map[string]any{"q": "x"}); !errors.Is(err, connector.ErrNotStarted) {
		t.Fatalf("a tool call after Stop must fail with ErrNotStarted, got %v", err)
	}
}

// TestCallerRefusalSurfacesAsAnError pins that a provider's own refusal (its
// backend error, ADR 0032 decision 5) reaches the caller as an error rather
// than a silent empty result.
func TestCallerRefusalSurfacesAsAnError(t *testing.T) {
	id := newTestIdentity(t)
	decl := testDeclaration(t)
	be := &refusingBackend{}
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
	addr := h.Addrs()[0].String() + "/p2p/" + h.ID().String()

	c := newConnector(t, id, decl, addr)
	if err := c.Start(context.Background(), connector.Deps{}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	tools, _ := c.SendTools()
	_, err = tools[0].Handler(context.Background(), map[string]any{"q": "x"})
	if err == nil {
		t.Fatal("a refused call must return an error")
	}
	if !errors.Is(err, svc.ErrCallerRefused) {
		t.Fatalf("error = %v, want it to wrap ErrCallerRefused", err)
	}
}

type refusingBackend struct{}

func (refusingBackend) Call(context.Context, principal.Ref, string, map[string]any) (string, error) {
	return "", errors.New("not allowed")
}

// TestStartFailsWhenADeclaredOperationKindChanged pins the wire half of ADR
// 0063 decision 1 for the connector: the welcome DECLARES each operation's
// kind, and the client verifies it against the kind the navi declared. A
// provider that quietly turned a request/response operation into a stream has
// changed the contract, and Start fails rather than the navi discovering it
// from a frame it did not expect.
func TestStartFailsWhenADeclaredOperationKindChanged(t *testing.T) {
	id := newTestIdentity(t)
	served := testDeclaration(t)
	served.Operations[0].Kind = svc.OpKindStream // the provider now streams it
	addr, _ := provider(t, id, served)

	c := newConnector(t, id, testDeclaration(t), addr) // the navi declares request/response
	err := c.Start(context.Background(), connector.Deps{})
	if err == nil {
		t.Fatal("Start must fail when the served declaration changes a declared operation's kind")
	}
	if !strings.Contains(err.Error(), "declared kind changed") {
		t.Fatalf("error = %v, want a kind-changed refusal", err)
	}
}

// TestDeclaredKindRoundTripsThroughTheHandshake pins the positive half: a
// connector that declares a stream operation is verified against a provider
// serving the SAME kind, so the declaration rides the welcome intact.
func TestDeclaredKindRoundTripsThroughTheHandshake(t *testing.T) {
	id := newTestIdentity(t)
	decl := testDeclaration(t)
	decl.Operations[0].Kind = svc.OpKindStream
	addr, _ := provider(t, id, decl)

	c := newConnector(t, id, decl, addr)
	if err := c.Start(context.Background(), connector.Deps{}); err != nil {
		t.Fatalf("Start refused a matching declared stream kind: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
