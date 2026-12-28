package p2p_test

import (
	"context"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/relay"
	"github.com/flintwillow-software/opennavi/service/p2p"
	"github.com/flintwillow-software/opennavi/service/rendezvous"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// The libp2p rendezvous client, driven against the REAL relay over in-process
// loopback hosts (the shape service/p2p's own tests and internal/relay's use).
// The client's contract is that it carries bytes and decides nothing: a
// registration reaches the relay and is acked, a query returns the stored blob
// byte-identical, a scope/name mismatch returns an empty answer, and a relay
// that refuses the registration surfaces as an error rather than a silent
// success.

// testRelay starts a relay on loopback and returns its dialable multiaddr
// (naming its PeerID).
func testRelay(t *testing.T) string {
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

// testClient builds a client over a fresh loopback host, and returns the host
// so a test can assert what the client did with it.
func testClient(t *testing.T) (*p2p.Client, host.Host) {
	t.Helper()
	h := testHost(t)
	c, err := p2p.NewClient(h)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	return c, h
}

func TestClientRegisterAndQueryRoundTrips(t *testing.T) {
	relayAddr := testRelay(t)
	c, _ := testClient(t)

	blob := rendezvous.SignedRecord("\x00opaque signed bytes\xff")
	reg := rendezvous.Registration{
		Name:   "demo",
		Scopes: []string{"team/alpha"},
		TTL:    time.Hour,
		Record: blob,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Register(ctx, relayAddr, reg); err != nil {
		t.Fatalf("register: %v", err)
	}

	got, err := c.Query(ctx, relayAddr, "team/alpha", "demo")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("query answered %d records, want 1", len(got))
	}
	if string(got[0]) != string(blob) {
		t.Fatalf("the client changed the blob: %q", got[0])
	}

	// A scope or name the publisher did not declare answers nothing — the
	// empty answer, not an error.
	if other, err := c.Query(ctx, relayAddr, "team/beta", "demo"); err != nil || len(other) != 0 {
		t.Fatalf("wrong scope: %d records, err %v", len(other), err)
	}
	if other, err := c.Query(ctx, relayAddr, "team/alpha", "other"); err != nil || len(other) != 0 {
		t.Fatalf("wrong name: %d records, err %v", len(other), err)
	}
}

func TestClientRefusesBadInput(t *testing.T) {
	relayAddr := testRelay(t)
	c, _ := testClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// A registration the relay could not hold is refused by the client before
	// it reaches the wire.
	if err := c.Register(ctx, relayAddr, rendezvous.Registration{
		Name: "demo", TTL: time.Second, Record: []byte("blob"),
	}); err == nil {
		t.Fatal("a TTL below the minimum was registered")
	}
	if err := c.Register(ctx, relayAddr, rendezvous.Registration{
		Name: "demo", TTL: time.Hour, Record: make([]byte, rendezvous.MaxRecordSize+1),
	}); err == nil {
		t.Fatal("an oversize record was registered")
	}

	// A relay address that names no PeerID is refused: a relay is DECLARED,
	// so its identity is part of the declaration (ADR 0061 decision 6).
	if err := c.Register(ctx, "/ip4/127.0.0.1/tcp/1", rendezvous.Registration{
		Name: "demo", TTL: time.Hour, Record: []byte("blob"),
	}); err == nil {
		t.Fatal("a relay address with no PeerID was accepted")
	}
	if _, err := c.Query(ctx, "/ip4/127.0.0.1/tcp/1", "", ""); err == nil {
		t.Fatal("a query to an address with no PeerID was accepted")
	}
}

func TestNewClientRefusesANilHost(t *testing.T) {
	if _, err := p2p.NewClient(nil); err == nil {
		t.Fatal("a client with no host was built")
	}
	h := testHost(t)
	// The timeout option is honoured, and a nil logger is discarded rather
	// than panicking on the first report.
	tuned, err := p2p.NewClient(h, p2p.WithClientTimeout(3*time.Second), p2p.WithClientLogger(nil))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if got := tuned.Timeout(); got != 3*time.Second {
		t.Fatalf("timeout = %s, want 3s", got)
	}
	// A non-positive timeout falls back to the default rather than expiring
	// every round trip at once.
	fallback, err := p2p.NewClient(h, p2p.WithClientTimeout(0))
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	if got := fallback.Timeout(); got != p2p.DefaultClientTimeout {
		t.Fatalf("timeout = %s, want %s", got, p2p.DefaultClientTimeout)
	}
}

// TestPeerIDForMatchesLibp2p pins the stdlib-only PeerID derivation in
// service/rendezvous against libp2p's own: the contract package cannot import
// libp2p (ADR 0004), so this is where the port is checked. If it drifts, every
// record's PeerID binding breaks — which is exactly why the check lives here,
// beside the one package that has both.
func TestPeerIDForMatchesLibp2p(t *testing.T) {
	h := testHost(t)
	pub := h.Peerstore().PubKey(h.ID())
	if pub == nil {
		t.Fatal("the host's public key is not in its peerstore")
	}
	raw, err := pub.Raw()
	if err != nil {
		t.Fatalf("raw key: %v", err)
	}
	derived, err := rendezvous.PeerIDFor(raw)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if derived != h.ID().String() {
		t.Fatalf("rendezvous.PeerIDFor = %s, libp2p says %s", derived, h.ID())
	}
}
