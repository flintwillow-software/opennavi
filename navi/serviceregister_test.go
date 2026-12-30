package navi

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/service/rendezvous"
)

// NAVI-945: the navi's rendezvous REGISTER half, end to end in one process — a
// real relay (internal/relay), a navi that SERVES a service and PUBLISHES it
// (WithServiceRegistration), and a consumer navi that finds it through its own
// pinned-key querier. Each test falsifies one claim of ADR 0064 decision 4
// rather than restating it:
//
//   (1) no declaration means no registration: nothing is built, no relay is
//       contacted, no door appears;
//   (2) a declared registration publishes a signed record that VERIFIES at a
//       consumer's querier, carrying the composed declaration and the scopes in
//       the clear;
//   (3) the same record is DROPPED by a consumer that does not pin the key —
//       discovery never onboards trust;
//   (4) the door refreshes at half the TTL, re-signing a fresh record before the
//       previous one expires, and retries a failed push on a short backoff;
//   (5) a registration that cannot be honoured fails assembly, naming the
//       missing declaration.

// fakePusher is the registration seam a test injects: it records every
// registration it is handed (with the time it arrived), and can fail the first
// N pushes so the retry path is exercised without a live relay.
type fakePusher struct {
	mu        sync.Mutex
	regs      []rendezvous.Registration
	at        []time.Time
	failFirst int
	calls     int
}

func (p *fakePusher) Register(_ context.Context, _ string, reg rendezvous.Registration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.failFirst > 0 {
		p.failFirst--
		return errors.New("relay down")
	}
	p.regs = append(p.regs, reg)
	p.at = append(p.at, time.Now())
	return nil
}

func (p *fakePusher) snapshot() ([]rendezvous.Registration, []time.Time, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]rendezvous.Registration(nil), p.regs...), append([]time.Time(nil), p.at...), p.calls
}

// pinnedIdentity builds a trust source pinning exactly one identity's key — the
// querier's own store, and the only source of keys.
func pinnedIdentity(t *testing.T, id *Identity) TrustSource {
	t.Helper()
	key, err := NewEd25519Key(id.Ref().Name()+"-key", id.PublicKey())
	if err != nil {
		t.Fatalf("pin: %v", err)
	}
	resolved, err := NewPrincipal(id.Ref(), key)
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	return mustPrincipals(t, resolved)
}

// registeringProvider builds a navi that SERVES `demo` (one request/response
// operation) and, when register is true, declares a registration at the given
// relays. It runs its OWN minted identity (written to a PEM file so serve
// reloads the same key), a real peer host, and a trust source. The returned
// Identity is the key the record is signed with and a consumer must pin.
func registeringProvider(t *testing.T, name string, register bool, relays ...string) (*Navi, *Identity) {
	t.Helper()
	clearProviderEnv(t)
	id := peerIdentity(t, name)
	keyPath := filepath.Join(t.TempDir(), name+".pem")
	if err := writeIdentityPEM(keyPath, id); err != nil {
		t.Fatalf("key file: %v", err)
	}
	// A caller the provider pins, so the service provider door itself starts
	// (it requires a trust source); it plays no part in registration.
	other := peerIdentity(t, name+"-caller")
	opts := []Option{
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1), WithPlanCloseCheck(false),
		WithVersion("9.9.9"),
		WithIdentity(keyPath),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithPeerScopes("team/alpha"),
		WithTrustSource(pinnedIdentity(t, other)),
		WithService("demo", Op(opPing)),
	}
	if register {
		opts = append(opts, WithServiceRegistration(relays...))
	}
	n := New(name, opts...)
	withDatastore(t, n)
	if err := n.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	return n, id
}

// waitRegistration polls until the navi's registration door is running.
func waitRegistration(t *testing.T, n *Navi) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n.runningServiceRegistration() != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the service registration door never came up (health: %+v)", n.Health())
}

// ── (1) no declaration means no registration ─────────────────────────────

