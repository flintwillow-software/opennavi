package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	libp2pcrypto "github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/flintwillow-software/opennavi/internal/relay"
)

// Multi-tier relays in the hub's model (NAVI-754; ADR 0075): a navi published
// to a DOWNSTREAM relay is discovered through an UPSTREAM relay that declares
// whose feed it accepts, and the hub verifies every forwarded assertion against
// its OWN pins — the relay gains no authority, the per-relay allow-list is
// never widened by discovery, and a withheld publisher is withheld one tier
// down. Real libp2p on loopback, no mocks.

// startTestRelayKeyed starts a principal-less relay with a KNOWN identity and a
// declared presence table, and returns its dialable multiaddress and its
// PeerID. The known identity is what lets two relays name each other before
// either exists (the `forward:` / `upstream:` pair of ADR 0075 D1).
func startTestRelayKeyed(t *testing.T, priv libp2pcrypto.PrivKey, cfg relay.PresenceConfig) (string, string) {
	t.Helper()
	r, err := relay.New([]libp2p.Option{
		libp2p.Identity(priv),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
	}, relay.WithPresence(cfg), relay.WithUpstreamInterval(150*time.Millisecond))
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	r.Start()
	t.Cleanup(r.Stop)
	addrs := r.Host().Addrs()
	if len(addrs) == 0 {
		t.Fatal("relay has no addresses")
	}
	return addrs[0].String() + "/p2p/" + r.Host().ID().String(), r.Host().ID().String()
}

