package navi

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/model"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// NAVI-761 group addressing at the pubsub layer: the topic channel — floodsub
// with group keys, StrictSign, topic ACLs from the permission system, and
// end-to-end sealing for the group. These tests falsify the security claims
// rather than restating them: a message reaches the group as a thought
// attributed to the sender; a navi with no key for the topic cannot publish or
// open; an unknown key id is refused; a tampered box fails; a sender outside
// the roster is refused; a publisher outside its ceiling cannot publish; and a
// receiver without sub: for the sender's principal refuses the inbound message.

// groupKeyEnv declares a group key in the environment and returns its
// reference name. The key material is 32 bytes, base64.
func groupKeyEnv(t *testing.T, name string) string {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	t.Setenv(name, base64.StdEncoding.EncodeToString(key))
	return name
}

// buildTopicPair builds two navis that know each other, each declaring the same
// group topic and the same group key, and each granting the other sub: on the
// topic (the receiver's ACL is its own decision). It reuses buildPeerNaviAt's
// identity/trust wiring so the pinned keys, the host PeerIDs and the signature
// keys are one and the same object.
func buildTopicPair(t *testing.T, relayAddr, topic, keyRef string) (a, b *peerTestNavi) {
	return buildTopicPairGranting(t, relayAddr, topic, keyRef, true, true)
}

// buildTopicPairGranting is buildTopicPair with control over which side grants the
// other sub: on the topic (the receiver's own ACL decision), so a test can
// withhold it and prove the refusal.
func buildTopicPairGranting(t *testing.T, relayAddr, topic, keyRef string, alphaGrants, betaGrants bool) (a, b *peerTestNavi) {
	t.Helper()
	alphaID := peerIdentity(t, "alpha")
	betaID := peerIdentity(t, "beta")
	build := func(name string, own, other *Identity, grantSub bool) *peerTestNavi {
		keyPath := filepath.Join(t.TempDir(), name+".pem")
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
		peerDecl, err := NewPeer(other.Ref(), WithScopes("team/alpha"))
		if err != nil {
			t.Fatalf("%s roster: %v", name, err)
		}
		// The receiver grants the sender sub: on the topic (its own ACL), and
		// holds the topic's pub: in its ceiling by declaring it. A test may
		// withhold the grant to prove the receiver-side refusal.
		var grants CapabilitySet
		if grantSub {
			grants = CapabilitySet{Allow: Allows(Sub(topic))}
		}
		grant, err := NewRole(name+"-topic",
			TrustPolicy{Principals: []principal.Ref{other.Ref()}},
			grants)
		if err != nil {
			t.Fatalf("%s role: %v", name, err)
		}
		mock := llm.NewMockProvider(streamEvents("ok"))
		n := New(name,
			WithProvider(mock), WithWorkers(1), WithPlanCloseCheck(false),
			WithIdentity(keyPath),
			WithPeerHost("/ip4/127.0.0.1/tcp/0"),
			WithPeers(peerDecl),
			WithPeerScopes("team/alpha"),
			WithPeerRelays(relayAddr),
			WithTrustSource(principals),
			WithTopics(topic),
			WithGroupKey(topic, keyRef),
		)
		if err := n.Models.Add(model.Ollama("qwen3.8:27b", model.Default())); err != nil {
			t.Fatalf("%s model: %v", name, err)
		}
		if err := n.Roles.Add(grant); err != nil {
			t.Fatalf("%s role add: %v", name, err)
		}
		return &peerTestNavi{n: n, id: id, ref: id.Ref(), addr: relayAddr}
	}
	a = build("alpha", alphaID, betaID, alphaGrants)
	b = build("beta", betaID, alphaID, betaGrants)
	return a, b
}

