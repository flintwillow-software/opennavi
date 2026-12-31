package navi

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/multiformats/go-multiaddr"

	"github.com/flintwillow-software/opennavi/internal/framing"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/portal/p2p"
	"github.com/flintwillow-software/opennavi/principal"
)

// This file gates the navi-level composition of the p2p portal binding
// (ADR 0072, NAVI-753): a navi that declares WithPortalPeer serves the
// unified portal stream on its OWN peer host — the same host its peer traffic
// speaks on, one PeerID — so a peer that reached the navi by its assertion
// multiaddress can drive it over p2p rather than needing a gateway URL. The
// HTTP binding is unaffected (a navi may serve both).

// TestWithPortalPeerServesOverTheNaviHost is the navi-level gate: the navi
// registers /navi/portal/1 on its one peer host, and a real libp2p client
// reads the version preamble, presents a credential, and receives the opening
// snapshot (the SAME frames the HTTP path serves).
func TestWithPortalPeerServesOverTheNaviHost(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "id.pem")
	n := mockNavi(t, llm.NewMockProvider(streamEvents("pong")),
		WithPlanCloseCheck(false),
		WithIdentity(keyPath),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithPortalAuthenticator(portal.AllowAllAuthenticator(principal.MustParse("navi:mock-navi"))),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:cli")),
		WithPortal("127.0.0.1:0", WithPortalPeer()),
	)
	enqueueThought(t, n, "t1", time.Now().UTC())

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	// The navi's own host and PeerID: the p2p binding speaks on THIS host.
	// The navi's own host comes up during serve; wait for it to be listening.
	var addrs []string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if addrs = n.PeerHostAddrs(); len(addrs) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if len(addrs) == 0 {
		t.Fatal("the navi's peer host is not listening")
	}
	peerID, err := peer.Decode(n.PeerHostID())
	if err != nil {
		t.Fatalf("decode the navi's PeerID: %v", err)
	}

	ctx, cancelDial := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancelDial()
	client := newLoopbackHost(t)
	if err := client.Connect(ctx, peer.AddrInfo{ID: peerID, Addrs: hostAddrs(t, addrs)}); err != nil {
		t.Fatalf("connect to the navi: %v", err)
	}
	s, err := client.NewStream(ctx, peerID, p2p.ProtocolPortal)
	if err != nil {
		t.Fatalf("open the portal stream: %v", err)
	}
	defer s.Close()

	// The version preamble comes first.
	vf := readPortalFrame(t, s)
	if vf.Kind != portal.FrameVersion || vf.Version != portal.StreamVersion {
		t.Fatalf("first frame = %+v, want a version preamble carrying %d", vf, portal.StreamVersion)
	}

	// Present a credential (allow-all resolves it), then read the snapshot.
	blob, err := gateway.CredentialBytes(portal.Credential{Scheme: portal.SchemeBearer, Token: "dev"})
	if err != nil {
		t.Fatalf("credential bytes: %v", err)
	}
	if err := writePortalFrame(s, portal.Frame{Kind: portal.FrameAuth, Auth: blob}); err != nil {
		t.Fatalf("write auth: %v", err)
	}

	types := waitPortalFrame(t, s, func(f portal.Frame) bool {
		return f.Result != nil && len(f.Result.Types) > 0
	})
	var sawThought bool
	for _, ty := range types.Result.Types {
		if ty.Name == TypeThought {
			sawThought = true
		}
	}
	if !sawThought {
		t.Fatalf("the p2p snapshot did not expose the thought type: %+v", types.Result.Types)
	}
	waitPortalFrame(t, s, func(f portal.Frame) bool { return f.Result != nil && f.Result.SnapshotDone })
}

// TestWithPortalPeerRequiresAPeerHost pins the fail-closed composition rule:
// declaring the p2p binding without a peer host fails at Start naming the
// missing declaration, rather than serving nothing silently.
func TestWithPortalPeerRequiresAPeerHost(t *testing.T) {
	n := mockNavi(t, llm.NewMockProvider(streamEvents("pong")),
		WithPlanCloseCheck(false),
		WithPortalAuthenticator(portal.AllowAllAuthenticator(principal.MustParse("navi:mock-navi"))),
		WithPortal("127.0.0.1:0", WithPortalPeer()),
	)
	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	// The portal door failed to start: the navi records it degraded, and the
	// p2p binding was not served (there is no host to speak on).
	for _, h := range n.Health() {
		if h.Name == "portal" && h.State == ConnectorFailed {
			return
		}
	}
	t.Fatal("a portal declaring WithPortalPeer without a peer host must fail to start")
}

// --- helpers -----------------------------------------------------------

func newLoopbackHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.DisableRelay(),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("build loopback host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func hostAddrs(t *testing.T, addrs []string) []multiaddr.Multiaddr {
	t.Helper()
	out := make([]multiaddr.Multiaddr, 0, len(addrs))
	for _, a := range addrs {
		m, err := multiaddr.NewMultiaddr(a)
		if err != nil {
			t.Fatalf("parse multiaddr %q: %v", a, err)
		}
		out = append(out, m)
	}
	return out
}

func readPortalFrame(t *testing.T, s network.Stream) portal.Frame {
	t.Helper()
	body, err := framing.Read(s, p2p.DefaultMaxFrame)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	f, err := gateway.DecodeFrame(body)
	if err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	return f
}

func writePortalFrame(s network.Stream, f portal.Frame) error {
	body, err := gateway.EncodeFrame(f)
	if err != nil {
		return err
	}
	return framing.Write(s, body)
}

func waitPortalFrame(t *testing.T, s network.Stream, pred func(portal.Frame) bool) portal.Frame {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f := readPortalFrame(t, s)
		if pred(f) {
			return f
		}
	}
	t.Fatal("timed out waiting for a portal frame")
	return portal.Frame{}
}
