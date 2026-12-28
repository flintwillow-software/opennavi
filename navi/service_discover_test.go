package navi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/rendezvous"
	"github.com/flintwillow-software/opennavi/tool"
	"github.com/flintwillow-software/opennavi/tool/registry"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// The discovery surface (NAVI-563 U4; ADR 0032 decision 8), driven end to end
// in one process exactly the way navi/servicereg_test.go drives the querier:
// real in-process relays holding records a provider registered, and a navi that
// pins some providers. The tool is called through its Handler — no agent loop.
//
// The properties under test are the security and honesty ones: the tool lists
// ONLY what survived the querier's pinned-key verification (an unpinned
// provider, a tampered record, a forged PeerID and an out-of-window record are
// not listed), it reports provenance, it never widens (no relay argument, no
// grant), and it always explains to a human how to add a service.

// discoverAnswer mirrors the tool's JSON result.
type discoverAnswer struct {
	Services []struct {
		Service    string `json:"service"`
		Provider   string `json:"provider"`
		PeerID     string `json:"peer_id"`
		Version    string `json:"version"`
		Operations []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"operations"`
		Addrs     []string  `json:"addrs"`
		Scopes    []string  `json:"scopes"`
		ExpiresAt time.Time `json:"expires_at"`
		Relay     string    `json:"relay"`
	} `json:"services"`
	DeclaredRelays []string `json:"declared_relays"`
	Truncated      bool     `json:"truncated"`
	Guidance       string   `json:"guidance"`
}

// discoverDeclaration is the service a provider publishes, with a service
// version and an operation descriptor version so the listing's version fields
// have something to report.
func discoverDeclaration(t *testing.T, name, svcVersion, opVersion string) service.Declaration {
	t.Helper()
	schema, err := tool.ParseSchema([]byte(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`))
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	return service.Declaration{
		Name:    name,
		Version: svcVersion,
		Operations: []service.Operation{{
			Name: "search",
			Def: tool.Def{
				Name:         name + "_search",
				Description:  "Search " + name + ".",
				InputSchema:  schema,
				OutputFormat: "text",
				Access:       tool.AccessReadOnly,
				Version:      opVersion,
			},
		}},
	}
}

// signRecord builds and signs a record for a declaration from an identity.
func signRecord(t *testing.T, id *Identity, decl service.Declaration, peerID string, scopes []string, ttl time.Duration, at time.Time) []byte {
	t.Helper()
	rec, err := rendezvous.NewServiceRecord(decl, id.Ref(), peerID,
		[]string{"/ip4/127.0.0.1/tcp/4001"}, scopes, ttl, at)
	if err != nil {
		t.Fatalf("build record: %v", err)
	}
	blob, err := rendezvous.SignServiceRecord(*rec, id.Ref(), id.priv)
	if err != nil {
		t.Fatalf("sign record: %v", err)
	}
	return blob
}

