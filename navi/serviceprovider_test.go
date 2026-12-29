package navi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/tool"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// A navi AS A SERVICE PROVIDER (NAVI-563 U6, ADR 0064), end to end in one
// process: a real navi serving its declared capabilities over REAL in-process
// libp2p hosts, and a caller speaking the service protocol to it. Each test
// falsifies one claim of the ADR rather than restating it:
//
//   (a) a tool NOT in the declaration cannot be invoked over the service, even
//       by a caller granted every tool the navi declares;
//   (b) an ungranted caller, and a caller whose key is not pinned, are refused;
//   (c) a granted principal may call exactly the declared operations it is
//       granted and nothing more;
//   (d) no navi-as-provider is exposed unless the navi declares one.

// The declaration under test: two exposed operations, and one declared tool
// deliberately NOT exposed (ADR 0064 decision 2 — the exposed set is a subset).
const (
	opPing   = "demo_ping"
	opEcho   = "demo_echo"
	opSecret = "demo_secret"
	opWatch  = "demo_watch"
)

const svcStringArg = `{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`

// serviceTool builds a plain declared tool for the provider navi.
func serviceTool(t *testing.T, name, schema string) tool.Tool {
	t.Helper()
	parsed, err := tool.ParseSchema([]byte(schema))
	if err != nil {
		t.Fatalf("tool %s schema: %v", name, err)
	}
	return tool.Tool{
		Def: tool.Def{
			Name:          name,
			Description:   "The " + name + " capability.",
			InputSchema:   parsed,
			OutputFormat:  "text",
			Access:        tool.AccessReadOnly,
			Timeout:       5 * time.Second,
			Recovery:      "none",
			Mode:          tool.ToolModeParallel,
			Tags:          []string{"demo"},
			PromptSnippet: name + " — the demo capability",
			SourceInfo:    tool.SourceInfo{Origin: tool.OriginAuthor},
		},
		Handler: func(context.Context, map[string]any) (string, error) {
			return "called:" + name, nil
		},
	}
}

// caller is a peer that calls the navi's service: its principal reference and
// the keypair the navi pins.
type caller struct {
	ref  principal.Ref
	pub  ed25519.PublicKey
	priv ed25519.PrivateKey
}

func newCaller(t *testing.T, name string) *caller {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	ref, err := principal.New(principal.KindService, name)
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	return &caller{ref: ref, pub: pub, priv: priv}
}

// pinnedPrincipal builds the trust-store entry that pins the caller's key.
func (c *caller) pinnedPrincipal(t *testing.T) *Principal {
	t.Helper()
	key, err := NewEd25519Key(c.ref.Name()+"-1", c.pub)
	if err != nil {
		t.Fatalf("ed25519 key: %v", err)
	}
	p, err := NewPrincipal(c.ref, key)
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	return p
}

// callerHost builds a bare libp2p host for a caller, the same shape
// service/p2p's and internal/relay's own tests use (QUIC + TCP, ephemeral
// ports on loopback).
func callerHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("caller host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// buildProviderNavi assembles a navi that serves `demo` over its own peer host,
// pinning every caller's key, with the given grants declared as a role held by
// `granted`. It adds three tools — opPing and opEcho exposed, opSecret not.
func buildProviderNavi(t *testing.T, grants []Capability, granted *caller, pinned ...*caller) *Navi {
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
		WithService("demo", Op(opPing), Op(opEcho)),
	)
	withDatastore(t, n)
	for _, name := range []string{opPing, opEcho, opSecret} {
		if err := n.Tools.Add(serviceTool(t, name, svcStringArg)); err != nil {
			t.Fatalf("add tool %s: %v", name, err)
		}
	}
	if len(grants) > 0 {
		role, err := NewRole("caller",
			TrustPolicy{Principals: []principal.Ref{granted.ref}},
			CapabilitySet{Allow: Allows(grants...)})
		if err != nil {
			t.Fatalf("role: %v", err)
		}
		if err := n.Roles.Add(role); err != nil {
			t.Fatalf("roles: %v", err)
		}
	}
	return n
}

