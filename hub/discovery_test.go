package hub

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/internal/relay"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/navi"
	libp2p "github.com/libp2p/go-libp2p"
)

// The hub's relay discovery (NAVI-752; ADR 0042 decisions 1-3, 5, 9), over a
// real relay and real navis: a verified assertion joins the fleet marked
// `via: relay:<name>`, an assertion the hub does not pin (or pins to a
// different key) is never listed, and a missing trust store lists nothing
// while a hand-listed navi peer keeps working.

// keypair mints a fresh Ed25519 keypair.
func keypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

// writeKeyPEM writes an Ed25519 private key as the PKCS#8 PEM both the navi
// (navi.WithIdentity) and the hub's credential (gateway.LoadEd25519Key) read.
func writeKeyPEM(t *testing.T, dir, name string, priv ed25519.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name+".pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeTrustDoc writes a trust.yaml pinning each (ref, public key) pair.
func writeTrustDoc(t *testing.T, dir string, pins map[string]ed25519.PublicKey) string {
	t.Helper()
	doc := "principals:\n"
	for ref, pub := range pins {
		doc += "  - ref: " + ref + "\n    keys:\n      - id: k1\n        type: ed25519\n        public_key: " +
			base64.StdEncoding.EncodeToString(pub) + "\n"
	}
	path := filepath.Join(dir, "trust.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// startTestRelay starts a principal-less relay on loopback and returns its
// dialable multiaddress (naming its PeerID).
func startTestRelay(t *testing.T) string {
	t.Helper()
	r, err := relay.New([]libp2p.Option{
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
	})
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	r.Start()
	t.Cleanup(r.Stop)
	addrs := r.Host().Addrs()
	if len(addrs) == 0 {
		t.Fatal("relay has no addresses")
	}
	return addrs[0].String() + "/p2p/" + r.Host().ID().String()
}

// startPublishingNavi runs a navi that pushes its presence to the relay under
// its own key, and returns once it is serving.
func startPublishingNavi(t *testing.T, name, keyPath, relayAddr string, scopes ...string) {
	t.Helper()
	mock := llm.NewMockProvider([]llm.StreamEvent{
		{Type: llm.StreamEventContentDelta, Content: "ok"},
		{Type: llm.StreamEventStop},
	})
	// The navi's own trust source pins nobody, but must exist: the peer link
	// refuses to run without one (a sender's key must be pinnable).
	pins, err := navi.NewPrincipals()
	if err != nil {
		t.Fatal(err)
	}
	n := navi.New(name,
		navi.WithProvider(mock), navi.WithWorkers(1), navi.WithPlanCloseCheck(false),
		navi.WithIdentity(keyPath),
		navi.WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		navi.WithPeerScopes(scopes...),
		navi.WithPeerRelays(relayAddr),
		navi.WithTrustSource(pins),
	)
	if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
		t.Fatalf("%s model: %v", name, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n.Serving() {
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
				}
			})
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatalf("navi %s never reported serving", name)
}

// hubSettings builds settings whose default credential is the hub's own key,
// which is what gives the hub a libp2p host (and therefore a PeerID).
func hubSettings(keyPath, ref string) *Settings {
	s := DefaultSettings()
	s.DefaultCredential = &Credential{Principal: ref, Key: keyPath, KeyID: "hub-1"}
	return s
}

// waitDiscovered polls the hub's discovery until the wanted navi appears.
func waitDiscovered(t *testing.T, d *Discovery, want string) Discovered {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	var last []RelayResult
	for {
		last = d.Discover(context.Background())
		for _, res := range last {
			for _, f := range res.Found {
				if f.Name == want {
					return f
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("navi %s never verified (results: %+v)", want, last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestDiscoveryListsAVerifiedNavi: a navi that pushes its presence to the relay
// is discovered, verified against the hub's pinned trust store, and reported
// with the relay it came from.
func TestDiscoveryListsAVerifiedNavi(t *testing.T) {
	clearHubEnv(t)
	relayAddr := startTestRelay(t)
	dir := t.TempDir()

	alphaPub, alphaPriv := keypair(t)
	alphaKey := writeKeyPEM(t, dir, "alpha", alphaPriv)
	trustPath := writeTrustDoc(t, dir, map[string]ed25519.PublicKey{"navi:alpha": alphaPub})

	startPublishingNavi(t, "alpha", alphaKey, relayAddr, "team/alpha")

	hubKey := writeKeyPEM(t, dir, "hub", hubKeyFor(t))
	trust, err := LoadTrustSource(trustPath)
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	d, err := NewDiscovery(
		[]Peer{{Name: "home-relay", URL: relayAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}}},
		trust, hubSettings(hubKey, "navi:hub"), nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer d.Close()
	if !d.Enabled() {
		t.Fatal("discovery should be enabled with a relay, a trust store, and a credential")
	}
	if d.PeerID() == "" {
		t.Fatal("the hub should have a PeerID with a credential declared")
	}

	f := waitDiscovered(t, d, "alpha")
	if f.Ref != "navi:alpha" {
		t.Errorf("Ref = %q, want navi:alpha", f.Ref)
	}
	if f.Relay != "home-relay" {
		t.Errorf("Relay = %q, want the answering relay's name", f.Relay)
	}
	if f.PeerID == "" {
		t.Error("PeerID missing from a verified assertion")
	}
	if f.Endpoint == "" {
		t.Error("Endpoint missing: the assertion advertises the navi's addresses")
	}
	if len(f.Scopes) != 1 || f.Scopes[0] != "team/alpha" {
		t.Errorf("Scopes = %v, want [team/alpha]", f.Scopes)
	}
}

// TestDiscoveryRejectsUnpinnedAndWrongKey: an assertion the hub does not pin,
// and one it pins to a DIFFERENT key, are both refused — the relay's answer is
// TestDiscoveryRejectsUnpinnedAndWrongKey: an assertion the hub does not pin,
// and one it pins to a DIFFERENT key, are both refused — the relay's answer is
// a hint, and the key comes from the hub's own pins (ADR 0042 decision 2). The
// test first proves the relay DID list all three navis (a hub that pins them
// correctly sees them), so the refusal is verification's, not the relay's
// withholding.
func TestDiscoveryRejectsUnpinnedAndWrongKey(t *testing.T) {
	clearHubEnv(t)
	relayAddr := startTestRelay(t)
	dir := t.TempDir()

	alphaPub, alphaPriv := keypair(t)
	startPublishingNavi(t, "alpha", writeKeyPEM(t, dir, "alpha", alphaPriv), relayAddr, "team/alpha")

	betaPub, betaPriv := keypair(t)
	startPublishingNavi(t, "beta", writeKeyPEM(t, dir, "beta", betaPriv), relayAddr, "team/alpha")

	// gamma publishes and the hub will pin nothing for it at all.
	_, gammaPriv := keypair(t)
	startPublishingNavi(t, "gamma", writeKeyPEM(t, dir, "gamma", gammaPriv), relayAddr, "team/alpha")

	relays := []Peer{{Name: "home-relay", URL: relayAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}}}
	hubKey := writeKeyPEM(t, dir, "hub", hubKeyFor(t))
	settings := hubSettings(hubKey, "navi:hub")

	// Control: with correct pins, the relay's answer carries all three navis.
	good, err := LoadTrustSource(writeTrustDoc(t, dir, map[string]ed25519.PublicKey{
		"navi:alpha": alphaPub,
		"navi:beta":  betaPub,
	}))
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	_ = good
	controlDir := t.TempDir()
	control, err := LoadTrustSource(writeTrustDoc(t, controlDir, map[string]ed25519.PublicKey{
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

	// The real run: beta pinned to the WRONG key, gamma unpinned. Only alpha
	// verifies.
	wrongPub, _ := keypair(t)
	trust, err := LoadTrustSource(writeTrustDoc(t, dir, map[string]ed25519.PublicKey{
		"navi:alpha": alphaPub,
		"navi:beta":  wrongPub, // pinned, but not the signing key
	}))
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	d, err := NewDiscovery(relays, trust, settings, nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer d.Close()

	// alpha verifies; waiting for it means the relay has certainly answered.
	waitDiscovered(t, d, "alpha")

	for _, name := range []string{"beta", "gamma"} {
		for _, res := range d.Discover(context.Background()) {
			for _, f := range res.Found {
				if f.Name == name {
					t.Fatalf("%s was listed, but its assertion does not verify against the hub's pins", name)
				}
			}
		}
	}
}

// TestPeerManagerMarksDiscoveredNavis: a verified answer joins the fleet under
// `via: relay:<name>`, is not dialable yet (so it is unreachable with a reason
// TestDiscoveryWithoutTrustStoreListsNothing: no trust.yaml means no discovery
// results — the fail-closed default — while a hand-listed navi peer still
// works (a direct peers: entry needs no assertion at all).
func TestDiscoveryWithoutTrustStoreListsNothing(t *testing.T) {
	clearHubEnv(t)
	relayAddr := startTestRelay(t)
	dir := t.TempDir()

	_, alphaPriv := keypair(t)
	startPublishingNavi(t, "alpha", writeKeyPEM(t, dir, "alpha", alphaPriv), relayAddr, "team/alpha")

	trust, err := LoadTrustSource(filepath.Join(dir, "absent-trust.yaml"))
	if err != nil {
		t.Fatalf("a missing trust store must not be an error: %v", err)
	}
	if trust != nil {
		t.Fatal("a missing trust store should yield no trust source")
	}
	hubKey := writeKeyPEM(t, dir, "hub", hubKeyFor(t))
	d, err := NewDiscovery(
		[]Peer{{Name: "home-relay", URL: relayAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}}},
		trust, hubSettings(hubKey, "navi:hub"), nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer d.Close()
	if d.Enabled() {
		t.Fatal("discovery must be disabled with no trust store")
	}
	if got := d.Discover(context.Background()); len(got) != 0 {
		t.Fatalf("Discover with no trust store = %+v, want nothing", got)
	}

	// A hand-listed navi peer keeps working with discovery off.
	url, stop := startTestNavi(t, "keeper")
	defer stop()
	m := NewPeerManager([]Peer{{Name: "keeper", URL: url, Kind: KindNavi}}, DefaultSettings(), "")
	m.SetDiscovery(d)
	m.Refresh(context.Background())
	st, ok := m.Get("keeper")
	if !ok {
		t.Fatal("keeper not tracked")
	}
	if st.Status != StatusIdle && st.Status != StatusBusy {
		t.Fatalf("keeper status = %q, want idle or busy (a hand-listed peer still works)", st.Status)
	}
}

// that says so), and never overwrites a hand-listed peer of the same name.
func TestPeerManagerMarksDiscoveredNavis(t *testing.T) {
	clearHubEnv(t)
	m := NewPeerManager([]Peer{
		{Name: "keeper", URL: "http://10.0.0.51:8090", Kind: KindNavi},
		{Name: "home-relay", URL: "/ip4/127.0.0.1/tcp/7300/p2p/abc", Kind: KindRelay, Scopes: []string{"*"}},
	}, DefaultSettings(), "")

	m.mergeDiscovered([]RelayResult{{
		Relay: "home-relay",
		Found: []Discovered{
			{Name: "alpha", Ref: "navi:alpha", PeerID: "peerA", Endpoint: "/ip4/10.0.0.9/tcp/4001", Scopes: []string{"team/alpha"}, Relay: "home-relay", Seen: time.Now()},
			{Name: "keeper", Ref: "navi:keeper", Endpoint: "/ip4/10.0.0.10/tcp/4001", Relay: "home-relay", Seen: time.Now()},
		},
	}})

	alpha, ok := m.Get("alpha")
	if !ok {
		t.Fatal("a verified discovered navi did not join the fleet")
	}
	if alpha.Via != "relay:home-relay" {
		t.Errorf("Via = %q, want relay:home-relay", alpha.Via)
	}
	if alpha.Kind != KindNavi {
		t.Errorf("Kind = %q, want navi", alpha.Kind)
	}
	if alpha.Status != StatusUnreachable || alpha.Reason == "" {
		t.Errorf("discovered navi state = %+v, want unreachable with a reason (no p2p portal binding yet)", alpha)
	}
	if !alpha.Stale {
		t.Error("a discovered navi is not dialable yet, so its row is stale")
	}

	// The hand-listed keeper is untouched: the operator's declaration wins.
	keeper, _ := m.Get("keeper")
	if keeper.Via != "local" {
		t.Errorf("keeper Via = %q, want local (a hand-listed peer is not overwritten by discovery)", keeper.Via)
	}
	if keeper.Endpoint != "http://10.0.0.51:8090" {
		t.Errorf("keeper Endpoint = %q, want its configured url", keeper.Endpoint)
	}

	// The relay's own row was updated from its answer.
	relayRow, _ := m.Get("home-relay")
	if relayRow.Status != StatusIdle {
		t.Errorf("relay status = %q, want idle after it answered", relayRow.Status)
	}

	// Discovered navis sort after the configured list.
	rows := m.PeerRows(nil)
	if len(rows) != 3 {
		t.Fatalf("PeerRows returned %d rows, want 3", len(rows))
	}
	if rows[2].Name != "alpha" || rows[2].Via != "relay:home-relay" {
		t.Errorf("last row = %+v, want the discovered alpha", rows[2])
	}
}

// hubKeyFor mints a fresh key for a test's hub identity.
func hubKeyFor(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv := keypair(t)
	return priv
}