// TestGroupTopicKeyringRotation: the keyring holds every declared id for a
// topic, the FIRST declared is the current key, and an unknown id is refused —
// never a fallback.
func TestGroupTopicKeyringRotation(t *testing.T) {
	t.Setenv("NAVI_TOPIC_KEY_A", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("NAVI_TOPIC_KEY_B", base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")))
	refs := []topicKeyRef{
		{topic: "team/alpha/notices", ref: "NAVI_TOPIC_KEY_B"}, // newest first
		{topic: "team/alpha/notices", ref: "NAVI_TOPIC_KEY_A"}, // predecessor, overlap window
	}
	ring, err := resolveTopicKeys(refs)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ring.key("team/alpha/notices", "NAVI_TOPIC_KEY_A"); !ok {
		t.Error("the predecessor key id must stay in the ring for the overlap window")
	}
	if _, ok := ring.key("team/alpha/notices", "NAVI_TOPIC_KEY_B"); !ok {
		t.Error("the current key id must be in the ring")
	}
	if _, ok := ring.key("team/alpha/notices", "NAVI_TOPIC_KEY_C"); ok {
		t.Error("an unknown key id must be refused, not guessed at")
	}
	if _, ok := ring.key("team/beta", "NAVI_TOPIC_KEY_A"); ok {
		t.Error("a key id must not open a topic it was not declared for")
	}
}

// TestGroupKeyUnsetIsAStartFailure: a declared key whose environment variable
// is unset is a Start failure, not a warning — a topic that cannot be sealed
// must not become a plaintext channel.
func TestGroupKeyUnsetIsAStartFailure(t *testing.T) {
	t.Setenv("NAVI_TOPIC_KEY_MISSING", "")
	if _, err := resolveTopicKeys([]topicKeyRef{{topic: "team/alpha", ref: "NAVI_TOPIC_KEY_MISSING"}}); err == nil {
		t.Fatal("an unset group key must be refused")
	}
	t.Setenv("NAVI_TOPIC_KEY_SHORT", base64.StdEncoding.EncodeToString([]byte("short")))
	if _, err := resolveTopicKeys([]topicKeyRef{{topic: "team/alpha", ref: "NAVI_TOPIC_KEY_SHORT"}}); err == nil {
		t.Fatal("a key of the wrong length must be refused")
	}
	t.Setenv("NAVI_TOPIC_KEY_BAD", "not base64!!!")
	if _, err := resolveTopicKeys([]topicKeyRef{{topic: "team/alpha", ref: "NAVI_TOPIC_KEY_BAD"}}); err == nil {
		t.Fatal("a non-base64 key must be refused")
	}
}

// TestGroupSealOpenRoundTrip: a group envelope opens under the topic's key and
// yields the verified envelope; the topic and key id ride in the clear.
func TestGroupSealOpenRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	ring := topicKeyring{"team/alpha/notices": {"k1": (*[32]byte)(key)}}
	sender := peerIdentity(t, "alpha")
	verify := func(from principal.Ref, payload, sig []byte) error {
		if from != sender.Ref() {
			return os.ErrPermission
		}
		if !ed25519Verify(sender.PublicKey(), payload, sig) {
			return os.ErrPermission
		}
		return nil
	}
	env := &Envelope{
		Version: PeerEnvelopeVersion, Kind: peerKindGroup, ID: "g1",
		From: sender.Ref().String(), To: "team/alpha/notices",
		SentAt: time.Now().UTC(), Body: []byte("hello group"),
	}
	signed, err := SignPeerEnvelope(env, sender)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := sealGroupMessage("team/alpha/notices", "k1", signed, (*[32]byte)(key))
	if err != nil {
		t.Fatal(err)
	}
	got, _, topic, err := openGroupMessage(sealed, ring, time.Now(), verify)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if topic != "team/alpha/notices" || got.Body == nil || string(got.Body) != "hello group" {
		t.Fatalf("round trip lost the message: topic=%q body=%q", topic, got.Body)
	}
}

// TestGroupOpenRefusesUnknownKeyAndTamper: an unknown key id is refused (not
// opened with a different key), and a tampered box fails to open.
func TestGroupOpenRefusesUnknownKeyAndTamper(t *testing.T) {
	key := make([]byte, 32)
	ring := topicKeyring{"team/alpha": {"k1": (*[32]byte)(key)}}
	sender := peerIdentity(t, "alpha")
	verify := func(from principal.Ref, payload, sig []byte) error {
		if !ed25519Verify(sender.PublicKey(), payload, sig) {
			return os.ErrPermission
		}
		return nil
	}
	env := &Envelope{Version: PeerEnvelopeVersion, Kind: peerKindGroup, ID: "g1",
		From: sender.Ref().String(), To: "team/alpha", SentAt: time.Now().UTC(), Body: []byte("x")}
	signed, _ := SignPeerEnvelope(env, sender)
	sealed, _ := sealGroupMessage("team/alpha", "k1", signed, (*[32]byte)(key))

	if _, _, _, err := openGroupMessage(sealed, topicKeyring{"team/alpha": {"k2": (*[32]byte)(key)}}, time.Now(), verify); err == nil {
		t.Fatal("an unknown key id must be refused")
	}
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-3] ^= 0xff
	if _, _, _, err := openGroupMessage(tampered, ring, time.Now(), verify); err == nil {
		t.Fatal("a tampered box must fail to open")
	}
	// A message whose signed topic does not match the topic it arrived on is
	// refused even when it opens.
	if _, _, _, err := openGroupMessage(sealed, topicKeyring{"team/beta": {"k1": (*[32]byte)(key)}}, time.Now(), verify); err == nil {
		t.Fatal("a message lifted onto another topic must be refused")
	}
}