// everyDeclaredCall is the widest grant the ceiling can express here: every
// TOOL the navi declares (`call:<tool>`) plus both exposed operations
// (`call:demo.<op>`). `call:*` deliberately is NOT used: it exceeds the
// compiled ceiling and the navi refuses to start, which is the referential rule
// working (ADR 0021 decision 11), not a case under test here.
func everyDeclaredCall() []Capability {
	return []Capability{
		Call(opPing), Call(opEcho), Call(opSecret),
		CallOp("demo", opPing), CallOp("demo", opEcho),
	}
}

// serveProvider builds and serves the navi, returning it once its service door
// and peer host are up. Serving() goes true when the collections freeze, before
// serve() has started the doors, so the wait is on the DOORS.
func serveProvider(t *testing.T, n *Navi) *Navi {
	t.Helper()
	cancel, done := startServing(t, n)
	t.Cleanup(func() { stopServing(t, cancel, done) })
	waitServiceDoor(t, n)
	return n
}

// waitServiceDoor polls until the navi's service provider and peer host are
// running, so a test observes a served service rather than a frozen navi.
func waitServiceDoor(t *testing.T, n *Navi) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n.runningServiceProvider() != nil && n.PeerHost() != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the service door never came up (health: %+v)", n.Health())
}

// waitProviderHost polls until the navi's peer host is running, for a navi that
// declares a host but no service.
func waitProviderHost(t *testing.T, n *Navi) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n.PeerHost() != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the peer host never came up (health: %+v)", n.Health())
}