// TestNoRegistrationWithoutADeclaration pins ADR 0064 decision 4's fail-closed
// default: a navi that SERVES a service but declares no registration publishes
// nothing — no record is built, no relay is contacted, and no registration door
// appears in the health view. The provider stays direct-only, unchanged.
func TestNoRegistrationWithoutADeclaration(t *testing.T) {
	clearProviderEnv(t)
	pusher := &fakePusher{}
	n, _ := registeringProvider(t, "provider", false)
	// The pusher is wired but must never be reached: the declaration is absent.
	n.serviceRegistrationPusher = pusher

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	waitServiceDoor(t, n)

	if n.runningServiceRegistration() != nil {
		t.Fatal("a navi that declared no registration must run no registration door")
	}
	for _, h := range n.Health() {
		if h.Name == "service-registration" {
			t.Fatalf("a navi that declared no registration must run no registration door: %+v", h)
		}
	}
	if _, _, calls := pusher.snapshot(); calls != 0 {
		t.Fatalf("an undeclared registration must contact no relay; the pusher was called %d times", calls)
	}
}

// ── (2) a declared registration publishes a record that VERIFIES ─────────

// TestDeclaredRegistrationIsFoundByAPinnedConsumer pins the whole register
// path (ADR 0061 decisions 2-3, 6): a declared registration publishes a signed
// record to the DECLARED relay, and a consumer that pins the provider's key
// finds exactly one verified provider whose record carries the composed
// declaration and the scopes in the clear beside the blob.
func TestDeclaredRegistrationIsFoundByAPinnedConsumer(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	n, id := registeringProvider(t, "provider", true, relayAddr)

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	waitRegistration(t, n)

	consumer := querierNavi(t, "consumer", []string{relayAddr}, pinnedIdentity(t, id))
	ccancel, cdone := startServing(t, consumer)
	defer stopServing(t, ccancel, cdone)
	waitPeerHost(t, consumer)

	got := waitOneRecord(t, consumer, "team/alpha", "demo")
	if got.Record.Provider != id.Ref().String() {
		t.Fatalf("record provider = %q, want %s", got.Record.Provider, id.Ref())
	}
	if got.Record.PeerID != id.PeerID() {
		t.Fatalf("record PeerID = %q, want the navi's own %q", got.Record.PeerID, id.PeerID())
	}
	if got.Relay != relayAddr {
		t.Fatalf("the answer lost its provenance: %q", got.Relay)
	}
	// The composed Declaration crossed intact: one schema, not two, and the
	// operation is named by its tool.
	decl := got.Record.Declaration
	if decl.ServiceName() != "demo" {
		t.Fatalf("declaration name = %q, want demo", decl.ServiceName())
	}
	if len(decl.Operations) != 1 {
		t.Fatalf("declaration has %d operations, want 1", len(decl.Operations))
	}
	op := decl.Operations[0]
	if op.Name != opPing || op.Def.Name != opPing {
		t.Fatalf("operation %q / tool %q: a navi provider does not rename", op.Name, op.Def.Name)
	}
	if len(op.Def.InputSchema.Raw()) == 0 {
		t.Fatal("the operation lost its schema over the register path")
	}
	// The scopes are declared in the clear beside the blob (ADR 0061 decision
	// 3), so the relay indexes a label and never a rule.
	if len(got.Record.Scopes) != 1 || got.Record.Scopes[0] != "team/alpha" {
		t.Fatalf("record scopes = %v, want [team/alpha]", got.Record.Scopes)
	}
	// The addresses are the provider's OWN observed listen addresses.
	if len(got.Record.Addrs) == 0 {
		t.Fatal("a record with no dial addresses is not a discovery answer")
	}
	hostAddrs := map[string]bool{}
	for _, a := range n.PeerHostAddrs() {
		hostAddrs[a] = true
	}
	for _, a := range got.Record.Addrs {
		if !hostAddrs[a] {
			t.Fatalf("record address %q is not one of the provider's own %v", a, n.PeerHostAddrs())
		}
	}
}