// registerBlob pushes a signed blob to a relay from the given host. The relay
// keys a registration by the CONNECTING peer, which is irrelevant to
// verification (the record's own PeerID must derive from the pinned key).
func registerBlob(t *testing.T, h host.Host, relayAddr, name string, scopes []string, ttl time.Duration, blob []byte) {
	t.Helper()
	ai, err := peerAddrInfo(relayAddr)
	if err != nil {
		t.Fatalf("relay addrinfo: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Connect(ctx, *ai); err != nil {
		t.Fatalf("connect relay: %v", err)
	}
	s, err := h.NewStream(ctx, ai.ID, rendezvous.ProtocolID)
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

// dialOnlyHost is a libp2p host that only dials: a relay holds one record per
// connecting peer, so a test that needs several records at one relay mints
// cheap registrants this way, all signed by the key under test.
func dialOnlyHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
	)
	if err != nil {
		t.Fatalf("dial-only host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// pinIdentities pins exactly the given identities' keys — the tool's trust
// store, and the only source of keys.
func pinIdentities(t *testing.T, ids ...*Identity) TrustSource {
	t.Helper()
	ps := make([]*Principal, 0, len(ids))
	for _, id := range ids {
		key, err := NewEd25519Key(id.Ref().Name()+"-key", id.PublicKey())
		if err != nil {
			t.Fatalf("pin: %v", err)
		}
		p, err := NewPrincipal(id.Ref(), key)
		if err != nil {
			t.Fatalf("principal: %v", err)
		}
		ps = append(ps, p)
	}
	return mustPrincipals(t, ps...)
}

// discoverTool builds the navi's discovery tool.
func discoverTool(t *testing.T, n *Navi) tool.Tool {
	t.Helper()
	tl, err := n.serviceDiscoverTool()
	if err != nil {
		t.Fatalf("build service_discover: %v", err)
	}
	return tl
}

// callDiscover runs the tool through its Handler and decodes the answer.
func callDiscover(t *testing.T, n *Navi, args map[string]any) discoverAnswer {
	t.Helper()
	out, err := discoverTool(t, n).Handler(context.Background(), args)
	if err != nil {
		t.Fatalf("service_discover: %v", err)
	}
	var ans discoverAnswer
	if err := json.Unmarshal([]byte(out), &ans); err != nil {
		t.Fatalf("decode answer %q: %v", out, err)
	}
	return ans
}

// servingQuerier starts a navi that declares relays and pins providers, with
// its peer host up (the querier needs it).
func servingQuerier(t *testing.T, name string, relays []string, trust TrustSource) *Navi {
	t.Helper()
	n := querierNavi(t, name, relays, trust)
	cancel, done := startServing(t, n)
	waitPeerHost(t, n)
	t.Cleanup(func() { stopServing(t, cancel, done) })
	return n
}

// TestServiceDiscoverListsVerifiedRecords: a pinned provider's record is listed
// with every field the design names, and the answer carries the declared relay
// that answered (provenance) and the guidance.
func TestServiceDiscoverListsVerifiedRecords(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	blob := signRecord(t, provider.id, discoverDeclaration(t, "demo", "1.2.3", "0.4.0"), provider.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now())
	registerBlob(t, provider.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour, blob)

	n := servingQuerier(t, "querier", []string{relayAddr}, pinIdentities(t, provider.id))
	ans := callDiscover(t, n, map[string]any{"scope": "team/alpha", "name": "demo"})

	if len(ans.Services) != 1 {
		t.Fatalf("listed %d services, want 1: %+v", len(ans.Services), ans.Services)
	}
	got := ans.Services[0]
	if got.Service != "demo" {
		t.Fatalf("service = %q, want demo", got.Service)
	}
	if got.Provider != provider.id.Ref().String() {
		t.Fatalf("provider = %q, want %s", got.Provider, provider.id.Ref())
	}
	if got.PeerID != provider.id.PeerID() {
		t.Fatalf("peer_id = %q, want %s", got.PeerID, provider.id.PeerID())
	}
	if got.Version != "1.2.3" {
		t.Fatalf("version = %q, want 1.2.3", got.Version)
	}
	if len(got.Operations) != 1 || got.Operations[0].Name != "search" || got.Operations[0].Version != "0.4.0" {
		t.Fatalf("operations = %+v, want one search@0.4.0", got.Operations)
	}
	if len(got.Addrs) == 0 {
		t.Fatal("the listing lost the provider's addresses")
	}
	if len(got.Scopes) != 1 || got.Scopes[0] != "team/alpha" {
		t.Fatalf("scopes = %v, want [team/alpha]", got.Scopes)
	}
	if got.ExpiresAt.IsZero() {
		t.Fatal("the listing lost the lease's expiry")
	}
	// Provenance: the DECLARED relay that answered, not a relay the record named.
	if got.Relay != relayAddr {
		t.Fatalf("relay = %q, want the declared relay %q", got.Relay, relayAddr)
	}
	if len(ans.DeclaredRelays) != 1 || ans.DeclaredRelays[0] != relayAddr {
		t.Fatalf("declared_relays = %v, want [%s]", ans.DeclaredRelays, relayAddr)
	}
	if ans.Truncated {
		t.Fatal("a one-record listing reported truncation")
	}
	if strings.TrimSpace(ans.Guidance) == "" {
		t.Fatal("the answer carries no guidance")
	}
}

// TestServiceDiscoverOmitsUnpinnedProvider: a record from a provider the navi
// does not pin is dropped by the querier and never listed — and the answer
// still explains how a human would add a service.
func TestServiceDiscoverOmitsUnpinnedProvider(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	honest := newTestProvider(t, "honest")
	stranger := newTestProvider(t, "stranger")

	registerBlob(t, honest.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour,
		signRecord(t, honest.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), honest.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now()))
	registerBlob(t, stranger.h, relayAddr, "stranger-svc", []string{"team/alpha"}, time.Hour,
		signRecord(t, stranger.id, discoverDeclaration(t, "stranger-svc", "1.0.0", "0.1.0"), stranger.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now()))

	n := servingQuerier(t, "querier", []string{relayAddr}, pinIdentities(t, honest.id))
	ans := callDiscover(t, n, map[string]any{})

	if len(ans.Services) != 1 || ans.Services[0].Service != "demo" {
		t.Fatalf("listed %+v, want only the pinned provider's demo", ans.Services)
	}
	if strings.TrimSpace(ans.Guidance) == "" {
		t.Fatal("the answer must still explain how to add a service")
	}
}

// TestServiceDiscoverOmitsTamperedRecord: a record altered after signing does
// not verify against the pinned key and is not listed, while the honest record
// from the same provider still is.
func TestServiceDiscoverOmitsTamperedRecord(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	blob := signRecord(t, provider.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), provider.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now())
	registerBlob(t, provider.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour, blob)

	// The signature covers the canonical encoding, so flipping a byte inside
	// the signed body must not verify. The tampered copy is registered from a
	// different connecting peer, so the honest one is still held too.
	tampered := append([]byte(nil), blob...)
	for i := range tampered {
		if tampered[i] == 'd' { // "demo" -> "Demo", inside the signed record
			tampered[i] = 'D'
			break
		}
	}
	registerBlob(t, dialOnlyHost(t), relayAddr, "tampered", []string{"team/alpha"}, time.Hour, tampered)

	n := servingQuerier(t, "querier", []string{relayAddr}, pinIdentities(t, provider.id))
	ans := callDiscover(t, n, map[string]any{"scope": "team/alpha", "name": ""})

	if len(ans.Services) != 1 || ans.Services[0].Service != "demo" {
		t.Fatalf("listed %+v, want only the untampered record", ans.Services)
	}
}

// TestServiceDiscoverOmitsForgedPeerID: a record signed by the pinned key but
// claiming a PeerID that key does not derive is not listed.
func TestServiceDiscoverOmitsForgedPeerID(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")
	other := peerIdentity(t, "other")

	// Signed by the provider's key, but the claimed PeerID belongs to another
	// identity: the carried identity proves nothing by being present.
	blob := signRecord(t, provider.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), other.PeerID(), []string{"team/alpha"}, time.Hour, time.Now())
	registerBlob(t, provider.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour, blob)

	n := servingQuerier(t, "querier", []string{relayAddr}, pinIdentities(t, provider.id))
	ans := callDiscover(t, n, map[string]any{})

	if len(ans.Services) != 0 {
		t.Fatalf("a forged PeerID was listed: %+v", ans.Services)
	}
}