// callOnce opens a FRESH stream from a caller's OWN host to the navi, performs
// the handshake, sends one signed call, reads the answer and closes the stream.
// A fresh stream per call keeps each call's correlation unambiguous — a second
// hello on one stream is a framing error, which the serving core correctly
// reports. The caller dials from a host of its own: a libp2p host cannot dial
// itself, so the caller must not be the provider.
func callOnce(t *testing.T, n *Navi, c *caller, operation string) *service.Frame {
	t.Helper()
	target := n.PeerHost()
	if target == nil {
		t.Fatal("the navi runs no peer host")
	}
	h := callerHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := h.Connect(ctx, peer.AddrInfo{ID: target.ID(), Addrs: target.Addrs()}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := h.NewStream(ctx, target.ID(), service.ProtocolID)
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	defer s.Close()
	return callOnStream(t, s, c, operation)
}

// callOnStream performs the handshake and sends one signed call on an already
// open stream, returning the answer frame.
func callOnStream(t *testing.T, s network.Stream, c *caller, operation string) *service.Frame {
	t.Helper()
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	welcome, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read welcome: %v", err)
	}
	if welcome.Type != service.FrameWelcome {
		t.Fatalf("handshake = %+v (err %q), want a welcome", welcome, welcome.Error)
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
	answer, err := service.ReadFrame(s, 0)
	if err != nil {
		t.Fatalf("read answer: %v", err)
	}
	return answer
}

// ── (a) the declaration is the bound ─────────────────────────────────────

// TestToolOutsideTheDeclarationCannotBeCalled pins ADR 0064 decision 2 and ADR
// 0032 decision 8: the exposed set is the DECLARATION, not the tool catalog. A
// caller granted every tool the navi declares — including `call:demo_secret`
// itself — still cannot reach `demo_secret` OVER THE SERVICE, because the navi
// does not SERVE it: the operation is not in the declaration, so `call:demo.
// demo_secret` is not in the derived ceiling and the compiled policy refuses it.
func TestToolOutsideTheDeclarationCannotBeCalled(t *testing.T) {
	granted := newCaller(t, "granted")
	n := serveProvider(t, buildProviderNavi(t, everyDeclaredCall(), granted, granted))

	decl := n.ServiceDeclaration()
	if decl == nil || len(decl.Operations) != 2 {
		t.Fatalf("served declaration = %+v, want the two exposed operations", decl)
	}
	if decl.Version != "9.9.9" {
		t.Errorf("declaration version = %q, want the navi's own version", decl.Version)
	}

	// The exposed operation is reachable with the same grant …
	if got := callOnce(t, n, granted, opPing); got.Type != service.FrameResult {
		t.Fatalf("exposed operation = %+v, want a result", got)
	}
	// … and the UNEXPOSED tool is not, however widely the caller is granted.
	got := callOnce(t, n, granted, opSecret)
	if got.Type != service.FrameError {
		t.Fatalf("unexposed tool = %+v, want a refusal", got)
	}
	if got.Code != service.CodeRefused {
		t.Errorf("refusal code = %q, want %q", got.Code, service.CodeRefused)
	}
	if !strings.Contains(got.Error, "outside the compiled ceiling") {
		t.Errorf("refusal %q should name the ceiling", got.Error)
	}
}

// TestGrantNamingAnUnexposedOperationFailsCompile pins the other half: a policy
// naming `call:demo.nope` is outside the ceiling, so the navi refuses to start
// rather than carrying a grant that can never apply (ADR 0033).
func TestGrantNamingAnUnexposedOperationFailsCompile(t *testing.T) {
	clearProviderEnv(t)
	n := New("provider", WithService("demo", Op(opPing)), WithProvider(llm.NewMockProvider(streamEvents("ok"))))
	if err := n.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	role, err := NewRole("bad",
		TrustPolicy{Principals: []principal.Ref{principal.MustParse("service:caller")}},
		CapabilitySet{Allow: Allows(CallOp("demo", "nope"))})
	if err != nil {
		t.Fatalf("role: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("roles: %v", err)
	}
	err = n.Validate()
	if err == nil {
		t.Fatal("a grant naming an operation the navi does not serve must fail the compile")
	}
	if !strings.Contains(err.Error(), "ceiling") {
		t.Errorf("error %q should name the ceiling", err)
	}
}

// TestServiceDeclarationRequiresDeclaredTools pins the composition-time check:
// a declaration naming a tool the navi does not declare, or naming no tools at
// all, is a configuration error rather than a silently empty service.
func TestServiceDeclarationRequiresDeclaredTools(t *testing.T) {
	clearProviderEnv(t)
	n := New("provider", WithService("demo", Op("not_a_tool")), WithProvider(llm.NewMockProvider(streamEvents("ok"))))
	if err := n.Validate(); err == nil {
		t.Fatal("a declaration naming an undeclared tool must fail")
	}
	empty := New("empty", WithService("demo"))
	if _, err := empty.serviceDeclaration(); err == nil {
		t.Fatal("a declaration with no operations must fail")
	}
}

// ── (b) the caller must be pinned AND granted ────────────────────────────

// TestUnpinnedCallerIsRefused pins ADR 0042 decision 2 as ADR 0064 decision 3
// applies it: a call is verified against the key the navi PINS, never the key
// the call carried. A well-formed, correctly signed call from a principal the
// navi does not know is refused — a call does not onboard trust by arriving.
func TestUnpinnedCallerIsRefused(t *testing.T) {
	granted := newCaller(t, "granted")
	stranger := newCaller(t, "stranger")
	n := serveProvider(t, buildProviderNavi(t, everyDeclaredCall(), granted, granted))

	got := callOnce(t, n, stranger, opPing)
	if got.Type != service.FrameError {
		t.Fatalf("unpinned caller = %+v, want a refusal", got)
	}
	if got.Code != service.CodeUnverified {
		t.Errorf("refusal code = %q, want %q", got.Code, service.CodeUnverified)
	}
}

// TestPinnedButUngrantedCallerIsRefused pins ADR 0064 decision 3's policy step:
// identity is verified FIRST and is not permission. A pinned caller with no role
// or group granting the operation is refused by the compiled policy — default
// deny, an allow is required (ADR 0021 decision 11).
func TestPinnedButUngrantedCallerIsRefused(t *testing.T) {
	granted := newCaller(t, "granted")
	ungranted := newCaller(t, "ungranted")
	n := serveProvider(t, buildProviderNavi(t, everyDeclaredCall(), granted, granted, ungranted))

	// The granted caller succeeds, so the refusal below is about the GRANT and
	// not about the transport.
	if got := callOnce(t, n, granted, opPing); got.Type != service.FrameResult {
		t.Fatalf("granted caller = %+v, want a result", got)
	}
	got := callOnce(t, n, ungranted, opPing)
	if got.Type != service.FrameError {
		t.Fatalf("ungranted caller = %+v, want a refusal", got)
	}
	if got.Code != service.CodeRefused {
		t.Errorf("refusal code = %q, want %q", got.Code, service.CodeRefused)
	}
	if !strings.Contains(got.Error, "call:demo.demo_ping") {
		t.Errorf("refusal %q should name the capability it refused", got.Error)
	}
}

// ── (c) exactly the granted operations ───────────────────────────────────

// TestGrantedPrincipalMayCallExactlyWhatItIsGranted pins the granularity of ADR
// 0064 decision 3: a grant of ONE operation authorizes that operation and
// nothing else — not a sibling the navi serves, and not a tool the navi does
// not serve. Authorization is per `call:<service>.<op>`, so "these people and
// these operations" is a policy declaration rather than a bespoke admission rule.
func TestGrantedPrincipalMayCallExactlyWhatItIsGranted(t *testing.T) {
	granted := newCaller(t, "granted")
	n := serveProvider(t, buildProviderNavi(t, []Capability{CallOp("demo", opPing)}, granted, granted))

	if got := callOnce(t, n, granted, opPing); got.Type != service.FrameResult || got.Result != "called:"+opPing {
		t.Fatalf("granted operation = %+v, want the tool's own result", got)
	}
	for _, op := range []string{opEcho, opSecret} {
		got := callOnce(t, n, granted, op)
		if got.Type != service.FrameError || got.Code != service.CodeRefused {
			t.Errorf("%s = %+v, want a policy refusal", op, got)
		}
	}
}

// TestAnExplicitDenyWinsOnTheServiceGate pins that the gate is the SAME engine
// as the object surface, so ADR 0021 decision 11's deny-wins rule applies
// unchanged: a deny on one operation beats an allow of the other.
func TestAnExplicitDenyWinsOnTheServiceGate(t *testing.T) {
	granted := newCaller(t, "granted")
	clearProviderEnv(t)
	pins, err := NewPrincipals(granted.pinnedPrincipal(t))
	if err != nil {
		t.Fatalf("trust: %v", err)
	}
	n := New("provider",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1), WithPlanCloseCheck(false),
		WithIdentity(filepath.Join(t.TempDir(), "provider.pem")),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithTrustSource(pins),
		WithService("demo", Op(opPing), Op(opEcho)),
	)
	withDatastore(t, n)
	for _, name := range []string{opPing, opEcho} {
		if err := n.Tools.Add(serviceTool(t, name, svcStringArg)); err != nil {
			t.Fatalf("add tool: %v", err)
		}
	}
	role, err := NewRole("caller",
		TrustPolicy{Principals: []principal.Ref{granted.ref}},
		CapabilitySet{
			Allow: Allows(CallOp("demo", opPing), CallOp("demo", opEcho)),
			Deny:  Allows(CallOp("demo", opEcho)),
		})
	if err != nil {
		t.Fatalf("role: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("roles: %v", err)
	}
	serveProvider(t, n)

	if got := callOnce(t, n, granted, opPing); got.Type != service.FrameResult {
		t.Fatalf("allowed operation = %+v, want a result", got)
	}
	got := callOnce(t, n, granted, opEcho)
	if got.Type != service.FrameError || got.Code != service.CodeRefused {
		t.Fatalf("denied operation = %+v, want a refusal", got)
	}
	if !strings.Contains(got.Error, "explicitly denied") {
		t.Errorf("refusal %q should name the deny", got.Error)
	}
}

// ── (d) nothing is exposed unless declared ───────────────────────────────

// TestNoProviderWithoutADeclaration pins ADR 0064 decision 2: nothing is
// exposed by default. A navi with a peer host, an identity and a trust source —
// everything serving would need — but no WithService runs NO service: the
// protocol has no handler on its host, so a peer cannot even open the stream,
// and the health view records no service door.
func TestNoProviderWithoutADeclaration(t *testing.T) {
	clearProviderEnv(t)
	c := newCaller(t, "caller")
	pins, err := NewPrincipals(c.pinnedPrincipal(t))
	if err != nil {
		t.Fatalf("trust: %v", err)
	}
	n := New("nodecl",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1), WithPlanCloseCheck(false),
		WithIdentity(filepath.Join(t.TempDir(), "nodecl.pem")),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithTrustSource(pins),
	)
	withDatastore(t, n)
	if err := n.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	waitProviderHost(t, n)

	if n.ServiceDeclaration() != nil {
		t.Fatal("a navi that declared no service must report no declaration")
	}
	for _, h := range n.Health() {
		if h.Name == "service" {
			t.Fatalf("a navi that declared no service must run no service door: %+v", h)
		}
	}
	// The protocol has no handler: opening a stream fails rather than being
	// served, so the navi is unreachable over the service protocol at all.
	h := callerHost(t)
	target := n.PeerHost()
	if target == nil {
		t.Fatal("the declared peer host should be running")
	}
	ctx, cancelCtx := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelCtx()
	if err := h.Connect(ctx, peer.AddrInfo{ID: target.ID(), Addrs: target.Addrs()}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := h.NewStream(ctx, target.ID(), service.ProtocolID)
	if err == nil {
		s.Close()
		t.Fatal("an undeclared navi must not accept a service stream")
	}
}

// TestDeclaredServiceReportsItsDoor pins the other side: a declared service
// shows up in the health view and in ServiceDeclaration, so "what does this
// navi expose?" is answerable from the running navi.
func TestDeclaredServiceReportsItsDoor(t *testing.T) {
	granted := newCaller(t, "granted")
	n := serveProvider(t, buildProviderNavi(t, []Capability{CallOp("demo", opPing)}, granted, granted))

	var found bool
	for _, h := range n.Health() {
		if h.Name == "service" {
			found = true
			if h.State != ConnectorOK {
				t.Errorf("service door = %+v, want ok", h)
			}
			if !strings.Contains(h.Addr, "demo") {
				t.Errorf("service door addr = %q, want the service name", h.Addr)
			}
		}
	}
	if !found {
		t.Fatal("a declared service must appear in the health view")
	}
	decl := n.ServiceDeclaration()
	if decl == nil {
		t.Fatal("a declared service must report its declaration")
	}
	// The operations carry the tools' OWN names and schemas (one schema, not
	// two): a navi provider does not rename.
	for _, op := range decl.Operations {
		if len(op.Def.InputSchema.Raw()) == 0 {
			t.Errorf("operation %q lost its schema", op.Name)
		}
		if op.Def.Name != op.Name {
			t.Errorf("operation %q names tool %q; a navi provider does not rename", op.Name, op.Def.Name)
		}
	}
}

// TestServiceWithoutAHostOrTrustIsAStartFailure pins the fail-closed wiring: a
// declaration that cannot be served is reported, not silently dropped.
func TestServiceWithoutAHostOrTrustIsAStartFailure(t *testing.T) {
	clearProviderEnv(t)
	n := New("nohost",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithService("demo", Op(opPing)))
	if err := n.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	if err := n.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if _, err := n.serviceProviderFor(); err == nil {
		t.Fatal("serving a service with no peer host must fail, not serve nothing")
	}
}

// ── the DECLARED KIND decides the dispatch (ADR 0063 d1, ADR 0064 open q2) ──

// buildStreamProviderNavi assembles a navi that serves `demo` with one
// REQUEST/RESPONSE operation (opPing) and one declared STREAM operation
// (opWatch). streamingTool controls whether opWatch's tool DECLARES a
// subscription half: false leaves the declared kind and the tool's ability in
// disagreement, which the serving core must refuse rather than answer with
// nothing; true gives the tool its `tool.StreamHandler` so the stream is served.
func buildStreamProviderNavi(t *testing.T, granted *caller, streamingTool bool, ops ...ServiceOp) *Navi {
	t.Helper()
	clearProviderEnv(t)
	trust, err := NewPrincipals(granted.pinnedPrincipal(t))
	if err != nil {
		t.Fatalf("trust: %v", err)
	}
	n := New("provider",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1), WithPlanCloseCheck(false),
		WithVersion("9.9.9"),
		WithIdentity(filepath.Join(t.TempDir(), "provider.pem")),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithTrustSource(trust),
		WithService("demo", ops...),
	)
	withDatastore(t, n)
	if err := n.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool %s: %v", opPing, err)
	}
	watch := serviceTool(t, opWatch, svcStringArg)
	if streamingTool {
		// opWatch DECLARES its subscription half: three chunks, then close
		// (return). Its synchronous Handler stays, so the same tool serves
		// either kind.
		watch.StreamHandler = func(_ context.Context, _ map[string]any, sink func(string) error) error {
			for _, c := range []string{"one", "two", "three"} {
				if err := sink(c); err != nil {
					return err
				}
			}
			return nil
		}
	}
	if err := n.Tools.Add(watch); err != nil {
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

// callStream opens a FRESH stream from a caller's own host to the navi, performs
// the handshake, sends one signed call and reads frames until the terminal end
// frame, returning everything read. A fresh stream per call keeps each call's
// correlation unambiguous.
func callStream(t *testing.T, n *Navi, c *caller, operation string) []*service.Frame {
	t.Helper()
	target := n.PeerHost()
	if target == nil {
		t.Fatal("the navi runs no peer host")
	}
	h := callerHost(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := h.Connect(ctx, peer.AddrInfo{ID: target.ID(), Addrs: target.Addrs()}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := h.NewStream(ctx, target.ID(), service.ProtocolID)
	if err != nil {
		t.Fatalf("new stream: %v", err)
	}
	defer s.Close()
	if err := service.WriteFrame(s, &service.Frame{Version: service.WireVersion, Type: service.FrameHello}, 0); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if welcome, err := service.ReadFrame(s, 0); err != nil || welcome.Type != service.FrameWelcome {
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
	var frames []*service.Frame
	for i := 0; i < 16; i++ {
		f, err := service.ReadFrame(s, 0)
		if err != nil {
			t.Fatalf("read frame %d: %v", i, err)
		}
		frames = append(frames, f)
		if f.Type == service.FrameEnd || f.Type == service.FrameResult {
			break
		}
	}
	return frames
}

// TestDeclaredStreamKindIsAdvertised pins ADR 0063 decision 1 as ADR 0064 open
// question 2 uses it: the composed declaration carries Kind: stream for a
// `navi.Stream` operation and request/response for a `navi.Op` one, so the
// handshake's welcome tells a consumer which operations stream BEFORE it calls
// one — and the operation is still named by its tool and carries the tool's own
// schema (no renaming; one schema, not two).
func TestDeclaredStreamKindIsAdvertised(t *testing.T) {
	granted := newCaller(t, "granted")
	n := buildStreamProviderNavi(t, granted, false, Op(opPing), Stream(opWatch))
	// The declaration is composed at Validate and at assembly, so a navi that
	// has only been validated reports the same declaration Run would compile.
	if err := n.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	decl := n.ServiceDeclaration()
	if decl == nil {
		t.Fatal("a declared service must report its declaration")
	}
	ping, ok := decl.Operation(opPing)
	if !ok {
		t.Fatalf("declared operation %s is missing", opPing)
	}
	if ping.Streams() {
		t.Errorf("%s is declared a stream; navi.Op declares request/response", opPing)
	}
	watch, ok := decl.Operation(opWatch)
	if !ok {
		t.Fatalf("declared operation %s is missing", opWatch)
	}
	if !watch.Streams() || watch.Kind != service.OpKindStream {
		t.Errorf("%s kind = %q, want %q", opWatch, watch.Kind, service.OpKindStream)
	}
	// A navi provider does not rename: the operation is the tool's name and
	// carries the tool's own schema.
	for _, op := range []service.Operation{ping, watch} {
		if op.Def.Name != op.Name {
			t.Errorf("operation %q names tool %q; a navi provider does not rename", op.Name, op.Def.Name)
		}
		if len(op.Def.InputSchema.Raw()) == 0 {
			t.Errorf("operation %q lost its schema", op.Name)
		}
	}
}

// TestStreamOpAgainstANonStreamingToolIsRefused pins the refusal at the navi
// provider's own seam: a service that DECLARES a stream operation over a tool
// whose handler is synchronous only is refused with service.ErrNotStreaming
// over the wire — never silently answered with a result frame or a chunkless
// clean end. The declared kind is the contract, and where the tool cannot honour
// it the call is refused, exactly as service/server refuses a stream against a
// backend that cannot stream.
func TestStreamOpAgainstANonStreamingToolIsRefused(t *testing.T) {
	granted := newCaller(t, "granted")
	n := serveProvider(t, buildStreamProviderNavi(t, granted, false, Op(opPing), Stream(opWatch)))

	// The request/response sibling works, so the refusal below is about the
	// declared KIND and not about the transport or the grant.
	if got := callOnce(t, n, granted, opPing); got.Type != service.FrameResult {
		t.Fatalf("request/response operation = %+v, want a result", got)
	}
	got := callOnce(t, n, granted, opWatch)
	if got.Type != service.FrameError {
		t.Fatalf("stream op over a non-streaming tool = %+v, want a refusal", got)
	}
	if got.Code != service.CodeNotStreaming {
		t.Errorf("refusal code = %q, want %q", got.Code, service.CodeNotStreaming)
	}
	if !strings.Contains(got.Error, service.ErrNotStreaming.Error()) {
		t.Errorf("refusal %q should name ErrNotStreaming", got.Error)
	}
}

// TestStreamOpOverAStreamingToolEmitsChunksThenEnd is the positive half: a tool
// that DECLARES a stream handler is served as a subscription — one chunk frame
// per sink call, each correlated to the call, then a terminal end frame — over
// REAL in-process libp2p. It is the seam that turns a navi tool's synchronous
// streaming handler into a subscription (sink-per-chunk, return on close).
func TestStreamOpOverAStreamingToolEmitsChunksThenEnd(t *testing.T) {
	granted := newCaller(t, "granted")
	n := serveProvider(t, buildStreamProviderNavi(t, granted, true, Op(opPing), Stream(opWatch)))

	frames := callStream(t, n, granted, opWatch)
	if len(frames) != 4 {
		t.Fatalf("frames = %d (%+v), want 3 chunks and an end", len(frames), frames)
	}
	for i, want := range []string{"one", "two", "three"} {
		if frames[i].Type != service.FrameChunk || frames[i].Result != want {
			t.Fatalf("frame %d = %+v, want a %q chunk", i, frames[i], want)
		}
	}
	if last := frames[3]; last.Type != service.FrameEnd {
		t.Fatalf("terminal frame = %+v, want an end", last)
	}
}