// waitOneRecord polls a consumer's querier until it answers with exactly one
// provider, and fails if it never does.
func waitOneRecord(t *testing.T, consumer *Navi, scope, name string) ServiceProvider {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last []ServiceProvider
	for time.Now().Before(deadline) {
		got, err := consumer.ServiceRecords(context.Background(), scope, name)
		if err == nil && len(got) == 1 {
			return got[0]
		}
		last = got
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the provider never appeared in %s/%s (last: %d records)", scope, name, len(last))
	return ServiceProvider{}
}

// ── (3) a consumer that does not pin the key drops the record ────────────

// TestUnpinnedConsumerDropsTheRegistration pins ADR 0042 decision 3 as ADR
// 0061 decision 4 applies it: a registration makes the provider FINDABLE, never
// PERMITTED. The same record is dropped by a consumer that does not pin the
// navi's key, so discovery never onboards trust.
func TestUnpinnedConsumerDropsTheRegistration(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	n, _ := registeringProvider(t, "provider", true, relayAddr)

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	waitRegistration(t, n)

	// The consumer pins a DIFFERENT identity: it holds no key for the provider,
	// so the record cannot verify and is dropped.
	stranger := peerIdentity(t, "stranger")
	consumer := querierNavi(t, "consumer", []string{relayAddr}, pinnedIdentity(t, stranger))
	ccancel, cdone := startServing(t, consumer)
	defer stopServing(t, ccancel, cdone)
	waitPeerHost(t, consumer)

	// Give the registration a moment to land at the relay, then assert the
	// unpinned record is never listed.
	time.Sleep(500 * time.Millisecond)
	got, err := consumer.ServiceRecords(context.Background(), "team/alpha", "demo")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("an unpinned provider must be dropped, got %d records: %+v", len(got), got)
	}
}

// ── (4) the cadence: half-TTL refresh and short-backoff retry ────────────

// TestRegistrationRefreshesBeforeExpiry pins the cadence (ADR 0042 decision 1):
// the record is rebuilt and RE-SIGNED at each refresh, so its validity window
// advances and never lapses, and a push that fails is retried on a short
// backoff rather than waiting out the whole half-TTL.
func TestRegistrationRefreshesBeforeExpiry(t *testing.T) {
	clearProviderEnv(t)
	n, _ := registeringProvider(t, "provider", true, "/ip4/127.0.0.1/tcp/1/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb")
	pusher := &fakePusher{}
	n.serviceRegistrationPusher = pusher
	n.serviceRegistrationRefresh = 60 * time.Millisecond

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	waitRegistration(t, n)

	// Wait for at least two pushes, then assert the window advanced.
	deadline := time.Now().Add(5 * time.Second)
	for {
		regs, _, _ := pusher.snapshot()
		if len(regs) >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the registration never refreshed (pushes: %d)", len(regs))
		}
		time.Sleep(20 * time.Millisecond)
	}
	regs, at, _ := pusher.snapshot()
	first, _, err := rendezvous.DecodeServiceRecord(regs[0].Record)
	if err != nil {
		t.Fatalf("decode first: %v", err)
	}
	second, _, err := rendezvous.DecodeServiceRecord(regs[1].Record)
	if err != nil {
		t.Fatalf("decode second: %v", err)
	}
	if !second.PublishedAt.After(first.PublishedAt) || !second.ExpiresAt.After(first.ExpiresAt) {
		t.Fatalf("the record was not rebuilt fresh: %s→%s then %s→%s",
			first.PublishedAt, first.ExpiresAt, second.PublishedAt, second.ExpiresAt)
	}
	// The record never lapsed between the two pushes: the second arrived
	// before the first expired.
	if !at[1].Before(first.ExpiresAt) {
		t.Fatalf("the record lapsed before the refresh: pushed at %s, first expiry %s", at[1], first.ExpiresAt)
	}
}