// TestServiceDiscoverOmitsOutOfWindowRecord: a record published beyond the
// two-minute clock agreement is outside its validity window and is not listed.
func TestServiceDiscoverOmitsOutOfWindowRecord(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	future := time.Now().Add(10 * time.Minute)
	blob := signRecord(t, provider.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), provider.id.PeerID(), []string{"team/alpha"}, time.Hour, future)
	registerBlob(t, provider.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour, blob)

	n := servingQuerier(t, "querier", []string{relayAddr}, pinIdentities(t, provider.id))
	ans := callDiscover(t, n, map[string]any{})

	if len(ans.Services) != 0 {
		t.Fatalf("a record outside its validity window was listed: %+v", ans.Services)
	}
}

// TestServiceDiscoverFiltersByScopeAndName: scope+name narrows the listing; an
// empty pair lists everything the declared relays hold; a pair that matches
// nothing is a legitimate empty answer with guidance, not an error.
func TestServiceDiscoverFiltersByScopeAndName(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	alpha := newTestProvider(t, "alpha-provider")
	beta := newTestProvider(t, "beta-provider")

	registerBlob(t, alpha.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour,
		signRecord(t, alpha.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), alpha.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now()))
	registerBlob(t, beta.h, relayAddr, "demo", []string{"team/beta"}, time.Hour,
		signRecord(t, beta.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), beta.id.PeerID(), []string{"team/beta"}, time.Hour, time.Now()))

	n := servingQuerier(t, "querier", []string{relayAddr}, pinIdentities(t, alpha.id, beta.id))

	// Empty scope+name: everything the declared relays hold.
	all := callDiscover(t, n, map[string]any{})
	if len(all.Services) != 2 {
		t.Fatalf("empty query listed %d services, want 2: %+v", len(all.Services), all.Services)
	}

	// scope+name selects exactly one.
	one := callDiscover(t, n, map[string]any{"scope": "team/alpha", "name": "demo"})
	if len(one.Services) != 1 || one.Services[0].Provider != alpha.id.Ref().String() {
		t.Fatalf("scope+name did not narrow to alpha: %+v", one.Services)
	}

	// A scope that matches nothing: an empty listing, not an error.
	none := callDiscover(t, n, map[string]any{"scope": "team/gamma", "name": ""})
	if len(none.Services) != 0 {
		t.Fatalf("a scope with nothing listed %d services", len(none.Services))
	}
	if strings.TrimSpace(none.Guidance) == "" {
		t.Fatal("an empty listing must still carry the guidance")
	}

	// A name that matches nothing, within a scope that exists.
	missing := callDiscover(t, n, map[string]any{"scope": "team/beta", "name": "nope"})
	if len(missing.Services) != 0 {
		t.Fatalf("an unmatched name listed %d services", len(missing.Services))
	}
}

