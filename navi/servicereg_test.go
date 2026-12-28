package navi

import (
	"context"
	"crypto/ed25519"
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/rendezvous"
	"github.com/flintwillow-software/opennavi/tool"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/multiformats/go-multiaddr"
)

// The navi's rendezvous querier, end to end in one process: a relay
// (internal/relay) holding records a provider registered, and a navi that asks
// the relays IT DECLARES and believes only what verifies against the keys it
// pins. The properties under test are the security ones: an unpinned provider
// is dropped, a tampered blob is dropped, one bad record does not poison the
// rest, and the same record answered twice appears once.

// testProvider is a standalone provider: its identity, and a libp2p host it
// registers from (the provider SDK path — no navi involved).
type testProvider struct {
	id *Identity
	h  host.Host
}

func newTestProvider(t *testing.T, name string) *testProvider {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("provider host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return &testProvider{id: peerIdentity(t, name), h: h}
}

// declaration is the service the provider publishes.
func declaration(t *testing.T, name string) service.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`))
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	return service.Declaration{
		Name:    name,
		Version: "1.0.0",
		Operations: []service.Operation{{
			Name: "search",
			Def: tool.Def{
				Name:         name + "_search",
				Description:  "Search " + name + ".",
				InputSchema:  schema,
				OutputFormat: "text",
				Access:       tool.AccessReadOnly,
			},
		}},
	}
}

// signedServiceRecord builds and signs a record for the provider.
func signedServiceRecord(t *testing.T, p *testProvider, name string, scopes []string, ttl time.Duration) (rendezvous.ServiceRecord, []byte) {
	t.Helper()
	rec, err := rendezvous.NewServiceRecord(declaration(t, name), p.id.Ref(), p.id.PeerID(),
		[]string{"/ip4/127.0.0.1/tcp/4001"}, scopes, ttl, time.Now())
	if err != nil {
		t.Fatalf("build record: %v", err)
	}
	blob, err := rendezvous.SignServiceRecord(*rec, p.id.Ref(), p.id.priv)
	if err != nil {
		t.Fatalf("sign record: %v", err)
	}
	return *rec, blob
}

// registerAt pushes a signed blob to one relay from the provider's own host.
func registerAt(t *testing.T, p *testProvider, relayAddr, name string, scopes []string, ttl time.Duration, blob []byte) {
	t.Helper()
	ai, err := peerAddrInfo(relayAddr)
	if err != nil {
		t.Fatalf("relay addrinfo: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.h.Connect(ctx, *ai); err != nil {
		t.Fatalf("connect relay: %v", err)
	}
	s, err := p.h.NewStream(ctx, ai.ID, rendezvous.ProtocolID)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer s.Close()
	reg := rendezvous.Registration{Name: name, Scopes: scopes, TTL: ttl, Record: blob}
	if err := rendezvous.WriteRegister(s, reg); err != nil {
		t.Fatalf("write register: %v", err)
	}
	stored, err := rendezvous.ReadAck(s)
	if err != nil {
		t.Fatalf("read ack: %v", err)
	}
	if !stored {
		t.Fatalf("the relay refused the registration of %q", name)
	}
}

// waitPeerHost polls until the navi's peer host is up. Serving() flips before
// serve() builds the host, so a test that queries must wait for the host
// itself rather than for the navi to report serving.
func waitPeerHost(t *testing.T, n *Navi) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if ph := n.runningPeerHost(); ph != nil && ph.Host() != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the peer host was never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pinnedProviders builds a trust source that pins exactly the given providers'
// keys — the querier's own trust store, and the only source of keys.
func pinnedProviders(t *testing.T, providers ...*testProvider) TrustSource {
	t.Helper()
	principals := make([]*Principal, 0, len(providers))
	for _, p := range providers {
		key, err := NewEd25519Key(p.id.Ref().Name()+"-key", p.id.PublicKey())
		if err != nil {
			t.Fatalf("pin: %v", err)
		}
		// The identity helper mints navi:<name>, and the pin must name what the
		// record names — the reference is the identity, not the key.
		resolved, err := NewPrincipal(p.id.Ref(), key)
		if err != nil {
			t.Fatalf("principal: %v", err)
		}
		principals = append(principals, resolved)
	}
	return mustPrincipals(t, principals...)
}

// querierNavi builds a navi that declares the given relays and trusts exactly
// the given sources — and nothing else. It is deliberately not the peer pair of
// peerlink_test: this test is about the querier, so no roster is declared.
func querierNavi(t *testing.T, name string, relays []string, trust TrustSource) *Navi {
	t.Helper()
	keyPath := filepath.Join(t.TempDir(), name+".pem")
	id := peerIdentity(t, name)
	if err := writeIdentityPEM(keyPath, id); err != nil {
		t.Fatalf("key file: %v", err)
	}
	opts := []Option{
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1),
		WithPlanCloseCheck(false),
		WithIdentity(keyPath),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithPeerRelays(relays...),
	}
	if trust != nil {
		opts = append(opts, WithTrustSource(trust))
	}
	n := New(name, opts...)
	if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
		t.Fatalf("model: %v", err)
	}
	return n
}
func mustPrincipals(t *testing.T, ps ...*Principal) TrustSource {
	t.Helper()
	src, err := NewPrincipals(ps...)
	if err != nil {
		t.Fatalf("principals: %v", err)
	}
	return src
}

func peerAddrInfo(addr string) (*peer.AddrInfo, error) {
	ai, err := peer.AddrInfoFromP2pAddr(multiaddr.StringCast(addr))
	if err != nil {
		return nil, err
	}
	return ai, nil
}

func TestServiceRecordsVerifiesAgainstThePinnedTrustStore(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	rec, blob := signedServiceRecord(t, provider, "demo", []string{"team/alpha"}, time.Hour)
	registerAt(t, provider, relayAddr, "demo", []string{"team/alpha"}, time.Hour, blob)

	n := querierNavi(t, "querier", []string{relayAddr}, pinnedProviders(t, provider))
	cancel, done := startServing(t, n)
	waitPeerHost(t, n)
	defer stopServing(t, cancel, done)

	got, err := n.ServiceRecords(context.Background(), "team/alpha", "demo")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("query answered %d providers, want 1", len(got))
	}
	if got[0].Record.Provider != rec.Provider || got[0].Record.Name != "demo" {
		t.Fatalf("wrong provider: %+v", got[0].Record)
	}
	if got[0].Relay != relayAddr {
		t.Fatalf("the answer lost its provenance: %q", got[0].Relay)
	}
	if got[0].Ref() != provider.id.Ref().String() {
		t.Fatalf("Ref = %q, want %s", got[0].Ref(), provider.id.Ref())
	}
	// The operations a consumer would bind survived the whole round trip.
	if len(got[0].Record.Declaration.Operations) != 1 ||
		got[0].Record.Declaration.Operations[0].Def.Name != "demo_search" {
		t.Fatalf("declaration lost: %+v", got[0].Record.Declaration)
	}
}

func TestServiceRecordsDropsUnpinnedAndTamperedRecords(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	honest := newTestProvider(t, "provider")
	stranger := newTestProvider(t, "stranger")

	_, good := signedServiceRecord(t, honest, "demo", []string{"team/alpha"}, time.Hour)
	registerAt(t, honest, relayAddr, "demo", []string{"team/alpha"}, time.Hour, good)

	// A record from a provider this navi does NOT pin: discovery never
	// onboards trust, so it is dropped rather than pinned (ADR 0042 d3).
	_, foreign := signedServiceRecord(t, stranger, "stranger-svc", []string{"team/alpha"}, time.Hour)
	registerAt(t, stranger, relayAddr, "stranger-svc", []string{"team/alpha"}, time.Hour, foreign)

	// A tampered copy of the honest record, published by the stranger: the
	// signature covers the canonical encoding, so the edit must not verify.
	tampered := append([]byte(nil), good...)
	for i := range tampered {
		if tampered[i] == 'd' { // "demo" -> "Demo", inside the signed body
			tampered[i] = 'D'
			break
		}
	}
	registerAt(t, stranger, relayAddr, "tampered", []string{"team/alpha"}, time.Hour, tampered)

	n := querierNavi(t, "querier", []string{relayAddr}, pinnedProviders(t, honest))
	cancel, done := startServing(t, n)
	waitPeerHost(t, n)
	defer stopServing(t, cancel, done)

	got, err := n.ServiceRecords(context.Background(), "team/alpha", "")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("query answered %d providers, want only the pinned one: %+v", len(got), got)
	}
	if got[0].Record.Provider != honest.id.Ref().String() {
		t.Fatalf("the wrong provider survived: %+v", got[0].Record)
	}
}

func TestServiceRecordsDedupesAcrossDeclaredRelays(t *testing.T) {
	clearProviderEnv(t)
	firstRelay := startRelay(t)
	secondRelay := startRelay(t)
	provider := newTestProvider(t, "provider")

	_, blob := signedServiceRecord(t, provider, "demo", []string{"team/alpha"}, time.Hour)
	// The SAME signed blob at two relays: the relay's answer is a hint, so the
	// querier must not report the same provider twice because two relays
	// happened to hold it.
	registerAt(t, provider, firstRelay, "demo", []string{"team/alpha"}, time.Hour, blob)
	registerAt(t, provider, secondRelay, "demo", []string{"team/alpha"}, time.Hour, blob)

	n := querierNavi(t, "querier", []string{firstRelay, secondRelay}, pinnedProviders(t, provider))
	cancel, done := startServing(t, n)
	waitPeerHost(t, n)
	defer stopServing(t, cancel, done)

	got, err := n.ServiceRecords(context.Background(), "team/alpha", "demo")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("the same record from two relays was reported %d times", len(got))
	}
}

func TestServiceRecordsSkipsAnUnreachableDeclaredRelay(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	_, blob := signedServiceRecord(t, provider, "demo", []string{"team/alpha"}, time.Hour)
	registerAt(t, provider, relayAddr, "demo", []string{"team/alpha"}, time.Hour, blob)

	// A declared relay that is not listening must not blind the navi to the
	// one that is: the answer is a hint either way (ADR 0042 d9).
	dead := "/ip4/127.0.0.1/tcp/1/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb"
	n := querierNavi(t, "querier", []string{dead, relayAddr}, pinnedProviders(t, provider))
	cancel, done := startServing(t, n)
	waitPeerHost(t, n)
	defer stopServing(t, cancel, done)

	got, err := n.ServiceRecords(context.Background(), "team/alpha", "demo")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("a live relay's answer was lost: %d providers", len(got))
	}
}

func TestServiceRecordsRefusesWithNoRelaysOrNoTrust(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	// No declared relays: there is nothing to ask, and the refusal names the
	// missing declaration rather than returning an empty answer.
	bare := querierNavi(t, "bare", nil, pinnedProviders(t, provider))
	cancel, done := startServing(t, bare)
	waitPeerHost(t, bare)
	defer stopServing(t, cancel, done)
	if _, err := bare.ServiceRecords(context.Background(), "team/alpha", ""); err == nil {
		t.Fatal("a navi with no declared relays answered a query")
	}

	// Declared relays but no trust source: a record cannot be verified against
	// nothing, so the query is refused rather than answered unverified.
	untrusting := New("untrusting",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1),
		WithPlanCloseCheck(false),
		WithIdentity(filepath.Join(t.TempDir(), "none.pem")),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithPeerRelays(relayAddr),
	)
	if err := untrusting.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
		t.Fatalf("model: %v", err)
	}
	if err := untrusting.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	// The compiled trust set is empty, so no provider can be verified and the
	// querier refuses rather than returning an unverified answer.
	if untrusting.Trust() == nil || len(untrusting.Trust().Sources()) != 0 {
		t.Fatal("the navi should have compiled an empty trust set")
	}
	if _, err := untrusting.ServiceRecords(context.Background(), "team/alpha", ""); err == nil {
		t.Fatal("a navi with no trust source answered a query")
	}
}
func TestServiceKeyResolverRefusesAKeylessPrincipal(t *testing.T) {
	clearProviderEnv(t)
	provider := newTestProvider(t, "provider")

	// A pinned principal with no Ed25519 key cannot verify anything: the
	// resolver refuses rather than returning an empty key that would compare
	// equal to nothing.
	keyless, err := NewPrincipal(provider.id.Ref())
	if err != nil {
		t.Fatalf("principal: %v", err)
	}
	n := querierNavi(t, "querier", []string{"/ip4/127.0.0.1/tcp/1/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb"},
		mustPrincipals(t, keyless))
	resolve := n.serviceKeyResolver()
	key, err := resolve(provider.id.Ref())
	if err == nil && len(key) == ed25519.PublicKeySize {
		t.Fatal("a keyless principal resolved to a usable key")
	}
	// An unknown reference is refused too — that is "discovery never onboards
	// trust" at the resolver.
	unknown, err := principal.New(principal.KindService, "nobody")
	if err != nil {
		t.Fatalf("ref: %v", err)
	}
	if _, err := resolve(unknown); err == nil {
		t.Fatal("an unknown principal resolved to a key")
	}
}