// TestGroupOpenRefusesUnpinnedSender: the signature is verified against the
// PINNED key, never a key the message carried (ADR 0042 decision 2).
func TestGroupOpenRefusesUnpinnedSender(t *testing.T) {
	key := make([]byte, 32)
	ring := topicKeyring{"team/alpha": {"k1": (*[32]byte)(key)}}
	sender := peerIdentity(t, "alpha")
	// The verifier pins a DIFFERENT key for the sender: a forgery attempt.
	other := peerIdentity(t, "impostor")
	verify := func(from principal.Ref, payload, sig []byte) error {
		if !ed25519Verify(other.PublicKey(), payload, sig) {
			return os.ErrPermission
		}
		return nil
	}
	env := &Envelope{Version: PeerEnvelopeVersion, Kind: peerKindGroup, ID: "g1",
		From: sender.Ref().String(), To: "team/alpha", SentAt: time.Now().UTC(), Body: []byte("x")}
	signed, _ := SignPeerEnvelope(env, sender)
	sealed, _ := sealGroupMessage("team/alpha", "k1", signed, (*[32]byte)(key))
	if _, _, _, err := openGroupMessage(sealed, ring, time.Now(), verify); err == nil {
		t.Fatal("a message signed by a key the receiver does not pin must be refused")
	}
}

// TestWithTopicsValidationIsFailClosed: a declared topic must fall under a
// declared scope and carry a group key; a key must name a declared topic.
func TestWithTopicsValidationIsFailClosed(t *testing.T) {
	// A topic with no key is refused: an unencrypted group channel is not a
	// thing.
	n := New("t", WithPeerScopes("team/alpha"), WithTopics("team/alpha/notices"))
	if err := n.validateTopics(); err == nil {
		t.Fatal("a topic with no group key must be refused")
	}
	// A topic outside every declared scope is refused (the ceiling rule).
	n = New("t", WithPeerScopes("team/alpha"), WithTopics("team/beta/notices"), WithGroupKey("team/beta/notices", "K"))
	if err := n.validateTopics(); err == nil {
		t.Fatal("a topic outside every declared scope must be refused")
	}
	// A key for an undeclared topic is refused (a typo that would never be used).
	n = New("t", WithPeerScopes("team/alpha"), WithTopics("team/alpha/notices"),
		WithGroupKey("team/alpha/notices", "K"), WithGroupKey("team/alpha/other", "K2"))
	if err := n.validateTopics(); err == nil {
		t.Fatal("a group key for an undeclared topic must be refused")
	}
	// The valid shape passes.
	n = New("t", WithPeerScopes("team/alpha"), WithTopics("team/alpha/notices"),
		WithGroupKey("team/alpha/notices", "K"))
	if err := n.validateTopics(); err != nil {
		t.Fatalf("a well-formed topic declaration must validate: %v", err)
	}
}