// TestServiceDiscoverSkipsAnUnreachableDeclaredRelay: one declared relay being
// down does not blind the navi to the other, and the unreachable relay appears
// in no record's provenance.
func TestServiceDiscoverSkipsAnUnreachableDeclaredRelay(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	registerBlob(t, provider.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour,
		signRecord(t, provider.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), provider.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now()))

	dead := "/ip4/127.0.0.1/tcp/1/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb"
	n := servingQuerier(t, "querier", []string{dead, relayAddr}, pinIdentities(t, provider.id))
	ans := callDiscover(t, n, map[string]any{})

	if len(ans.Services) != 1 {
		t.Fatalf("a live relay's answer was lost: %d services", len(ans.Services))
	}
	for _, s := range ans.Services {
		if s.Relay == dead {
			t.Fatalf("a record claims provenance from the unreachable relay %q", dead)
		}
	}
	if len(ans.DeclaredRelays) != 2 {
		t.Fatalf("the answer lost the ask set: %v", ans.DeclaredRelays)
	}
}

// TestServiceDiscoverDedupesAcrossDeclaredRelays: the same record held by two
// declared relays is listed once, with the first answering relay as provenance.
func TestServiceDiscoverDedupesAcrossDeclaredRelays(t *testing.T) {
	clearProviderEnv(t)
	firstRelay := startRelay(t)
	secondRelay := startRelay(t)
	provider := newTestProvider(t, "provider")

	blob := signRecord(t, provider.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), provider.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now())
	registerBlob(t, provider.h, firstRelay, "demo", []string{"team/alpha"}, time.Hour, blob)
	registerBlob(t, provider.h, secondRelay, "demo", []string{"team/alpha"}, time.Hour, blob)

	n := servingQuerier(t, "querier", []string{firstRelay, secondRelay}, pinIdentities(t, provider.id))
	ans := callDiscover(t, n, map[string]any{})

	if len(ans.Services) != 1 {
		t.Fatalf("the same record from two relays was listed %d times", len(ans.Services))
	}
	if ans.Services[0].Relay != firstRelay {
		t.Fatalf("relay = %q, want the first declared relay %q", ans.Services[0].Relay, firstRelay)
	}
}

// TestServiceDiscoverCapsTheListing: more verified records than the limit are
// capped and the answer says so.
func TestServiceDiscoverCapsTheListing(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := peerIdentity(t, "bound-provider")

	// One relay holds one record per CONNECTING peer, so each record needs its
	// own cheap dial-only registrant; all are signed by the one pinned key.
	for i := 0; i < DefaultServiceDiscoverLimit+1; i++ {
		name := fmt.Sprintf("svc-%02d", i)
		blob := signRecord(t, provider, discoverDeclaration(t, name, "1.0.0", "0.1.0"), provider.PeerID(), []string{"team/alpha"}, time.Hour, time.Now())
		registerBlob(t, dialOnlyHost(t), relayAddr, name, []string{"team/alpha"}, time.Hour, blob)
	}

	n := servingQuerier(t, "querier", []string{relayAddr}, pinIdentities(t, provider))
	ans := callDiscover(t, n, map[string]any{"scope": "team/alpha"})

	if len(ans.Services) != DefaultServiceDiscoverLimit {
		t.Fatalf("listed %d services, want the %d cap", len(ans.Services), DefaultServiceDiscoverLimit)
	}
	if !ans.Truncated {
		t.Fatal("a capped listing did not report truncation")
	}
}

