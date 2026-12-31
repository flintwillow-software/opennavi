package hub

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/navi"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// The hub's TWO DIALLING PATHS BEHIND ONE PEER (ADR 0072, NAVI-753): a
// configured navi is reached over its gateway url, a relay-discovered navi is
// reached over the p2p portal binding by the multiaddress its assertion
// carried — and the second is the whole point of the p2p binding, because a
// discovered navi's assertion has no gateway url to dial. Everything here runs
// over REAL libp2p loopback connections and a REAL relay.

// startP2PPublishingNavi runs a navi that BOTH pushes its presence to the relay
// AND serves the unified portal stream over p2p, pinning the hub's principal so
// the hub's operator credential authenticates it. It is the discovered-and-
// drivable case: the shape NAVI-753 makes possible.
func startP2PPublishingNavi(t *testing.T, name, keyPath, relayAddr string, hubRef principal.Ref, hubPub ed25519.PublicKey, scopes ...string) *navi.Navi {
	t.Helper()
	key, err := navi.NewEd25519Key("hub-key", hubPub)
	if err != nil {
		t.Fatalf("hub key: %v", err)
	}
	who, err := navi.NewPrincipal(hubRef, key)
	if err != nil {
		t.Fatalf("hub principal: %v", err)
	}
	compiled, err := navi.NewPrincipals(who)
	if err != nil {
		t.Fatalf("principals: %v", err)
	}
	mock := llm.NewMockProvider([]llm.StreamEvent{
		{Type: llm.StreamEventContentDelta, Content: "ok"},
		{Type: llm.StreamEventStop},
	})
	n := navi.New(name,
		navi.WithProvider(mock), navi.WithWorkers(1), navi.WithPlanCloseCheck(false),
		navi.WithIdentity(keyPath),
		navi.WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		navi.WithPeerScopes(scopes...),
		navi.WithPeerRelays(relayAddr),
		navi.WithTrustSource(compiled),
		navi.WithPortal("127.0.0.1:0", navi.WithPortalPeer()),
	)
	if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
		t.Fatalf("%s model: %v", name, err)
	}
	role, err := navi.NewRole("hub", navi.TrustPolicy{Principals: []principal.Ref{hubRef}},
		navi.CapabilitySet{Allow: []navi.Grant{
			navi.When(navi.Connect()),
			navi.When(navi.Read(navi.TypeThought)),
			navi.When(navi.Read(navi.TypeNaviConfig)),
		}})
	if err != nil {
		t.Fatalf("role: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("roles: %v", err)
	}
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "t1", Prompt: "hi", Priority: 4, Status: thought.ThoughtPending,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n.Serving() && len(n.PeerHostAddrs()) > 0 {
			return n
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("navi %s never reported serving with a peer host", name)
	return nil
}

// TestDiscoveredNaviIsDrivableOverP2P is the NAVI-753 acceptance: a navi the
// hub learned about ONLY from a relay assertion — so it has multiaddresses and
// no gateway url — is dialed over the p2p portal binding, presents the hub's
// operator credential, and reports its REAL queue stats. Before this stage the
// same navi was recorded permanently unreachable ("no p2p portal binding").
func TestDiscoveredNaviIsDrivableOverP2P(t *testing.T) {
	clearHubEnv(t)
	dir := t.TempDir()

	relayAddr := startTestRelay(t)

	alphaPub, alphaPriv := keypair(t)
	alphaKey := writeKeyPEM(t, dir, "alpha", alphaPriv)
	hubKey := writeKeyPEM(t, dir, "hub", hubKeyFor(t))
	hubPub := mustLoadKey(t, hubKey).Public().(ed25519.PublicKey)
	hubRef := principal.MustParse("navi:hub")

	// alpha broadcasts to the relay AND serves its portal over p2p, pinning
	// the hub so the hub's default_credential authenticates it.
	startP2PPublishingNavi(t, "alpha", alphaKey, relayAddr, hubRef, hubPub, "team/alpha")

	trust, err := LoadTrustSource(writeTrustDoc(t, dir, map[string]ed25519.PublicKey{"navi:alpha": alphaPub}))
	if err != nil {
		t.Fatalf("LoadTrustSource: %v", err)
	}
	settings := hubSettings(hubKey, "navi:hub")
	d, err := NewDiscovery(
		[]Peer{{Name: "home-relay", URL: relayAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}}},
		trust, settings, nil)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	defer d.Close()

	// Wait for the relay to list alpha before the manager refresh, so the dial
	// under test is the discovered one and not an empty discovery.
	waitDiscovered(t, d, "alpha")

	m := NewPeerManager([]Peer{
		{Name: "home-relay", URL: relayAddr, Kind: KindRelay, Scopes: []string{"team/alpha"}},
	}, settings, "")
	m.SetDiscovery(d)

	// One refresh folds the answer in and dials the discovered navi over p2p.
	m.Refresh(context.Background())

	alpha, ok := m.Get("alpha")
	if !ok {
		t.Fatal("a verified discovered navi did not join the fleet")
	}
	if alpha.Via != "relay:home-relay" || alpha.Kind != KindNavi {
		t.Fatalf("discovered alpha = %+v, want kind navi via relay:home-relay", alpha)
	}
	if alpha.Status != StatusIdle && alpha.Status != StatusBusy {
		t.Fatalf("alpha status = %q (reason %q), want idle or busy: a discovered navi must be DRIVABLE over p2p", alpha.Status, alpha.Reason)
	}
	if alpha.Queue == nil {
		t.Fatal("queue stats missing: the p2p dial did not read alpha's surface")
	}
	if alpha.Stale {
		t.Error("a reachable discovered navi must not be marked stale")
	}
	if alpha.LastSeen.IsZero() {
		t.Error("LastSeen not set on a successful p2p dial")
	}
	if alpha.PeerID == "" || len(alpha.Addrs) == 0 {
		t.Errorf("dial facts missing from the row: peer_id %q, addrs %v", alpha.PeerID, alpha.Addrs)
	}
}