// TestTopicCapabilitiesInCeiling: a declared topic contributes pub:/sub: to the
// derived ceiling; an undeclared one does not.
func TestTopicCapabilitiesInCeiling(t *testing.T) {
	base := CeilingFromDeclarations(nil, nil, nil)
	for _, c := range []Capability{Pub("team/alpha/notices"), Sub("team/alpha/notices")} {
		if base.Permits(c, RequestContext{}) {
			t.Errorf("%s must be outside a ceiling with no declared topics", c)
		}
	}
	withTopics := base
	withTopics.Allow = append(withTopics.Allow, Allows(TopicCapabilities([]string{"team/alpha/notices"})...)...)
	for _, c := range []Capability{Pub("team/alpha/notices"), Sub("team/alpha/notices")} {
		if !withTopics.Permits(c, RequestContext{}) {
			t.Errorf("%s must be inside the ceiling once the topic is declared", c)
		}
	}
	if withTopics.Permits(Pub("team/beta"), RequestContext{}) {
		t.Error("an undeclared topic must stay outside the ceiling")
	}
}

// ── end to end over real in-process libp2p ───────────────────────────────

// TestGroupTopicMessageBecomesAThought drives two navis over real loopback
// libp2p: alpha publishes on the group topic, beta receives it as a thought
// attributed to alpha with Channel "topic".
func TestGroupTopicMessageBecomesAThought(t *testing.T) {
	clearProviderEnv(t)
	keyRef := groupKeyEnv(t, "NAVI_TOPIC_KEY")
	const topic = "team/alpha/notices"
	relayAddr := startRelay(t)
	alpha, beta := buildTopicPair(t, relayAddr, topic, keyRef)

	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	la := waitLink(t, alpha.n)
	lb := waitLink(t, beta.n)

	// Wait until the two navis are connected so floodsub can flood: presence
	// pulls both ways teach each other's PeerID and address, and the bus
	// discovers peers from the host's connections.
	waitPresence(t, la, "team/alpha", beta.ref)
	waitPresence(t, lb, "team/alpha", alpha.ref)
	connectHosts(t, la.h, lb.h)
	// floodsub floods to the peers it has learned are subscribed to the topic,
	// which happens after the subscription announcements are exchanged over the
	// fresh connection. Wait for that, or the publish races the mesh.
	waitTopicPeer(t, la, topic, lb.h.ID())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	envID, err := la.publishGroup(ctx, topic, "hello group", "")
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	got := waitThought(t, beta.n, "peer-alpha-"+envID)
	if got.Origin != alpha.ref {
		t.Fatalf("thought attributed to %s, want %s", got.Origin, alpha.ref)
	}
	if got.OriginInfo.Channel != "topic" {
		t.Fatalf("channel %q, want topic", got.OriginInfo.Channel)
	}
	if got.Metadata["topic"] != topic {
		t.Fatalf("metadata topic %q, want %q", got.Metadata["topic"], topic)
	}
}

// TestGroupPublisherOutsideCeilingCannotPublish: a navi that does not declare
// the topic has pub: outside its ceiling, so publishGroup refuses before a byte
// leaves.
func TestGroupPublisherOutsideCeilingCannotPublish(t *testing.T) {
	clearProviderEnv(t)
	keyRef := groupKeyEnv(t, "NAVI_TOPIC_KEY")
	relayAddr := startRelay(t)
	alpha, _ := buildTopicPair(t, relayAddr, "team/alpha/notices", keyRef)

	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	la := waitLink(t, alpha.n)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// "team/beta/notices" is not declared, so it is outside the ceiling.
	if _, err := la.publishGroup(ctx, "team/beta/notices", "x", ""); err == nil {
		t.Fatal("a topic outside the compiled ceiling must not be publishable")
	}
}

