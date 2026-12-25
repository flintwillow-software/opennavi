package navi

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/internal/relay"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/multiformats/go-multiaddr"
)

// NAVI-412 end to end, in one process: the relay (internal/relay) plus two
// navis over real libp2p loopback connections. The properties that matter:
// presence is a verified pull answer, a direct send lands as a thought
// attributed to the peer principal, an offline peer's mail is delivered when
// it returns (at-least-once, acked, per-sender ordered), and a sender the
// receiver did not declare is refused.

// peerTestNavi is one side of the e2e pair.
type peerTestNavi struct {
	n    *Navi
	id   *Identity
	ref  principal.Ref
	addr string // the relay dial address
}

// buildPeerNaviAt assembles a navi for the peer test: the navi runs OWN's
// key (written to keyPath in the PEM format LoadIdentity reads, so serve's
// reload gets the same PeerID the trust pins name), and pins OTHER's key.
// It must be called AFTER the relay is running (the relay's dialable address
// names its PeerID). This is what keeps the pinned trust facts, the host's
// PeerID, and the signature key one and the same object.
func buildPeerNaviAt(t *testing.T, name, keyPath string, own *Identity, other *Identity, relayAddr string) *peerTestNavi {
	t.Helper()
	if err := writeIdentityPEM(keyPath, own); err != nil {
		t.Fatalf("%s key file: %v", name, err)
	}
	id, err := LoadIdentity(name, keyPath)
	if err != nil {
		t.Fatalf("%s identity: %v", name, err)
	}
	otherKey, err := NewEd25519Key(other.Ref().Name()+"-key", other.PublicKey())
	if err != nil {
		t.Fatalf("%s trust pin: %v", name, err)
	}
	otherResolved, err := NewPrincipal(other.Ref(), otherKey)
	if err != nil {
		t.Fatalf("%s trust principal: %v", name, err)
	}
	principals, err := NewPrincipals(otherResolved)
	if err != nil {
		t.Fatalf("%s trust store: %v", name, err)
	}

	peerDecl, err := NewPeer(other.Ref())
	if err != nil {
		t.Fatalf("%s roster: %v", name, err)
	}
	mock := llm.NewMockProvider(streamEvents("ok"))
	// NOT testNavi: the navi's NAME must be the identity's name — serve
	// re-loads the identity under n.name, so a mismatched name would make
	// the assertion claim the wrong principal.
	n := New(name,
		WithProvider(mock), WithWorkers(1), WithPlanCloseCheck(false),
		WithIdentity(keyPath),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithPeers(peerDecl),
		WithPeerScopes("team/alpha"),
		WithPeerRelays(relayAddr),
		WithTrustSource(principals),
	)
	if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
		t.Fatalf("%s model: %v", name, err)
	}
	return &peerTestNavi{n: n, id: id, ref: id.Ref(), addr: relayAddr}
}