// TestDiscoveredNaviWithoutACredentialIsUnreachable pins the fail-closed
// default: a hub with no default_credential has no peer host and nothing to
// present, so a discovered navi is recorded unreachable with a reason that
// says so — it is not dialed anonymously.
func TestDiscoveredNaviWithoutACredentialIsUnreachable(t *testing.T) {
	clearHubEnv(t)
	m := NewPeerManager([]Peer{
		{Name: "home-relay", URL: "/ip4/127.0.0.1/tcp/7300/p2p/abc", Kind: KindRelay, Scopes: []string{"*"}},
	}, DefaultSettings(), "")
	m.mergeDiscovered([]RelayResult{{
		Relay: "home-relay",
		Found: []Discovered{{
			Name: "alpha", Ref: "navi:alpha", PeerID: "peerA",
			Endpoint: "/ip4/10.0.0.9/tcp/4001", Addrs: []string{"/ip4/10.0.0.9/tcp/4001"},
			Relay: "home-relay", Seen: time.Now(),
		}},
	}})
	// No discovery installed → no host → the p2p dial refuses.
	m.refreshDiscovered(context.Background())

	alpha, _ := m.Get("alpha")
	if alpha.Status != StatusUnreachable {
		t.Fatalf("alpha status = %q, want unreachable with no host to dial on", alpha.Status)
	}
	if alpha.Reason == "" {
		t.Fatal("an unreachable row must carry a reason rather than a bare status")
	}
}

// TestPeerDialPathIsChosenByShape pins the ONE seam the model uses: the
// endpoint's SHAPE (a leading slash = a multiaddress) picks the p2p binding,
// and an http url picks the gateway. It is derived, never flagged.
func TestPeerDialPathIsChosenByShape(t *testing.T) {
	if !isMultiaddr("/ip4/10.0.0.9/tcp/4001") || !isMultiaddr("/dns4/x/tcp/1/p2p/abc") {
		t.Error("a rooted address must be read as a multiaddress")
	}
	if isMultiaddr("http://10.0.0.9:8090") || isMultiaddr("https://navi.example") {
		t.Error("an http url must not be read as a multiaddress")
	}
}

// TestP2PAddrInfoPairsTheAssertionFacts pins the dial target the hub builds
// from an assertion: a bare transport address is paired with the assertion's
// own PeerID, an address that already names a peer supplies it, a malformed
// address is skipped, and a target with no peer at all is refused.
func TestP2PAddrInfoPairsTheAssertionFacts(t *testing.T) {
	hubID := naviPeerID(t, "hub", mustLoadKey(t, writeKeyPEM(t, t.TempDir(), "hub", hubKeyFor(t))))

	ai, err := p2pAddrInfo(hubID, []string{"/ip4/127.0.0.1/tcp/4001"}, "")
	if err != nil {
		t.Fatalf("pair a bare address with the assertion PeerID: %v", err)
	}
	if ai.ID.String() != hubID {
		t.Errorf("PeerID = %q, want the assertion's %q", ai.ID, hubID)
	}
	if len(ai.Addrs) != 1 {
		t.Errorf("Addrs = %v, want the one advertised address", ai.Addrs)
	}

	// An address that names a peer supplies it, and a malformed one is skipped.
	ai, err = p2pAddrInfo("", []string{"not-a-multiaddr", "/ip4/10.0.0.9/tcp/4001/p2p/" + hubID}, "")
	if err != nil {
		t.Fatalf("an address naming a peer must supply it: %v", err)
	}
	if ai.ID.String() != hubID || len(ai.Addrs) != 1 {
		t.Errorf("AddrInfo = %+v, want the peer named by the address and one usable addr", ai)
	}

	// Nothing names a peer → refused, rather than dialing an anonymous target.
	if _, err := p2pAddrInfo("", []string{"/ip4/10.0.0.9/tcp/4001"}, ""); err == nil {
		t.Fatal("a target with no PeerID must be refused")
	}
}

// TestP2PCredentialSignsTheAttachment pins the credential the p2p dial
// presents: the SAME reference HTTP uses, signed over the attachment's own
// canonical message (verb "attach" + timestamp, no frame digest — ADR 0073),
// so the navi's HTTP authenticator accepts it unchanged.
func TestP2PCredentialSignsTheAttachment(t *testing.T) {
	dir := t.TempDir()
	keyPath := writeKeyPEM(t, dir, "hub", hubKeyFor(t))

	present, err := p2pCredential(&Credential{Principal: "navi:hub", Key: keyPath, KeyID: "hub-1"})
	if err != nil {
		t.Fatalf("p2pCredential: %v", err)
	}
	now := time.Now()
	cred, err := present(now)
	if err != nil {
		t.Fatalf("present: %v", err)
	}
	if cred.Scheme != portal.SchemeEd25519 {
		t.Fatalf("scheme = %q, want ed25519", cred.Scheme)
	}
	if cred.SignedAt != now.Unix() {
		t.Errorf("SignedAt = %d, want the presented clock %d", cred.SignedAt, now.Unix())
	}
	key := mustLoadKey(t, keyPath)
	if !ed25519.Verify(key.Public().(ed25519.PublicKey), cred.Message, cred.Proof) {
		t.Fatal("the attachment credential does not verify against the hub's own key")
	}
	// A nil reference presents nothing (fail closed downstream).
	if fn, err := p2pCredential(nil); err != nil || fn != nil {
		t.Errorf("p2pCredential(nil) = %v, %v; want nothing presented", fn, err)
	}
}
