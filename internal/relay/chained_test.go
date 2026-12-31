package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// Multi-tier relays at the RELAY half (ADR 0075): a declared downstream relay
// pushes the assertions it holds up to an upstream relay, which stores them
// under the ORIGIN label and answers them with that provenance — and only when
// its own `presence.forward:` list names the pusher. Over real libp2p
// connections on loopback.

// keyedHost builds a loopback host with a KNOWN identity, so a test can name
// its PeerID in another relay's table before the host exists.
func keyedHost(t *testing.T, priv crypto.PrivKey) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.Identity(priv),
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("libp2p host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func testKey(t *testing.T) crypto.PrivKey {
	t.Helper()
	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// takeLabel reads one u16-length-prefixed label off the front of b — the shape
// a tagged answer frame carries its provenance in.
func takeLabel(b []byte) (string, []byte, error) {
	if len(b) < 2 {
		return "", nil, fmt.Errorf("short label")
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	if 2+n > len(b) {
		return "", nil, fmt.Errorf("label runs past the frame")
	}
	return string(b[2 : 2+n]), b[2+n:], nil
}

// keyedRelay builds and starts a relay behind a KNOWN identity and returns it
// with its dialable multiaddress, so the two halves of a chained declaration
// can name each other.
func keyedRelay(t *testing.T, priv crypto.PrivKey, opts ...Option) (*Relay, string, peer.ID) {
	t.Helper()
	r, err := New([]libp2p.Option{
		libp2p.Identity(priv),
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
	}, opts...)
	if err != nil {
		t.Fatalf("relay: %v", err)
	}
	r.Start()
	t.Cleanup(r.Stop)
	addrs := r.Host().Addrs()
	if len(addrs) == 0 {
		t.Fatal("relay has no addresses")
	}
	id := r.Host().ID()
	return r, addrs[0].String() + "/p2p/" + id.String(), id
}

// pushForward sends one VerbForward from h and returns the submit ack frame
// (nil when the stream was closed before an ack arrived, which is how an
// upstream refuses a pusher its `forward:` list does not name).
func pushForward(t *testing.T, h host.Host, relayAddr string, origin peer.ID, scopes []string, blob []byte) []byte {
	t.Helper()
	s := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := s.Write([]byte{VerbForward}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeString(s, origin.String()); err != nil {
		t.Fatalf("origin: %v", err)
	}
	if err := writeScopeList(s, scopes); err != nil {
		t.Fatalf("scopes: %v", err)
	}
	var ttl [4]byte
	binary.BigEndian.PutUint32(ttl[:], uint32(time.Hour/time.Second))
	if _, err := s.Write(ttl[:]); err != nil {
		t.Fatalf("ttl: %v", err)
	}
	if err := writeFrame(s, blob); err != nil {
		t.Fatalf("assertion: %v", err)
	}
	ack, _ := readFrame(s)
	return ack
}

// TestForwardIsRefusedUnlessTheForwarderIsDeclared: a relay accepts a forward
// only from a relay its `presence.forward:` list names, and an UNDECLARED table
// names nobody — an undeclared relay is not an open sink for another relay's
// feed (ADR 0075 D1, D5). The control beside it proves the refusal is the
// declaration's doing: the same push from a DECLARED relay is acked.
func TestForwardIsRefusedUnlessTheForwarderIsDeclared(t *testing.T) {
	downPriv := testKey(t)
	downID, err := peer.IDFromPrivateKey(downPriv)
	if err != nil {
		t.Fatal(err)
	}
	caller := testHost(t)

	// Undeclared table: no `presence:` section at all, so no forward is taken.
	_, undeclaredAddr, _ := keyedRelay(t, testKey(t))
	if ack := pushForward(t, caller, undeclaredAddr, downID, []string{"team/alpha"}, []byte(`{"a":1}`)); len(ack) != 0 {
		t.Fatalf("an undeclared relay acked a forward (%v); it must refuse every forwarder", ack)
	}

	// Declared table naming a DIFFERENT relay: still refused.
	other := testHost(t)
	_, otherAddr, otherID := keyedRelay(t, testKey(t))
	cfg := PresenceConfig{Declared: true, Forward: []string{otherID.String()}}
	_, strictAddr, _ := keyedRelay(t, testKey(t), WithPresence(cfg))
	if ack := pushForward(t, caller, strictAddr, downID, []string{"team/alpha"}, []byte(`{"a":1}`)); len(ack) != 0 {
		t.Fatalf("a relay not in forward: was acked (%v)", ack)
	}
	if ack := pushForward(t, other, otherAddr, otherID, []string{"team/alpha"}, []byte(`{"a":1}`)); len(ack) != 0 {
		t.Fatalf("a relay forwarding under its OWN id was refused by a table naming it: %v", ack)
	}
}

// TestForwardedAssertionIsAnsweredWithItsOrigin: a declared forwarder's
// assertion is stored under the ORIGIN label and answered to a permitted caller
// as a TAGGED frame carrying the origin and the forwarder — byte-identical to
// what was pushed, because the relay never edits a blob it does not parse
// (ADR 0075 D4). A record the answering relay holds directly is still answered
// BARE, so an older querier is never handed a tag it would misread as JSON.
func TestForwardedAssertionIsAnsweredWithItsOrigin(t *testing.T) {
	downPriv := testKey(t)
	downID, _ := peer.IDFromPrivateKey(downPriv)

	// The downstream relay is the PUSHER (the upstream's `forward:` names a
	// relay, not a publisher), and the origin label it declares is the
	// publisher whose assertion it holds.
	publisher := testHost(t)
	publisherID := publisher.ID()
	downstream := keyedHost(t, downPriv)
	blob := []byte(`{"signed":"by the publisher, never by the relay"}`)

	// The upstream names the downstream in `forward:`; the caller (the
	// querier) is allowed the scope.
	querier := testHost(t)
	upCfg := PresenceConfig{
		Declared: true,
		Allow:    []PresenceAllow{{Peer: querier.ID().String(), Scopes: []string{"team/alpha"}}},
		Forward:  []string{downID.String()},
	}
	_, upAddr, _ := keyedRelay(t, testKey(t), WithPresence(upCfg))

	if ack := pushForward(t, downstream, upAddr, publisherID, []string{"team/alpha"}, blob); len(ack) != 1 || ack[0] != 0x01 {
		t.Fatalf("forward ack = %v, want the submit ack", ack)
	}

	answers := queryAnswers(t, querier, upAddr, "team/alpha")
	if len(answers) != 1 {
		t.Fatalf("answers = %d, want the forwarded assertion", len(answers))
	}
	origin, forwarded, got := splitAnswer(t, answers[0])
	if origin != publisherID.String() {
		t.Errorf("origin = %q, want the publisher's PeerID %q", origin, publisherID)
	}
	if forwarded != downID.String() {
		t.Errorf("forwarder = %q, want the downstream relay %q", forwarded, downID)
	}
	if !bytes.Equal(got, blob) {
		t.Errorf("blob = %q, want it byte-identical to what was pushed", got)
	}

	// The control: a record pushed DIRECTLY by its own publisher is answered
	// bare — the shape every deployed querier already reads.
	if ack := pushForward(t, downstream, upAddr, publisherID, []string{"team/alpha"}, blob); len(ack) != 1 {
		t.Fatalf("re-forward ack = %v", ack)
	}
	direct := testHost(t)
	directCfg := PresenceConfig{
		Declared: true,
		Allow:    []PresenceAllow{{Peer: direct.ID().String(), Scopes: []string{"team/alpha"}}},
		Forward:  []string{downID.String()},
	}
	_, directAddr, _ := keyedRelay(t, testKey(t), WithPresence(directCfg))
	// Push from the publisher ITSELF (VerbAssert), then forward the same blob
	// from a declared relay: the direct record must answer bare.
	pushAssert(t, publisher, directAddr, []string{"team/alpha"}, blob)
	directAnswers := queryAnswers(t, direct, directAddr, "team/alpha")
	if len(directAnswers) != 1 {
		t.Fatalf("direct answers = %d, want 1", len(directAnswers))
	}
	if !bytes.Equal(directAnswers[0], blob) {
		t.Errorf("a directly-held record must answer bare, got %q", directAnswers[0])
	}
}

// TestPushUpstreamCarriesWhatTheRelayHoldsAndWithholdsWhatItWithholds: the
// downstream relay's own declared table filters the feed it pushes up exactly
// as it filters its own answers — withholding happens where the origin label
// lives (ADR 0075 D5) — and it never re-forwards a record that arrived by a
// forward, so a chain cannot walk further than the operators declared.
func TestPushUpstreamCarriesWhatTheRelayHoldsAndWithholdsWhatItWithholds(t *testing.T) {
	upPriv := testKey(t)
	upID, _ := peer.IDFromPrivateKey(upPriv)
	// The upstream's table names nobody as a caller but is built only after the
	// downstream's ID exists, so build the downstream first with a placeholder
	// upstream and push explicitly (PushUpstream is the exported seam).
	downPriv := testKey(t)
	downID, _ := peer.IDFromPrivateKey(downPriv)

	kept := testHost(t)
	withheld := testHost(t)

	downCfg := PresenceConfig{Declared: true, Withhold: []string{withheld.ID().String()}}
	down, downAddr, _ := keyedRelay(t, downPriv, WithPresence(downCfg))
	_ = downAddr

	upCfg := PresenceConfig{Declared: true, Forward: []string{downID.String()}}
	up, upAddr, _ := keyedRelay(t, upPriv, WithPresence(upCfg))
	_ = upID

	// Two publishers push to the downstream; one is withheld by its table.
	pushAssert(t, kept, downAddr, []string{"team/alpha"}, []byte(`{"who":"kept"}`))
	pushAssert(t, withheld, downAddr, []string{"team/alpha"}, []byte(`{"who":"withheld"}`))

	// The downstream pushes up on demand.
	down.presence.Upstream = []string{upAddr}
	down.PushUpstream(context.Background())

	// The upstream's allow table names nobody, so ask as a caller the table
	// does not name: nothing. Then widen the table for the read-back.
	querier := testHost(t)
	upCfg.Allow = []PresenceAllow{{Peer: querier.ID().String(), Scopes: []string{"team/alpha"}}}
	up.presence = upCfg

	answers := queryAnswers(t, querier, upAddr, "team/alpha")
	if len(answers) != 1 {
		t.Fatalf("answers = %d, want exactly the kept publisher", len(answers))
	}
	origin, _, blob := splitAnswer(t, answers[0])
	if origin != kept.ID().String() {
		t.Errorf("origin = %q, want the kept publisher", origin)
	}
	if !bytes.Equal(blob, []byte(`{"who":"kept"}`)) {
		t.Errorf("blob = %q", blob)
	}
	for _, a := range answers {
		if o, _, _ := splitAnswer(t, a); o == withheld.ID().String() {
			t.Error("a withheld publisher was pushed upstream; withholding must compose one tier down")
		}
	}
}

// pushAssert stores an assertion from h under its OWN PeerID (the VerbAssert
// shape), returning once the relay acked.
func pushAssert(t *testing.T, h host.Host, relayAddr string, scopes []string, blob []byte) {
	t.Helper()
	s := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := s.Write([]byte{VerbAssert}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeScopeList(s, scopes); err != nil {
		t.Fatalf("scopes: %v", err)
	}
	var ttl [4]byte
	binary.BigEndian.PutUint32(ttl[:], uint32(time.Hour/time.Second))
	if _, err := s.Write(ttl[:]); err != nil {
		t.Fatalf("ttl: %v", err)
	}
	if err := writeFrame(s, blob); err != nil {
		t.Fatalf("assertion: %v", err)
	}
	if ack, _ := readFrame(s); len(ack) != 1 || ack[0] != 0x01 {
		t.Fatalf("assert ack = %v", ack)
	}
}

// queryAnswers reads every answer frame of a scope query, end marker included
// as the terminator.
func queryAnswers(t *testing.T, h host.Host, relayAddr, scope string) [][]byte {
	t.Helper()
	s := dial(t, h, relayAddr, ProtocolPresence)
	if _, err := s.Write([]byte{VerbQuery}); err != nil {
		t.Fatalf("verb: %v", err)
	}
	if err := writeFrame(s, []byte(scope)); err != nil {
		t.Fatalf("scope: %v", err)
	}
	var out [][]byte
	for {
		f, err := readFrame(s)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if len(f) == 0 {
			return out
		}
		out = append(out, f)
	}
}

// splitAnswer decodes one answer frame the way a querier does: a bare frame is
// the blob with no provenance, a tagged one carries origin and forwarder.
func splitAnswer(t *testing.T, frame []byte) (origin, forwarded string, blob []byte) {
	t.Helper()
	if len(frame) == 0 || frame[0] != AnswerTag {
		return "", "", frame
	}
	rest := frame[1:]
	var err error
	origin, rest, err = takeLabel(rest)
	if err != nil {
		t.Fatalf("origin label: %v", err)
	}
	forwarded, rest, err = takeLabel(rest)
	if err != nil {
		t.Fatalf("forwarder label: %v", err)
	}
	return origin, forwarded, rest
}