// relayKey mints a libp2p identity for a relay in a test.
func relayKey(t *testing.T) libp2pcrypto.PrivKey {
	t.Helper()
	priv, _, err := libp2pcrypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// libp2pPeerIDOf is the PeerID an Ed25519 principal key derives — the fact a
// relay's tables name, computed without a running navi.
func libp2pPeerIDOf(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	key, err := libp2pcrypto.UnmarshalEd25519PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
}

// TestChainedRelayDiscoveryEndToEnd is the two-relay fixture: navis publish to
// a DOWNSTREAM relay B only; B pushes its held assertions up to A; the hub
// declares ONLY A and still sees them, with the tier boundary recorded.
func TestChainedRelayDiscoveryEndToEnd(t *testing.T) {
	clearHubEnv(t)
	dir := t.TempDir()

	// The keys, minted before the relays so each side can name the other.
	hubPriv := hubKeyFor(t)
	downKey := relayKey(t)
	downID := mustPeerID(t, downKey)
	upKey := relayKey(t)
	upID := mustPeerID(t, upKey)

	// The navis: alpha is pinned correctly, beta is forwarded but pinned to a
	// WRONG key, gamma is pinned nowhere.
	alphaPub, alphaPriv := keypair(t)
	betaPub, betaPriv := keypair(t)
	_, gammaPriv := keypair(t)

	// The upstream is built FIRST: it names the downstream in `forward:`, which
	// is a fact about the downstream's key and therefore known before the
	// downstream exists. The downstream then declares where to push, which is
	// the upstream's address — the two declarations are written by two
	// operators and neither is inferred from the other (ADR 0075 D1).
	hubPeerID := libp2pPeerIDOf(t, hubPriv)
	upCfg := relay.PresenceConfig{
		Declared: true,
		Allow:    []relay.PresenceAllow{{Peer: hubPeerID, Scopes: []string{"team/alpha"}}},
		Forward:  []string{downID.String()},
	}
	upAddr, upIDStr := startTestRelayKeyed(t, upKey, upCfg)
	if upIDStr != upID.String() {
		t.Fatalf("upstream relay id = %s, want %s", upIDStr, upID)
	}
	downCfg := relay.PresenceConfig{
		Declared: true,
		Allow:    []relay.PresenceAllow{{Peer: upID.String(), Scopes: []string{"team/alpha"}}},
		Upstream: []string{upAddr},
	}
	downAddr, downIDStr := startTestRelayKeyed(t, downKey, downCfg)
	if downIDStr != downID.String() {
		t.Fatalf("downstream relay id = %s, want %s", downIDStr, downID)
	}

	// The navis publish to B ONLY — the hub is never told about B.
	startPublishingNavi(t, "alpha", writeKeyPEM(t, dir, "alpha", alphaPriv), downAddr, "team/alpha")
	startPublishingNavi(t, "beta", writeKeyPEM(t, dir, "beta", betaPriv), downAddr, "team/alpha")
	startPublishingNavi(t, "gamma", writeKeyPEM(t, dir, "gamma", gammaPriv), downAddr, "team/alpha")

	relays := []Peer{{Name: "home-relay", URL: upAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}}}
	hubKey := writeKeyPEM(t, dir, "hub", hubPriv)
	settings := hubSettings(hubKey, "navi:hub")

	// CONTROL FIRST: with correct pins the hub sees all three THROUGH the
	// chain, which proves A really did hold B's feed — so the refusals below
	// are verification's doing, not a relay that listed nobody.
	control, err := LoadTrustSource(writeTrustDoc(t, t.TempDir(), map[string]ed25519.PublicKey{
		"navi:alpha": alphaPub,
		"navi:beta":  betaPub,
		"navi:gamma": gammaPriv.Public().(ed25519.PublicKey),
	}))
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	dc, err := NewDiscovery(relays, control, settings, nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer dc.Close()
	for _, name := range []string{"alpha", "beta", "gamma"} {
		waitDiscovered(t, dc, name)
	}

	// THE REAL RUN: beta pinned to the wrong key, gamma unpinned.
	wrongPub, _ := keypair(t)
	trust, err := LoadTrustSource(writeTrustDoc(t, dir, map[string]ed25519.PublicKey{
		"navi:alpha": alphaPub,
		"navi:beta":  wrongPub,
	}))
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	d, err := NewDiscovery(relays, trust, settings, nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer d.Close()

	f := waitDiscovered(t, d, "alpha")
	if f.Ref != "navi:alpha" {
		t.Errorf("Ref = %q, want navi:alpha", f.Ref)
	}
	if f.Relay != "home-relay" {
		t.Errorf("Relay = %q, want the relay that ANSWERED", f.Relay)
	}
	if f.Through != downID.String() {
		t.Errorf("Through = %q, want the forwarding relay %q", f.Through, downID)
	}
	if want := naviPeerID(t, "alpha", alphaPriv); f.PeerID != want {
		t.Errorf("PeerID = %q, want the pinned key's derivation %q", f.PeerID, want)
	}
	if len(f.Scopes) != 1 || f.Scopes[0] != "team/alpha" {
		t.Errorf("Scopes = %v, want [team/alpha]", f.Scopes)
	}
	if len(f.Addrs) == 0 {
		t.Error("Addrs missing: the assertion advertises the navi's addresses through the chain")
	}

	// The forwarded assertion carries no new authority: beta (wrong pin) and
	// gamma (unpinned) are refused even though A forwarded them.
	for _, name := range []string{"beta", "gamma"} {
		for _, res := range d.Discover(context.Background()) {
			for _, got := range res.Found {
				if got.Name == name {
					t.Fatalf("%s was listed through the chain, but its assertion does not verify against the hub's pins", name)
				}
			}
		}
	}

	// NO WIDENING BY DISCOVERY: the hub asks exactly the relays it declared,
	// whatever a relay's answer named as the origin of a record.
	results := d.Discover(context.Background())
	if len(results) != 1 {
		t.Fatalf("Discover returned %d relay results, want exactly the one declared relay", len(results))
	}
	if results[0].Relay != "home-relay" {
		t.Errorf("queried relay = %q, want home-relay", results[0].Relay)
	}
	for _, res := range results {
		if res.Relay != "home-relay" {
			t.Fatalf("the hub asked %q; DECLARED RELAYS ONLY (ADR 0075 D2)", res.Relay)
		}
	}
}

// TestChainedRelayRefusesAnUndeclaredForwarderAndAnUnallowedCaller: the two
// halves of the upstream's declared table are fail-closed on their own. A relay
// whose `presence.forward:` list does not name the pusher takes no forward, and
// a caller its `allow` does not name is listed to nobody — so a chained path
// cannot be opened by the downstream relay's say-so alone (ADR 0075 D1, D5).
func TestChainedRelayRefusesAnUndeclaredForwarderAndAnUnallowedCaller(t *testing.T) {
	clearHubEnv(t)
	dir := t.TempDir()

	hubPriv := hubKeyFor(t)
	hubPeerID := libp2pPeerIDOf(t, hubPriv)
	downKey := relayKey(t)

	// A's forward list names a DIFFERENT relay, so B's push is refused; and
	// A's allow list names the hub, so the hub may ask.
	otherKey := relayKey(t)
	upCfg := relay.PresenceConfig{
		Declared: true,
		Allow:    []relay.PresenceAllow{{Peer: hubPeerID, Scopes: []string{"team/alpha"}}},
		Forward:  []string{mustPeerID(t, otherKey).String()},
	}
	upAddr, _ := startTestRelayKeyed(t, relayKey(t), upCfg)

	downCfg := relay.PresenceConfig{
		Declared: true,
		Upstream: []string{upAddr},
	}
	downAddr, _ := startTestRelayKeyed(t, downKey, downCfg)

	alphaPub, alphaPriv := keypair(t)
	startPublishingNavi(t, "alpha", writeKeyPEM(t, dir, "alpha", alphaPriv), downAddr, "team/alpha")

	trust, err := LoadTrustSource(writeTrustDoc(t, dir, map[string]ed25519.PublicKey{"navi:alpha": alphaPub}))
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	hubKey := writeKeyPEM(t, dir, "hub", hubPriv)
	d, err := NewDiscovery(
		[]Peer{{Name: "home-relay", URL: upAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}}},
		trust, hubSettings(hubKey, "navi:hub"), nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer d.Close()

	// Give the upstream every chance to be wrong: several push beats.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, res := range d.Discover(context.Background()) {
			for _, got := range res.Found {
				if got.Name == "alpha" {
					t.Fatal("alpha was listed through a relay whose forward: list does not name the pusher")
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The caller half: a Discovery whose principal is NOT named by A's allow
	// table is listed to nobody, whatever the forward list says.
	otherHubPriv := hubKeyFor(t)
	otherKeyPath := writeKeyPEM(t, dir, "other-hub", otherHubPriv)
	other, err := NewDiscovery(
		[]Peer{{Name: "home-relay", URL: upAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}}},
		trust, hubSettings(otherKeyPath, "navi:other-hub"), nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer other.Close()
	for _, res := range other.Discover(context.Background()) {
		for _, got := range res.Found {
			if got.Name == "alpha" {
				t.Fatal("a caller the upstream's allow table does not name was listed an assertion")
			}
		}
	}
}

// TestChainedRelayDeclarationResolvesToACircuitAddress: a `via:` entry is
// dialed THROUGH its declared upstream (ADR 0075 D3) — the upstream's
// multiaddress plus a circuit hop plus the downstream relay's own `/p2p/<id>`
// — and the declaration is validated at load: an unknown, non-relay or cyclic
// `via:` is refused, and a `via:` on a navi entry is refused.
func TestChainedRelayDeclarationResolvesToACircuitAddress(t *testing.T) {
	upID := "12D3KooWJcX2oZ1vXHk4uJ4k5rM8dZ8Vw3n7QeKp6t9bYq2cR4aB"
	downID := "12D3KooWBz1oQ4mJd7vXt3rL8sP2nK5hG9wYc6uE4aT7bV1mN3dS"
	file := &PeersFile{Peers: []Peer{
		{Name: "home-relay", URL: "/ip4/203.0.113.7/udp/7300/quic-v1/p2p/" + upID, Kind: KindRelay},
		{Name: "team-relay", URL: "/ip4/198.51.100.9/udp/7300/quic-v1/p2p/" + downID, Kind: KindRelay, Via: "home-relay"},
	}}
	if err := file.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	got := file.RelayDialURL(file.Peers[1])
	want := "/ip4/203.0.113.7/udp/7300/quic-v1/p2p/" + upID + "/p2p-circuit/p2p/" + downID
	if got != want {
		t.Errorf("RelayDialURL = %q, want %q", got, want)
	}
	// A plain relay dials at its own url, unchanged.
	if got := file.RelayDialURL(file.Peers[0]); got != file.Peers[0].URL {
		t.Errorf("a plain relay dialled at %q, want its own url", got)
	}

	// A `via:` on a navi entry is refused: a navi is not hopped.
	bad := &PeersFile{Peers: []Peer{
		{Name: "alpha", URL: "http://alpha.example", Kind: KindNavi, Via: "home-relay"},
		{Name: "home-relay", URL: "/ip4/203.0.113.7/udp/7300/quic-v1/p2p/" + upID, Kind: KindRelay},
	}}
	if err := bad.Validate(); err == nil {
		t.Error("via on a navi entry was accepted")
	}
	// An unknown upstream is refused.
	unknown := &PeersFile{Peers: []Peer{
		{Name: "team-relay", URL: "/ip4/198.51.100.9/udp/7300/quic-v1/p2p/" + downID, Kind: KindRelay, Via: "nowhere"},
	}}
	if err := unknown.Validate(); err == nil {
		t.Error("via naming an undeclared peer was accepted")
	}
	// A navi as the upstream is refused.
	notRelay := &PeersFile{Peers: []Peer{
		{Name: "alpha", URL: "http://alpha.example", Kind: KindNavi},
		{Name: "team-relay", URL: "/ip4/198.51.100.9/udp/7300/quic-v1/p2p/" + downID, Kind: KindRelay, Via: "alpha"},
	}}
	if err := notRelay.Validate(); err == nil {
		t.Error("via naming a navi was accepted")
	}
	// A cycle is refused.
	cycle := &PeersFile{Peers: []Peer{
		{Name: "a", URL: "/ip4/203.0.113.7/udp/7300/quic-v1/p2p/" + upID, Kind: KindRelay, Via: "b"},
		{Name: "b", URL: "/ip4/198.51.100.9/udp/7300/quic-v1/p2p/" + downID, Kind: KindRelay, Via: "a"},
	}}
	if err := cycle.Validate(); err == nil {
		t.Error("a via cycle was accepted")
	}
}

// TestChainedRelayIsNotPortalDialed: a chained relay is reached by the QUERIER
// over the circuit hop, never portal-dialed — it serves the relay's own
// protocols. Its row carries the DECLARED upstream as provenance (Through), so
// an operator can see which tier a row crossed (ADR 0075 D3).
func TestChainedRelayIsNotPortalDialed(t *testing.T) {
	clearHubEnv(t)
	upID := "12D3KooWJcX2oZ1vXHk4uJ4k5rM8dZ8Vw3n7QeKp6t9bYq2cR4aB"
	downID := "12D3KooWBz1oQ4mJd7vXt3rL8sP2K5hG9wYc6uE4aT7bV1mN3dS"
	peers := []Peer{
		{Name: "home-relay", URL: "/ip4/203.0.113.7/udp/7300/quic-v1/p2p/" + upID, Kind: KindRelay},
		{Name: "team-relay", URL: "/ip4/198.51.100.9/udp/7300/quic-v1/p2p/" + downID, Kind: KindRelay, Via: "home-relay"},
	}
	m := NewPeerManager(peers, DefaultSettings(), t.TempDir())
	rows := m.PeerRows(nil)
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	if rows[1].Through != "home-relay" {
		t.Errorf("chained relay row Through = %q, want the declared upstream", rows[1].Through)
	}
	if rows[0].Through != "" {
		t.Errorf("a plain relay row carried Through = %q, want empty", rows[0].Through)
	}
	// The manager never portal-dials a relay: refreshing leaves both rows
	// unreachable-by-portal rather than dialing them.
	m.Refresh(context.Background())
	for _, r := range m.PeerRows(nil) {
		if strings.Contains(r.Status, "idle") {
			t.Errorf("relay row %q reported %q; a relay is not portal-dialed", r.Name, r.Status)
		}
	}
}

// mustPeerID is a relay key's PeerID, for naming it in another relay's table.
func mustPeerID(t *testing.T, priv libp2pcrypto.PrivKey) peer.ID {
	t.Helper()
	id, err := peer.IDFromPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