// TestServiceDiscoverListsNothingWithAnEmptyTrustStore: the non-vacuity check
// for the tool adding no trust of its own — a navi that pins nobody lists
// nothing even though the relay holds a record.
func TestServiceDiscoverListsNothingWithAnEmptyTrustStore(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)
	provider := newTestProvider(t, "provider")

	registerBlob(t, provider.h, relayAddr, "demo", []string{"team/alpha"}, time.Hour,
		signRecord(t, provider.id, discoverDeclaration(t, "demo", "1.0.0", "0.1.0"), provider.id.PeerID(), []string{"team/alpha"}, time.Hour, time.Now()))

	// A trust source with no principals: the querier has somewhere to look and
	// finds no pin, so the record is dropped rather than listed.
	n := servingQuerier(t, "querier", []string{relayAddr}, mustPrincipals(t))
	ans := callDiscover(t, n, map[string]any{})

	if len(ans.Services) != 0 {
		t.Fatalf("an empty trust store listed %+v", ans.Services)
	}
	if strings.TrimSpace(ans.Guidance) == "" {
		t.Fatal("the guidance must accompany even an empty listing")
	}
}

// TestServiceDiscoverSchemaNeverWidens: the tool's arguments are exactly scope
// and name — no relay, add, grant or trust argument — so a listing can never
// point the navi at a relay its configuration did not declare, and no argument
// can widen the navi's surface.
func TestServiceDiscoverSchemaNeverWidens(t *testing.T) {
	n := New("schema", WithWorkers(1))
	tl := discoverTool(t, n)

	if tl.Def.Name != "service_discover" {
		t.Fatalf("name = %q", tl.Def.Name)
	}
	if tl.Def.Access != tool.AccessReadOnly {
		t.Fatalf("access = %v, want read-only", tl.Def.Access)
	}
	if tl.Def.SourceInfo.Origin != tool.OriginBuiltin {
		t.Fatalf("origin = %v, want builtin", tl.Def.SourceInfo.Origin)
	}

	var doc struct {
		Properties           map[string]json.RawMessage `json:"properties"`
		AdditionalProperties *bool                      `json:"additionalProperties"`
	}
	if err := json.Unmarshal(tl.Def.InputSchema.Raw(), &doc); err != nil {
		t.Fatalf("schema is not a JSON object: %v", err)
	}
	if len(doc.Properties) != 2 {
		t.Fatalf("schema declares %d properties, want exactly scope and name: %v", len(doc.Properties), doc.Properties)
	}
	for _, want := range []string{"scope", "name"} {
		if _, ok := doc.Properties[want]; !ok {
			t.Fatalf("schema is missing %q", want)
		}
	}
	if doc.AdditionalProperties == nil || *doc.AdditionalProperties {
		t.Fatal("schema must refuse additional properties")
	}
	for _, forbidden := range []string{"relay", "add", "grant", "trust", "pin", "connect"} {
		if _, ok := doc.Properties[forbidden]; ok {
			t.Fatalf("schema carries a %q argument — the tool must not widen", forbidden)
		}
	}
}

// TestServiceDiscoverRegistersOnlyWithDeclaredRelays: the tool is built in only
// when there is a set to discover — a navi that declares no rendezvous relay
// has no discovery surface, and a navi that declares one gains it.
func TestServiceDiscoverRegistersOnlyWithDeclaredRelays(t *testing.T) {
	clearProviderEnv(t)

	bare := New("no-relays", WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1))
	if err := bare.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if _, ok := bare.registry.Get("service_discover"); ok {
		t.Fatal("service_discover must not be registered when no relay is declared")
	}

	withRelays := New("relays",
		WithProvider(llm.NewMockProvider(streamEvents("ok"))), WithWorkers(1),
		WithPlanCloseCheck(false),
		WithPeerRelays("/ip4/127.0.0.1/tcp/4001/p2p/12D3KooWAU9KQRzXJgYPdejcetSQmXxsyKkD3TnmMxY4Vv4ykXWb"),
	)
	if err := withRelays.assemble(); err != nil {
		t.Fatalf("assemble: %v", err)
	}
	def, ok := withRelays.registry.Get("service_discover")
	if !ok {
		t.Fatal("service_discover was not registered for a navi that declares a relay")
	}
	if def.Name != "service_discover" || def.Access != registry.AccessReadOnly {
		t.Fatalf("descriptor = %+v, want a read-only service_discover", def)
	}
	if def.SourceInfo.Origin != registry.OriginBuiltin {
		t.Fatalf("origin = %v, want builtin", def.SourceInfo.Origin)
	}
}