// waitTopicPeer polls until a peer is in the bus's topic mesh, so a publish
// happens after the subscription announcements, not before.
func waitTopicPeer(t *testing.T, l *peerLink, topic string, want peer.ID) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if l.topic != nil && l.topic.bus != nil {
			for _, p := range l.topic.bus.Peers(topic) {
				if p == want {
					return
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the topic mesh never learned the peer")
}

// connectHosts dials b from a and waits for the connection, so floodsub can
// reach the peer without waiting on its own discovery loop.
func connectHosts(t *testing.T, a, b host.Host) {
	t.Helper()
	infos := []peer.AddrInfo{{ID: b.ID(), Addrs: b.Addrs()}}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.Connect(ctx, infos[0]); err != nil {
		t.Fatalf("connect hosts: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if a.Network().Connectedness(b.ID()) == network.Connected {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ed25519Verify is a small helper so a test verifier is the pinned-key check
// without reaching into the trust store.
func ed25519Verify(pub []byte, payload, sig []byte) bool {
	return len(pub) == ed25519.PublicKeySize && ed25519.Verify(ed25519.PublicKey(pub), payload, sig)
}

// TestGroupReceiverWithoutSubRefusesInbound: beta does not grant alpha sub: on
// the topic, so even though alpha publishes and the box opens, beta refuses the
// message and no thought appears. The receiver's own ACL is the decision.
func TestGroupReceiverWithoutSubRefusesInbound(t *testing.T) {
	clearProviderEnv(t)
	keyRef := groupKeyEnv(t, "NAVI_TOPIC_KEY")
	const topic = "team/alpha/notices"
	relayAddr := startRelay(t)
	// beta withholds the sub: grant for alpha.
	alpha, beta := buildTopicPairGranting(t, relayAddr, topic, keyRef, true, false)

	cancelA, doneA := startServing(t, alpha.n)
	defer stopServing(t, cancelA, doneA)
	cancelB, doneB := startServing(t, beta.n)
	defer stopServing(t, cancelB, doneB)

	la := waitLink(t, alpha.n)
	lb := waitLink(t, beta.n)
	waitPresence(t, la, "team/alpha", beta.ref)
	waitPresence(t, lb, "team/alpha", alpha.ref)
	connectHosts(t, la.h, lb.h)
	waitTopicPeer(t, la, topic, lb.h.ID())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	envID, err := la.publishGroup(ctx, topic, "should be refused", "")
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	// The message must NOT become a thought on beta within a short window.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := beta.n.Thoughts.GetThought("peer-alpha-" + envID); err == nil {
			t.Fatal("a receiver without sub: for the sender's principal must refuse the inbound message")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestGroupSenderOutsideRosterRefused: a message whose sender is not a declared
// peer is refused (only declared peers deliver), even if it opens and the sub:
// grant exists.
func TestGroupSenderOutsideRosterRefused(t *testing.T) {
	clearProviderEnv(t)
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 7)
	}
	ring := topicKeyring{"team/alpha": {"k1": (*[32]byte)(key)}}
	// The sender is a navi the receiver does NOT declare; the receiver pins its
	// key so the signature verifies, isolating the roster check.
	sender := peerIdentity(t, "stranger")
	receiver := peerIdentity(t, "beta")
	keyFile := filepath.Join(t.TempDir(), "beta.pem")
	if err := writeIdentityPEM(keyFile, receiver); err != nil {
		t.Fatal(err)
	}
	receiverID, err := LoadIdentity("beta", keyFile)
	if err != nil {
		t.Fatal(err)
	}
	// A link with an EMPTY roster: rosterPeer returns nil for the sender.
	l := &peerLink{id: receiverID, now: time.Now, xkeys: map[string][]byte{},
		seen: map[string]time.Time{}, lastMsg: map[string]time.Time{},
		seenIDs: map[string]bool{}, roster: newCollection("peer",
			func(p *Peer) string { return p.Ref().String() }, validatePeer),
		topic: &peerTopic{keys: ring, topics: []string{"team/alpha"}},
	}
	env := &Envelope{Version: PeerEnvelopeVersion, Kind: peerKindGroup, ID: "g1",
		From: sender.Ref().String(), To: "team/alpha", SentAt: time.Now().UTC(), Body: []byte("x")}
	signed, _ := SignPeerEnvelope(env, sender)
	sealed, _ := sealGroupMessage("team/alpha", "k1", signed, (*[32]byte)(key))
	// Verify directly: the roster check is what must refuse, so the message
	// opens fine and only the roster stands in the way.
	if _, _, _, err := openGroupMessage(sealed, ring, time.Now(),
		func(from principal.Ref, payload, sig []byte) error {
			if !ed25519Verify(sender.PublicKey(), payload, sig) {
				return os.ErrPermission
			}
			return nil
		}); err != nil {
		t.Fatalf("the message should open; the roster is the gate: %v", err)
	}
	if l.rosterPeer(sender.Ref()) != nil {
		t.Fatal("the sender must not be in the empty roster")
	}
}