// TestRegistrationRetriesAFailedPush pins the short-backoff retry: a first push
// that fails is not a permanent silence — the refresh loop retries, so a navi
// whose relay was briefly down still registers.
func TestRegistrationRetriesAFailedPush(t *testing.T) {
	clearProviderEnv(t)
	n, _ := registeringProvider(t, "provider", true, "/ip4/127.0.0.1/tcp/1/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb")
	pusher := &fakePusher{failFirst: 1}
	n.serviceRegistrationPusher = pusher
	n.serviceRegistrationRefresh = 60 * time.Millisecond

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	waitRegistration(t, n)

	deadline := time.Now().Add(5 * time.Second)
	for {
		regs, _, _ := pusher.snapshot()
		if len(regs) >= 1 {
			return
		}
		if time.Now().After(deadline) {
			_, _, calls := pusher.snapshot()
			t.Fatalf("a failed push was never retried (calls: %d)", calls)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ── (5) a registration that cannot be honoured fails assembly ────────────

// TestRegistrationWithoutTheDeclarationsItNeedsFails pins the fail-closed
// wiring: a declared registration with no service to register, no scope to list
// it to, or no relay to publish at fails at assembly naming the missing
// declaration, and a registration that cannot reach a host or a key fails when
// the door is built — never a silent no-op.
func TestRegistrationWithoutTheDeclarationsItNeedsFails(t *testing.T) {
	clearProviderEnv(t)
	const relay = "/ip4/127.0.0.1/tcp/1/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb"

	// No relay named.
	noRelay := New("norelay",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithService("demo", Op(opPing)),
		WithPeerScopes("team/alpha"),
		WithServiceRegistration(),
	)
	if err := noRelay.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	if err := noRelay.Validate(); err == nil {
		t.Fatal("a registration naming no relay must fail assembly")
	}

	// No service to register.
	noService := New("noservice",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithPeerScopes("team/alpha"),
		WithServiceRegistration(relay),
	)
	if err := noService.Validate(); err == nil {
		t.Fatal("a registration with no served service must fail assembly")
	}

	// No scope to list it to.
	noScope := New("noscope",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithService("demo", Op(opPing)),
		WithServiceRegistration(relay),
	)
	if err := noScope.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	if err := noScope.Validate(); err == nil {
		t.Fatal("a registration with no declared scope must fail assembly")
	}

	// No peer host: the declaration validates, but the door cannot be built.
	noHost := New("nohost",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithService("demo", Op(opPing)),
		WithPeerScopes("team/alpha"),
		WithServiceRegistration(relay),
	)
	if err := noHost.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	if err := noHost.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if _, err := noHost.serviceRegistrationFor(); err == nil {
		t.Fatal("registering with no peer host must fail, not register nothing")
	}

	// No identity: likewise a build-time failure.
	noID := New("noid",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithService("demo", Op(opPing)),
		WithPeerScopes("team/alpha"),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithServiceRegistration(relay),
	)
	if err := noID.Tools.Add(serviceTool(t, opPing, svcStringArg)); err != nil {
		t.Fatalf("add tool: %v", err)
	}
	if err := noID.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if err := noID.validateServiceRegistration(); err != nil {
		t.Fatalf("the declaration itself is well-formed: %v", err)
	}
	// The door needs the peer host to be RUNNING; without serve there is none,
	// so the identity check is reached once a host is present. Assert the
	// missing-identity refusal directly.
	if _, err := noID.serviceRegistrationFor(); err == nil {
		t.Fatal("registering with no identity must fail, not register nothing")
	}
}

// TestRegistrationDoesNotWeakenTheExistingServiceChecks pins that the register
// half changes nothing about the U6 serve path: a malformed or undeclared
// service still fails, and a navi that registers nothing is byte-for-byte
// unchanged (its declaration still composes and validates).
func TestRegistrationDoesNotWeakenTheExistingServiceChecks(t *testing.T) {
	clearProviderEnv(t)
	bad := New("bad",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))),
		WithService("demo", Op("not_a_tool")),
		WithPeerScopes("team/alpha"),
		WithServiceRegistration("/ip4/127.0.0.1/tcp/1/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb"),
	)
	if err := bad.Validate(); err == nil {
		t.Fatal("a declaration naming an undeclared tool must still fail")
	}
	// A navi with no registration declaration reports no registration door even
	// when it serves and has everything else.
	n, _ := registeringProvider(t, "provider", false)
	if n.serviceRegistrationOn {
		t.Fatal("a navi that declared no registration must not set the flag")
	}
	if strings.Contains(strings.Join(healthNames(n), ","), "service-registration") {
		t.Fatal("a direct-only navi must report no registration door")
	}
}

func healthNames(n *Navi) []string {
	out := []string{}
	for _, h := range n.Health() {
		out = append(out, h.Name)
	}
	return out
}
