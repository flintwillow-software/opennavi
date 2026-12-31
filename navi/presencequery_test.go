package navi

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/relay"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"

	libp2p "github.com/libp2p/go-libp2p"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"

	"github.com/flintwillow-software/opennavi/principal"
)

// The querier's reading of a multi-tier answer (NAVI-754; ADR 0075 D4, D8):
// provenance is CARRIED and never believed, and the requested scope is checked
// against the assertion's SIGNED scopes rather than the relay's clear label.

// stubRelay serves a canned presence answer: one frame per answer, then an
// empty frame. It is the smallest thing that can lie the way a relay can.
type stubRelay struct {
	h host.Host
}

func startStubRelay(t *testing.T, frames [][]byte) (string, *stubRelay) {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/udp/0/quic-v1", "/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("stub relay host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	h.SetStreamHandler(relay.ProtocolPresence, func(s network.Stream) {
		defer s.Close()
		verb := make([]byte, 1)
		if _, err := s.Read(verb); err != nil {
			return
		}
		// The scope frame is read but IGNORED: a lying relay is exactly what
		// this stub is for.
		if _, err := readFrame(s); err != nil {
			return
		}
		for _, f := range frames {
			if err := writeFrame(s, f); err != nil {
				return
			}
		}
		_ = writeFrame(s, nil)
	})
	addrs := h.Addrs()
	if len(addrs) == 0 {
		t.Fatal("stub relay has no addresses")
	}
	return addrs[0].String() + "/p2p/" + h.ID().String(), &stubRelay{h: h}
}

// querierHost is a plain host to query from.
func querierHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
	)
	if err != nil {
		t.Fatalf("querier host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// TestQueryPresenceCarriesProvenanceAndChecksTheSignedScope: a TAGGED answer
// carries the relay's origin and forwarder labels beside a blob that verifies
// against the querier's own pin, and an assertion whose SIGNED scopes do not
// include the requested scope is refused — the relay's clear label can relabel
// a navi, and the querier catches it for one comparison (ADR 0075 D4, D8).
func TestQueryPresenceCarriesProvenanceAndChecksTheSignedScope(t *testing.T) {
	id := peerIdentity(t, "alpha")
	now := time.Now()
	blob, err := NewPresenceAssertion(id, assertionPeerID(t, id),
		[]string{"/ip4/127.0.0.1/tcp/4001"}, []string{"team/alpha"}, time.Hour, now)
	if err != nil {
		t.Fatalf("build assertion: %v", err)
	}
	origin := assertionPeerID(t, peerIdentity(t, "origin-relay"))
	forwarder := assertionPeerID(t, peerIdentity(t, "fwd-relay"))

	tagged := append([]byte{relay.AnswerTag}, label(origin.String())...)
	tagged = append(tagged, label(forwarder.String())...)
	tagged = append(tagged, blob...)

	addr, _ := startStubRelay(t, [][]byte{tagged})
	h := querierHost(t)

	answers, err := QueryPresenceWithProvenance(context.Background(), h, addr, "team/alpha",
		pinnedResolver(t, id), now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(answers) != 1 {
		t.Fatalf("answers = %d, want the tagged assertion", len(answers))
	}
	if answers[0].Assertion.Ref != id.Ref().String() {
		t.Errorf("ref = %q, want the verified assertion", answers[0].Assertion.Ref)
	}
	if answers[0].Origin != origin.String() {
		t.Errorf("origin = %q, want %q", answers[0].Origin, origin)
	}
	if answers[0].Forwarded != forwarder.String() {
		t.Errorf("forwarded = %q, want %q", answers[0].Forwarded, forwarder)
	}

	// The scope check: the relay answers the SAME assertion to a query for a
	// scope the navi never signed, so the querier refuses it. The relay's clear
	// label cannot relabel a navi into a scope it did not publish (ADR 0075 D8).
	other, err := QueryPresenceWithProvenance(context.Background(), h, addr, "team/beta",
		pinnedResolver(t, id), now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("a scope the assertion never signed was answered with %d assertion(s)", len(other))
	}

	// A `*` query names no scope to check and still lists it.
	star, err := QueryPresence(context.Background(), h, addr, "*",
		pinnedResolver(t, id), now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(star) != 1 {
		t.Fatalf("a `*` query returned %d assertion(s), want 1", len(star))
	}
}

// TestQueryPresenceRefusesAnUnpinnedForwardedAssertion: a forwarded blob is
// verified against the PUBLISHER's pinned key exactly as a direct one is, so a
// relay that forwards an unpinned (or wrongly pinned) navi has changed nothing
// (ADR 0075 D5). The control beside it proves the blob itself is fine.
func TestQueryPresenceRefusesAnUnpinnedForwardedAssertion(t *testing.T) {
	signer := peerIdentity(t, "alpha")
	now := time.Now()
	blob, err := NewPresenceAssertion(signer, assertionPeerID(t, signer),
		[]string{"/ip4/127.0.0.1/tcp/4001"}, []string{"team/alpha"}, time.Hour, now)
	if err != nil {
		t.Fatalf("build assertion: %v", err)
	}
	forwarder := assertionPeerID(t, peerIdentity(t, "fwd-relay"))
	tagged := append([]byte{relay.AnswerTag}, label(signer.PeerID())...)
	tagged = append(tagged, label(forwarder.String())...)
	tagged = append(tagged, blob...)

	addr, _ := startStubRelay(t, [][]byte{tagged})
	h := querierHost(t)

	// Unpinned: the querier pins nobody, so the forwarded assertion is dropped.
	unpinned, err := QueryPresence(context.Background(), h, addr, "team/alpha",
		func(principal.Ref) (*Principal, error) { return nil, ErrUnknownPrincipal },
		now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(unpinned) != 0 {
		t.Fatalf("an unpinned forwarded assertion was listed (%d)", len(unpinned))
	}

	// Control: pinned to its own signing key, the SAME forwarded blob verifies,
	// so the refusal above is verification's and not the tag's.
	pinned, err := QueryPresence(context.Background(), h, addr, "team/alpha",
		pinnedResolver(t, signer), now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(pinned) != 1 {
		t.Fatalf("the control returned %d assertion(s), want 1", len(pinned))
	}
	if pinned[0].PeerID != assertionPeerID(t, signer).String() {
		t.Errorf("PeerID = %q, want the pinned key's derivation", pinned[0].PeerID)
	}
}

// label frames one u16-length-prefixed label.
func label(s string) []byte {
	out := make([]byte, 2+len(s))
	out[0] = byte(len(s) >> 8)
	out[1] = byte(len(s))
	copy(out[2:], s)
	return out
}