// startRelay builds and starts the test relay, returning its dialable
// multiaddr (naming its PeerID).
func startRelay(t *testing.T) string {
	t.Helper()
	r, err := relay.New([]libp2p.Option{
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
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

// waitPresence polls the link until the wanted peer appears in a scope's
// verified presence answer.
func waitPresence(t *testing.T, l *peerLink, scope string, want principal.Ref) *PresenceAssertion {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		peers, err := l.PresencePeers(context.Background(), scope)
		if err == nil {
			for _, a := range peers {
				if a.Ref == want.String() {
					return a
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("presence: %s never appeared in %s (verified peers: %d, last err %v)", want, scope, len(peers), err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitThought polls the queue until a thought with the wanted id exists.
func waitThought(t *testing.T, n *Navi, id string) *thought.Thought {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if got, err := n.Thoughts.GetThought(id); err == nil {
			return got
		}
		if time.Now().After(deadline) {
			var ids []string
			for _, got := range n.Thoughts.GetThoughts() {
				ids = append(ids, got.ID)
			}
			t.Fatalf("thought %s never appeared (queue: %v)", id, ids)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// peerIdentity is a standalone identity for envelope crafting.
func peerIdentity(t *testing.T, name string) *Identity {
	t.Helper()
	id, err := LoadOrGenerateIdentity(name, filepath.Join(t.TempDir(), name+".pem"))
	if err != nil {
		t.Fatalf("%s identity: %v", name, err)
	}
	return id
}

// TestPeerPresencePullIsVerified: both navis register presence with the
// relay; a pull query answers with the other's assertion, verified against
// the pinned key.
func TestPeerPresencePullIsVerified(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, beta, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	la := waitLink(t, alpha.n)
	lb := waitLink(t, beta.n)
	_ = la
	_ = lb

	a := waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)
	if a.PeerID == "" || len(a.XKey) != 32 {
		t.Fatalf("beta's assertion is incomplete: %+v", a)
	}
	b := waitPresence(t, beta.n.peerLink, "team/alpha", alpha.ref)
	if b.PeerID == "" || len(b.XKey) != 32 {
		t.Fatalf("alpha's assertion is incomplete: %+v", b)
	}
}

// TestPeerDirectDeliveryBecomesAThought: a direct send lands on the
// recipient's queue as a thought attributed to the sender's principal, with
// the envelope id in the deterministic thought id, and the send is acked in
// line.
func TestPeerDirectDeliveryBecomesAThought(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, beta, _, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	waitLink(t, alpha.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)
	waitLink(t, beta.n)
	waitPresence(t, beta.n.peerLink, "team/alpha", alpha.ref)

	envID, err := alpha.n.peerLink.Send(context.Background(), beta.ref, "hello beta", "")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	got := waitThought(t, beta.n, "peer-alpha-"+envID)
	if got.Origin != alpha.ref {
		t.Errorf("thought Origin = %s, want %s (a peer message is attributed to the peer principal)", got.Origin, alpha.ref)
	}
	if got.OriginInfo.Channel != "peer" || got.OriginInfo.Transport != "libp2p" {
		t.Errorf("thought OriginInfo = %+v, want the peer binding", got.OriginInfo)
	}
	if got.Prompt != "hello beta" {
		t.Errorf("thought prompt = %q, want the message body", got.Prompt)
	}
	if got.Metadata["envelope"] != envID {
		t.Errorf("thought metadata envelope = %q, want %q", got.Metadata["envelope"], envID)
	}
}

// TestPeerStoreAndForward: mail for an OFFLINE peer is held at the relay and
// delivered when the peer returns; the ack cycle clears the sender's outbox.
func TestPeerStoreAndForward(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")

	betaKeyPath := filepath.Join(t.TempDir(), "beta.pem")
	alpha := buildPeerNaviAt(t, "alpha", filepath.Join(t.TempDir(), "alpha.pem"), alphaID, betaID, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)

	// Beta comes up long enough to publish presence (so alpha learns its
	// PeerID and agreement key), then goes offline.
	beta := buildPeerNaviAt(t, "beta", betaKeyPath, betaID, alphaID, relayAddr)
	cancelB, doneB := startServing(t, beta.n)
	waitLink(t, beta.n)
	waitPresence(t, beta.n.peerLink, "team/alpha", alpha.ref)
	stopServing(t, cancelB, doneB)
	waitLink(t, alpha.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref) // alpha knows beta

	// Alpha sends while beta is offline: direct fails, the relay's mailbox
	// holds the mail, and the outbox keeps the copy until the ack.
	m1, err := alpha.n.peerLink.Send(context.Background(), beta.ref, "first", "")
	if err != nil {
		t.Fatalf("Send m1: %v", err)
	}
	m2, err := alpha.n.peerLink.Send(context.Background(), beta.ref, "second", "")
	if err != nil {
		t.Fatalf("Send m2: %v", err)
	}
	alpha.n.peerLink.mu.Lock()
	pending := len(alpha.n.peerLink.outbox)
	alpha.n.peerLink.mu.Unlock()
	if pending != 2 {
		t.Fatalf("outbox holds %d messages, want 2 (delivered mail clears only on ack)", pending)
	}

	// Beta returns — same key path, same PeerID the mail is addressed to —
	// and its mailbox fetch delivers both, in per-sender order. The fetch is
	// driven manually (the background cadence is 30s; the test pulls now).
	beta2 := buildPeerNaviAt(t, "beta", betaKeyPath, betaID, alphaID, relayAddr)
	cancelB2, doneB2 := startServing(t, beta2.n)
	defer stopServing(t, cancelB2, doneB2)

	ctx := context.Background()
	waitLink(t, beta2.n)
	beta2.n.peerLink.fetchMailbox(ctx, relayAddr)
	waitThought(t, beta2.n, "peer-alpha-"+m1)
	t2 := waitThought(t, beta2.n, "peer-alpha-"+m2)
	if t2.Prompt != "second" {
		t.Errorf("m2's prompt = %q, want its own body", t2.Prompt)
	}

	// The ack cycle: beta acks to the relay, alpha fetches the ack envelope,
	// and its outbox clears.
	beta2.n.peerLink.fetchMailbox(ctx, relayAddr) // idempotent: nothing left
	alpha.n.peerLink.fetchMailbox(ctx, relayAddr) // alpha pulls beta's ack envelopes
	alpha.n.peerLink.fetchMailbox(ctx, relayAddr) // and any straggler
	alpha.n.peerLink.mu.Lock()
	pending = len(alpha.n.peerLink.outbox)
	alpha.n.peerLink.mu.Unlock()
	if pending != 0 {
		t.Fatalf("outbox still holds %d messages after the ack cycle, want 0", pending)
	}
}

// TestPeerAcceptOrdersAndRefuses (white-box): per-sender sequencing buffers
// a gap and delivers in order; a sender outside the roster is refused even
// with a well-formed, correctly signed envelope.
func TestPeerAcceptOrdersAndRefuses(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alpha, beta, alphaID, _ := buildPair(t, relayAddr)
	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)
	gammaID := peerIdentity(t, "gamma")
	waitLink(t, alpha.n)
	waitPresence(t, alpha.n.peerLink, "team/alpha", beta.ref)

	// Two envelopes from alpha: seq 2 first, then seq 1.
	env1, err := NewPeerEnvelope(alpha.ref, beta.ref, "", 1, []byte("one"), time.Now())
	if err != nil {
		t.Fatalf("env1: %v", err)
	}
	env2, err := NewPeerEnvelope(alpha.ref, beta.ref, "", 2, []byte("two"), time.Now())
	if err != nil {
		t.Fatalf("env2: %v", err)
	}
	betaX, err := beta.id.x25519Public()
	if err != nil {
		t.Fatalf("beta agreement key: %v", err)
	}
	seal := func(e *Envelope) []byte {
		signed, err := SignPeerEnvelope(e, alphaID)
		if err != nil {
			t.Fatalf("sign: %v", err)
		}
		sealed, err := SealPeerEnvelope(signed, alphaID, betaX)
		if err != nil {
			t.Fatalf("seal: %v", err)
		}
		return sealed
	}

	lb := waitLink(t, beta.n)
	// seq 2 arrives first: buffered, no thought.
	if _, err := lb.accept(seal(env2), "test"); err != nil {
		t.Fatalf("accept seq2: %v", err)
	}
	if _, err := beta.n.Thoughts.GetThought("peer-alpha-" + env2.ID); err == nil {
		t.Fatal("an out-of-order envelope was delivered before its predecessor")
	}
	// seq 1 arrives: both deliver, in order.
	if _, err := lb.accept(seal(env1), "test"); err != nil {
		t.Fatalf("accept seq1: %v", err)
	}
	waitThought(t, beta.n, "peer-alpha-"+env1.ID)
	waitThought(t, beta.n, "peer-alpha-"+env2.ID)

	// A third navi's envelope — correctly signed, but gamma is not in
	// beta's roster — is refused.
	envG, err := NewPeerEnvelope(gammaID.Ref(), beta.ref, "", 1, []byte("intrude"), time.Now())
	if err != nil {
		t.Fatalf("envG: %v", err)
	}
	signedG, err := SignPeerEnvelope(envG, gammaID)
	if err != nil {
		t.Fatalf("sign envG: %v", err)
	}
	sealedG, err := SealPeerEnvelope(signedG, gammaID, betaX)
	if err != nil {
		t.Fatalf("seal envG: %v", err)
	}
	if _, err := lb.accept(sealedG, "test"); err == nil {
		t.Fatal("a non-roster sender's envelope was accepted")
	}
}

// TestPeerRefusesWireGarbage: a delivery stream carrying junk gets an error
// frame, not a thought (the wire half of the receiving half's refusal).
func TestPeerRefusesWireGarbage(t *testing.T) {
	clearProviderEnv(t)
	relayAddr := startRelay(t)

	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	beta := buildPeerNaviAt(t, "beta", filepath.Join(t.TempDir(), "beta.pem"), betaID, alphaID, relayAddr)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	outsider, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("outsider host: %v", err)
	}
	defer outsider.Close()

	// The host binds during serve; wait for it to report addresses.
	var betaAddrs []string
	deadline := time.Now().Add(15 * time.Second)
	for {
		betaAddrs = beta.n.PeerHostAddrs()
		if len(betaAddrs) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("beta's host never reported addresses")
		}
		time.Sleep(20 * time.Millisecond)
	}
	maddr, err := multiaddr.NewMultiaddr(betaAddrs[0])
	if err != nil {
		t.Fatalf("beta addr: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	target, err := peer.Decode(beta.n.PeerHostID())
	if err != nil {
		t.Fatalf("beta PeerID: %v", err)
	}
	if err := outsider.Connect(ctx, peer.AddrInfo{ID: target, Addrs: []multiaddr.Multiaddr{maddr}}); err != nil {
		t.Fatalf("dial beta: %v", err)
	}
	s, err := outsider.NewStream(ctx, target, ProtocolDeliver)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer s.Close()
	if err := writeFrame(s, []byte("garbage, not a sealed envelope")); err != nil {
		t.Fatalf("write: %v", err)
	}
	rep, err := readFrame(s)
	if err != nil {
		t.Fatalf("no reply to garbage: %v", err)
	}
	if len(rep) == 0 || rep[0] != 'e' {
		t.Fatalf("beta answered %q, want an error frame", rep)
	}
	for _, got := range beta.n.Thoughts.GetThoughts() {
		if got.Origin == alphaID.Ref() && got.Metadata["connector"] == "peer" {
			t.Errorf("a non-roster message produced thought %s", got.ID)
		}
	}
}

// waitLink waits for serve to wire the link (startServing returns as soon
// as the navi reports serving, which precedes connector startup).
func waitLink(t *testing.T, n *Navi) *peerLink {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if l := n.runningPeerLink(); l != nil {
			return l
		}
		if time.Now().After(deadline) {
			t.Fatal("the peer link was never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// writeIdentityPEM persists an identity's key in LoadIdentity's format
// (PKCS#8 PEM), so a test-controlled key is what the navi loads.
func writeIdentityPEM(path string, id *Identity) error {
	keyBytes, err := x509.MarshalPKCS8PrivateKey(id.priv)
	if err != nil {
		return err
	}
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyBytes}), 0o600)
}

// buildPair builds two navis that know each other (each runs its own minted
// identity and pins the other's).
func buildPair(t *testing.T, relayAddr string) (a, b *peerTestNavi, alphaID, betaID *Identity) {
	t.Helper()
	alphaID = peerIdentity(t, "alpha")
	betaID = peerIdentity(t, "beta")
	a = buildPeerNaviAt(t, "alpha", filepath.Join(t.TempDir(), "alpha.pem"), alphaID, betaID, relayAddr)
	b = buildPeerNaviAt(t, "beta", filepath.Join(t.TempDir(), "beta.pem"), betaID, alphaID, relayAddr)
	return a, b, alphaID, betaID
}
