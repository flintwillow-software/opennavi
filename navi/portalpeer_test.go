package navi

import (
	"context"
	"crypto/ed25519"
	"path/filepath"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	"github.com/multiformats/go-multiaddr"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/framing"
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

// --- NAVI-753 stage 3: the identity seam -------------------------------

// newClientHostFromIdentity builds a loopback host whose libp2p PeerID
// derives from id's Ed25519 key — the identity a navi's PeerID binding checks
// against (ADR 0031 decision 2).
func newClientHostFromIdentity(t *testing.T, id *Identity) host.Host {
	t.Helper()
	key, err := crypto.UnmarshalEd25519PrivateKey(id.priv)
	if err != nil {
		t.Fatalf("client key: %v", err)
	}
	h, err := libp2p.New(
		libp2p.Identity(key),
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.DisableRelay(),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("build client host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// startP2PPortalNavi builds and serves a navi whose portal is served over
// p2p, with the given principal pinned in its trust store and granted the
// attach/read capabilities. It returns the navi and its host PeerID.
func startP2PPortalNavi(t *testing.T, hubRef principal.Ref, hubPub ed25519.PublicKey) *Navi {
	t.Helper()
	key, err := NewEd25519Key("hub-key", hubPub)
	if err != nil {
		t.Fatalf("hub key: %v", err)
	}
	who, err := NewPrincipal(hubRef, key)
	if err != nil {
		t.Fatalf("hub principal: %v", err)
	}
	compiled, err := NewPrincipals(who)
	if err != nil {
		t.Fatalf("principals: %v", err)
	}
	n := mockNavi(t, llm.NewMockProvider(streamEvents("pong")),
		WithPlanCloseCheck(false),
		WithIdentity(filepath.Join(t.TempDir(), "navi.pem")),
		WithPeerHost("/ip4/127.0.0.1/tcp/0"),
		WithTrustSource(compiled),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:cli")),
		WithPortal("127.0.0.1:0", WithPortalPeer()),
	)
	role, err := NewRole("hub", TrustPolicy{Principals: []principal.Ref{hubRef}},
		CapabilitySet{Allow: []Grant{When(Connect()), When(Read(TypeThought))}})
	if err != nil {
		t.Fatalf("role: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("roles: %v", err)
	}
	enqueueThought(t, n, "t1", time.Now().UTC())
	cancel, done := startServing(t, n)
	t.Cleanup(func() { stopServing(t, cancel, done) })
	// The navi's own host comes up during serve; wait for it to be listening.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(n.PeerHostAddrs()) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(n.PeerHostAddrs()) == 0 {
		t.Fatal("the navi's peer host is not listening")
	}
	return n
}

// dialPortal opens a portal stream from client to n's host.
func dialPortal(t *testing.T, ctx context.Context, client host.Host, n *Navi) network.Stream {
	t.Helper()
	peerID, err := peer.Decode(n.PeerHostID())
	if err != nil {
		t.Fatalf("decode PeerID: %v", err)
	}
	if err := client.Connect(ctx, peer.AddrInfo{ID: peerID, Addrs: hostAddrs(t, n.PeerHostAddrs())}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := client.NewStream(ctx, peerID, p2p.ProtocolPortal)
	if err != nil {
		t.Fatalf("open portal stream: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestP2PPortalAcceptsTheOperatorCredential is the stage-3 FINE-gate gate: a
// p2p portal client that presents a valid Ed25519 credential — the operator's
// default_credential — is authenticated by the SAME path HTTP uses and
// authorized by the SAME compiled policy, and the PeerID cross-check passes
// because the client connected as the principal its credential names.
func TestP2PPortalAcceptsTheOperatorCredential(t *testing.T) {
	hubID := peerIdentity(t, "hub-operator")
	hubRef := principal.MustParse("navi:hub-operator")
	n := startP2PPortalNavi(t, hubRef, hubID.PublicKey())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := newClientHostFromIdentity(t, hubID)
	s := dialPortal(t, ctx, client, n)

	// The version preamble, then the credential, then the SAME snapshot the
	// HTTP path serves.
	vf := readPortalFrame(t, s)
	if vf.Kind != portal.FrameVersion || vf.Version != portal.StreamVersion {
		t.Fatalf("first frame = %+v, want a version preamble", vf)
	}
	cred := gateway.SignStream(hubRef, "hub-key", hubID.priv, "attach", time.Now().Unix(), nil)
	blob, err := gateway.CredentialBytes(cred)
	if err != nil {
		t.Fatalf("credential bytes: %v", err)
	}
	if err := writePortalFrame(s, portal.Frame{Kind: portal.FrameAuth, Auth: blob}); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	types := waitPortalFrame(t, s, func(f portal.Frame) bool {
		return f.Result != nil && (len(f.Result.Types) > 0 || f.Result.Error != "")
	})
	if types.Result.Error != "" {
		t.Fatalf("a valid operator credential was refused: %s", types.Result.Error)
	}
	waitPortalFrame(t, s, func(f portal.Frame) bool { return f.Result != nil && f.Result.SnapshotDone })
}

// TestP2PPortalRefusesAMismatchedPeerID is the stage-3 STRICTLY-STRONGER gate:
// a credential for a pinned principal presented from a host whose PeerID does
// not derive from that principal's key is refused — a check HTTP has no way to
// make.
func TestP2PPortalRefusesAMismatchedPeerID(t *testing.T) {
	hubID := peerIdentity(t, "hub-operator")
	hubRef := principal.MustParse("navi:hub-operator")
	n := startP2PPortalNavi(t, hubRef, hubID.PublicKey())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// A DIFFERENT host: its PeerID is not the hub principal's.
	client := newLoopbackHost(t)
	s := dialPortal(t, ctx, client, n)

	if vf := readPortalFrame(t, s); vf.Kind != portal.FrameVersion {
		t.Fatalf("first frame = %+v, want a version preamble", vf)
	}
	// The credential NAMES the pinned principal (so its signature verifies),
	// but the connection is from another PeerID.
	cred := gateway.SignStream(hubRef, "hub-key", hubID.priv, "attach", time.Now().Unix(), nil)
	blob, err := gateway.CredentialBytes(cred)
	if err != nil {
		t.Fatalf("credential bytes: %v", err)
	}
	if err := writePortalFrame(s, portal.Frame{Kind: portal.FrameAuth, Auth: blob}); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	f := waitPortalFrame(t, s, func(f portal.Frame) bool {
		return f.Result != nil && (len(f.Result.Types) > 0 || f.Result.Error != "")
	})
	if f.Result.Error == "" {
		t.Fatal("a credential for a principal whose PeerID does not match the connection must be refused")
	}
	if len(f.Result.Types) > 0 {
		t.Fatalf("the stream served a snapshot despite the PeerID mismatch: %+v", f.Result)
	}
}

// TestP2PPortalRefusesAnUnauthenticatedClient pins the fail-closed default
// over the navi's own composition: a stream that presents no credential is
// refused by the SAME authenticator the HTTP gateway uses.
func TestP2PPortalRefusesAnUnauthenticatedClient(t *testing.T) {
	hubID := peerIdentity(t, "hub-operator")
	hubRef := principal.MustParse("navi:hub-operator")
	n := startP2PPortalNavi(t, hubRef, hubID.PublicKey())

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client := newClientHostFromIdentity(t, hubID)
	s := dialPortal(t, ctx, client, n)

	if vf := readPortalFrame(t, s); vf.Kind != portal.FrameVersion {
		t.Fatalf("first frame = %+v, want a version preamble", vf)
	}
	blob, err := gateway.CredentialBytes(portal.Credential{})
	if err != nil {
		t.Fatalf("credential bytes: %v", err)
	}
	if err := writePortalFrame(s, portal.Frame{Kind: portal.FrameAuth, Auth: blob}); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	f := waitPortalFrame(t, s, func(f portal.Frame) bool {
		return f.Result != nil && (len(f.Result.Types) > 0 || f.Result.Error != "")
	})
	if f.Result.Error == "" {
		t.Fatal("a stream presenting no credential must be refused")
	}
}

// TestPortalPeerAcceptorRefusesAnUndeclaredRelay is the stage-3 COARSE gate: a
// relayed stream from a relay the navi did not declare is refused, while one
// from a declared relay and a direct stream both pass.
func TestPortalPeerAcceptorRefusesAnUndeclaredRelay(t *testing.T) {
	relayA, relayB := peerIdentity(t, "relay-a"), peerIdentity(t, "relay-b")
	addr := "/ip4/127.0.0.1/tcp/4001/p2p/" + relayA.PeerID()
	accept := portalPeerAcceptor([]string{addr})

	declaredID, err := peer.Decode(relayA.PeerID())
	if err != nil {
		t.Fatalf("decode relay-a: %v", err)
	}
	otherID, err := peer.Decode(relayB.PeerID())
	if err != nil {
		t.Fatalf("decode relay-b: %v", err)
	}

	if err := accept(p2p.RequestContext{RemotePeer: declaredID, Relayed: true}); err != nil {
		t.Errorf("a declared relay should be allowed, got %v", err)
	}
	if err := accept(p2p.RequestContext{RemotePeer: otherID, Relayed: true}); err == nil {
		t.Error("an undeclared relay must be refused")
	}
	// A direct stream is not a relay question at all.
	if err := accept(p2p.RequestContext{RemotePeer: otherID, Relayed: false}); err != nil {
		t.Errorf("a direct stream should pass the coarse gate, got %v", err)
	}
	// A navi that declares no relay allows no relay.
	none := portalPeerAcceptor(nil)
	if err := none(p2p.RequestContext{RemotePeer: declaredID, Relayed: true}); err == nil {
		t.Error("a navi declaring no relay must refuse every relayed stream")
	}
}

// TestDeclaredRelayPeersIgnoresMalformedAddrs pins that a bad address does not
// silently WIDEN the gate.
func TestDeclaredRelayPeersIgnoresMalformedAddrs(t *testing.T) {
	relay := peerIdentity(t, "relay-a")
	got := declaredRelayPeers([]string{"not-a-multiaddr", "/ip4/127.0.0.1/tcp/4001/p2p/" + relay.PeerID()})
	if len(got) != 1 {
		t.Fatalf("declared relays = %v, want exactly the one well-formed address", got)
	}
	id, _ := peer.Decode(relay.PeerID())
	if _, ok := got[id]; !ok {
		t.Fatalf("the well-formed relay is missing from %v", got)
	}
}

// TestPortalPeerAcceptorOnAChainedPathNamesTheTerminatingRelay pins the
// multi-tier rule the chained-relay work must NOT change (NAVI-754; ADR 0075
// D6): on a path that crosses two tiers the transport identity a navi sees is
// the relay that TERMINATES the hop — the one it reserved with — so declaring
// the UPSTREAM tier is not enough, and declaring the terminating relay is. The
// allowed set is a DECLARATION read from the navi's own composition and never
// from discovery, so a relay a chained assertion was forwarded through can
// never widen it.
func TestPortalPeerAcceptorOnAChainedPathNamesTheTerminatingRelay(t *testing.T) {
	upstream, terminating := peerIdentity(t, "relay-upstream"), peerIdentity(t, "relay-team")
	termID, err := peer.Decode(terminating.PeerID())
	if err != nil {
		t.Fatalf("decode relay-team: %v", err)
	}

	// The navi declares the relay it RESERVES with (the terminating one).
	declared := portalPeerAcceptor([]string{"/ip4/127.0.0.1/tcp/4001/p2p/" + terminating.PeerID()})
	if err := declared(p2p.RequestContext{RemotePeer: termID, Relayed: true}); err != nil {
		t.Errorf("the terminating relay should be allowed, got %v", err)
	}

	// Declaring only the UPSTREAM tier allows nothing: the upstream is not the
	// peer that opens the stop stream, so it is never the identity seen here.
	upstreamOnly := portalPeerAcceptor([]string{"/ip4/127.0.0.1/tcp/4001/p2p/" + upstream.PeerID()})
	if err := upstreamOnly(p2p.RequestContext{RemotePeer: termID, Relayed: true}); err == nil {
		t.Error("declaring the upstream tier must not allow a stream terminated by another relay")
	}
}
