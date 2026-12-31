package p2p

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"

	"github.com/flintwillow-software/opennavi/internal/framing"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file gates the libp2p binding of the unified portal stream (ADR 0072).
// The properties that matter: the binding serves the SAME frames the HTTP
// gateway serves, over a DISTINCT protocol on the navi's ONE host; the
// version preamble is written first and a client refuses a mismatched
// dialect; a credential is required (fail closed) and the same
// portal.Authenticator resolves it; a call is answered by its result,
// correlated by Req; and the live push (deltas, events) flows on the same
// stream. Everything runs over REAL libp2p loopback connections.

// fakeSurface is a stand-in object.Surface, enough to exercise the snapshot,
// a call, and a pushed delta without the navi composition root.
type fakeSurface struct {
	mu     sync.Mutex
	deltas *object.DeltaWindow
}

func newFakeSurface() *fakeSurface {
	f := &fakeSurface{deltas: object.NewDeltaWindow(0)}
	f.deltas.Push(object.Delta{Type: "thought", ID: "t1", Op: object.OpUpdate,
		Fields: map[string]any{"status": "running"}})
	return f
}

func (f *fakeSurface) pushDelta(d object.Delta) { f.deltas.Push(d) }

func (f *fakeSurface) Types() ([]object.Type, error) {
	return []object.Type{
		{Name: "thought", Label: "Thought", ID: "id",
			Fields: []object.Field{{Name: "id", Kind: object.KindString}}},
	}, nil
}

func (f *fakeSurface) List(typeName string, q object.Query) ([]object.Object, string, error) {
	if typeName != "thought" {
		return nil, "", object.ErrUnknownType
	}
	return []object.Object{
		{Type: "thought", ID: "t1", Version: 1, Fields: map[string]any{"id": "t1", "prompt": "hi"}},
	}, "", nil
}

func (f *fakeSurface) Get(typeName, id string) (object.Object, error) {
	return object.Object{Type: typeName, ID: id, Version: 1}, nil
}

func (f *fakeSurface) Detail(string, string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", nil
}

func (f *fakeSurface) Act(typeName, id, action string, args map[string]any) error {
	return nil
}

func (f *fakeSurface) Watch(after int) ([]object.Delta, int, bool, error) {
	deltas, next, lost := f.deltas.ReadAfter(after)
	return deltas, next, lost, nil
}

func (f *fakeSurface) Notify() <-chan struct{} { return f.deltas.Notify() }

// newTestHost builds one libp2p host on loopback with the same transport set
// the navi's peer host uses (QUIC + TCP, no relay).
func newTestHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2p.New(
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.DisableRelay(),
		libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"),
	)
	if err != nil {
		t.Fatalf("build host: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

// newAdapter wires a control portal, a broker, and a fake surface into a
// shared core, then serves it over the p2p binding on h.
func newAdapter(t *testing.T, h host.Host, auth portal.Authenticator) (*Adapter, *fakeSurface, *thought.Queue) {
	t.Helper()
	fake := newFakeSurface()
	q, err := thought.NewQueue(thought.Config{MaxConcurrent: 4, SlotExhaustion: thought.PolicyQueue}, thought.NewMemoryStore())
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	broker := portal.NewBroker()
	q.OnEvent(func(ev thought.Event) { broker.Publish(portal.QueueEvent(ev)) })
	control := portal.NewControl(portal.AllowAll())
	if err := control.Start(context.Background(), portal.Deps{ThoughtSystem: q, Observation: broker}); err != nil {
		t.Fatalf("control start: %v", err)
	}
	core := gateway.NewCore(control, fake, broker, auth, nil)
	a, err := New(h, core)
	if err != nil {
		t.Fatalf("adapter: %v", err)
	}
	a.Start()
	t.Cleanup(a.Stop)
	return a, fake, q
}

// dial opens one portal stream from client to the adapter's host, and returns
// the stream wrapped for framed reads/writes.
func dial(t *testing.T, ctx context.Context, client host.Host, server host.Host) network.Stream {
	t.Helper()
	addr := peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}
	if err := client.Connect(ctx, addr); err != nil {
		t.Fatalf("connect: %v", err)
	}
	s, err := client.NewStream(ctx, server.ID(), ProtocolPortal)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// readFrame reads one portal frame from the stream.
func readFrame(t *testing.T, s network.Stream) portal.Frame {
	t.Helper()
	body, err := framing.Read(s, DefaultMaxFrame)
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	f, err := gateway.DecodeFrame(body)
	if err != nil {
		t.Fatalf("decode frame: %v", err)
	}
	return f
}

// sendAuth writes the auth preamble carrying the credential.
func sendAuth(t *testing.T, s network.Stream, cred portal.Credential) {
	t.Helper()
	blob, err := gateway.CredentialBytes(cred)
	if err != nil {
		t.Fatalf("credential bytes: %v", err)
	}
	if err := writeFrame(s, DefaultMaxFrame, portal.Frame{Kind: portal.FrameAuth, Auth: blob}); err != nil {
		t.Fatalf("write auth: %v", err)
	}
}

// waitFrame reads frames until pred matches, or fails after a deadline.
func waitFrame(t *testing.T, s network.Stream, pred func(portal.Frame) bool) portal.Frame {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f := readFrame(t, s)
		if pred(f) {
			return f
		}
	}
	t.Fatal("timed out waiting for a frame")
	return portal.Frame{}
}

// TestP2PServesTheSameFramesAsHTTP is the slice gate: over a REAL libp2p
// stream the navi writes the version preamble first, then the SAME opening
// snapshot the SSE path writes (descriptors, a page per type, the done
// marker), answers a call with a result correlated by Req, and pushes a live
// delta — all on one stream, over the distinct protocol.
func TestP2PServesTheSameFramesAsHTTP(t *testing.T) {
	server := newTestHost(t)
	client := newTestHost(t)
	a, fake, _ := newAdapter(t, server, portal.AllowAllAuthenticator(principal.MustParse("service:test")))
	_ = a

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s := dial(t, ctx, client, server)

	// 1. The version preamble is written FIRST, before anything else.
	vf := readFrame(t, s)
	if vf.Kind != portal.FrameVersion || vf.Version != portal.StreamVersion {
		t.Fatalf("first frame = %+v, want a version preamble carrying %d", vf, portal.StreamVersion)
	}

	// 2. The client presents a credential.
	sendAuth(t, s, portal.Credential{Scheme: portal.SchemeBearer, Token: "dev"})

	// 3. The opening snapshot: descriptors marked snapshot, a page per type,
	// then the done marker.
	types := waitFrame(t, s, func(f portal.Frame) bool {
		return f.Result != nil && len(f.Result.Types) > 0
	})
	if !types.Result.Snapshot || len(types.Result.Types) != 1 {
		t.Fatalf("snapshot types = %+v, want 1 descriptor marked snapshot", types.Result)
	}
	waitFrame(t, s, func(f portal.Frame) bool {
		return f.Result != nil && f.Result.Type == "thought" && len(f.Result.Objects) == 1
	})
	waitFrame(t, s, func(f portal.Frame) bool { return f.Result != nil && f.Result.SnapshotDone })

	// 4. A call is answered by a result carrying the SAME Req id.
	call := portal.Frame{Kind: portal.FrameCall, Call: &portal.Call{Method: portal.MethodList, Type: "thought", Req: "c1"}}
	if err := writeFrame(s, DefaultMaxFrame, call); err != nil {
		t.Fatalf("write call: %v", err)
	}
	res := waitFrame(t, s, func(f portal.Frame) bool { return f.Result != nil && f.Result.Re == "c1" })
	if len(res.Result.Objects) != 1 || res.Result.Objects[0].ID != "t1" {
		t.Fatalf("call result = %+v, want the thought page", res.Result)
	}

	// 5. A delta pushed after the snapshot is delivered live on the same stream.
	fake.pushDelta(object.Delta{Type: "thought", ID: "t1", Op: object.OpUpdate, Fields: map[string]any{"status": "complete"}})
	df := waitFrame(t, s, func(f portal.Frame) bool { return f.Kind == portal.FrameDelta })
	if df.Delta == nil || df.Delta.ID != "t1" || df.Cursor == 0 {
		t.Fatalf("delta frame = %+v, want the pushed delta with a cursor", df)
	}
}

// TestP2PRefusesAMismatchedVersion is the refusal gate: a client that reads
// the version preamble and does not speak it refuses the stream — the same
// rule the HTTP client follows on a mismatched X-Navi-Stream-Version header.
// The check itself is the core's CheckVersionFrame, exercised directly so the
// gate does not depend on the server ever emitting a wrong version.
func TestP2PRefusesAMismatchedVersion(t *testing.T) {
	ok := gateway.CheckVersionFrame(portal.Frame{Kind: portal.FrameVersion, Version: portal.StreamVersion})
	if ok != nil {
		t.Fatalf("a matching preamble should pass, got %v", ok)
	}
	if err := gateway.CheckVersionFrame(portal.Frame{Kind: portal.FrameVersion, Version: portal.StreamVersion + 1}); err == nil {
		t.Fatal("a mismatched preamble should be refused")
	}
	if err := gateway.CheckVersionFrame(portal.Frame{Kind: portal.FrameCall}); err == nil {
		t.Fatal("a first frame that is not a version preamble should be refused")
	}
}

// TestP2PFailsClosedWithoutACredential pins ADR 0022 decision 8's fail-closed
// default over the p2p binding: a real authenticator refuses a stream that
// presents no credential, and the refusal arrives as an error result frame
// before the stream ends — never a default-open attachment.
func TestP2PFailsClosedWithoutACredential(t *testing.T) {
	server := newTestHost(t)
	client := newTestHost(t)
	// A real authenticator that refuses the zero credential.
	refuse := portal.AuthenticatorFunc(func(_ context.Context, cred portal.Credential) (principal.Ref, error) {
		if cred.Scheme == "" {
			return principal.Ref{}, fmt.Errorf("%w: no credential presented", portal.ErrUnauthenticated)
		}
		return principal.MustParse("service:test"), nil
	})
	newAdapter(t, server, refuse)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s := dial(t, ctx, client, server)

	if vf := readFrame(t, s); vf.Kind != portal.FrameVersion {
		t.Fatalf("first frame = %+v, want a version preamble", vf)
	}
	// Present NO credential: the auth preamble carries an empty credential.
	sendAuth(t, s, portal.Credential{})

	// The refusal is an error result frame, then the stream ends.
	f := waitFrame(t, s, func(f portal.Frame) bool { return f.Result != nil && f.Result.Error != "" })
	if f.Result.Error == "" {
		t.Fatalf("frame = %+v, want a refusal error", f)
	}
	// The stream must not have served the snapshot: the next read should not
	// be a snapshot types frame.
	body, err := framing.Read(s, DefaultMaxFrame)
	if err == nil {
		if nf, derr := gateway.DecodeFrame(body); derr == nil && nf.Result != nil && len(nf.Result.Types) > 0 {
			t.Fatalf("the stream served a snapshot after refusing the credential: %+v", nf)
		}
	}
}

// TestP2PProtocolIsDistinct pins ADR 0072's protocol id and ADR 0042 decision
// 10: the portal stream is its own protocol on the navi's ONE host, distinct
// from the relay-facing protocols, so a handler cannot drift between jobs.
func TestP2PProtocolIsDistinct(t *testing.T) {
	if ProtocolPortal != "/navi/portal/1" {
		t.Fatalf("ProtocolPortal = %q, want /navi/portal/1", ProtocolPortal)
	}
	server := newTestHost(t)
	a, _, _ := newAdapter(t, server, portal.AllowAllAuthenticator(principal.MustParse("service:test")))
	if a.ProtocolID() != ProtocolPortal {
		t.Fatalf("adapter protocol = %q, want %q", a.ProtocolID(), ProtocolPortal)
	}
}

// ── the client half (NAVI-753 stage 4) ──────────────────────────────────

// TestP2PClientDrivesTheAdapter is the client gate: the p2p client dials the
// adapter, reads the version preamble, presents a credential, reads the SAME
// opening snapshot the HTTP client reads, issues Surface calls correlated by
// Req, and sees a live delta — all over one real libp2p stream.
func TestP2PClientDrivesTheAdapter(t *testing.T) {
	server := newTestHost(t)
	clientHost := newTestHost(t)
	_, fake, _ := newAdapter(t, server, portal.AllowAllAuthenticator(principal.MustParse("service:test")))

	c, err := NewClient(clientHost, peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.OpenStream(ctx); err != nil {
		t.Fatalf("OpenStream: %v", err)
	}

	// The opening snapshot filled the descriptor cache.
	types, err := c.Types()
	if err != nil {
		t.Fatalf("Types: %v", err)
	}
	if len(types) != 1 || types[0].Name != "thought" {
		t.Fatalf("types = %+v, want the thought descriptor from the snapshot", types)
	}

	// A Surface call is answered by the result echoing its Req.
	objs, next, err := c.List("thought", object.Query{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objs) != 1 || objs[0].ID != "t1" || next != "" {
		t.Fatalf("List = %+v / %q, want the one thought page", objs, next)
	}

	// A pushed delta reaches the local window, so Watch is a local read.
	fake.pushDelta(object.Delta{Type: "thought", ID: "t1", Op: object.OpUpdate,
		Fields: map[string]any{"status": "complete"}})
	deadline := time.Now().Add(5 * time.Second)
	var got []object.Delta
	for time.Now().Before(deadline) {
		deltas, _, _, err := c.Watch(0)
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		if len(deltas) > 0 {
			got = deltas
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(got) != 1 || got[0].ID != "t1" {
		t.Fatalf("Watch = %+v, want the pushed delta delivered on the stream", got)
	}
}

// TestP2PClientRefusesAMismatchedVersion pins the version rule on the CLIENT
// side: a stream whose preamble carries a dialect the client does not speak is
// refused before anything else is read — the same rule the HTTP client follows
// on a mismatched X-Navi-Stream-Version header.
func TestP2PClientRefusesAMismatchedVersion(t *testing.T) {
	server := newTestHost(t)
	clientHost := newTestHost(t)

	// A bare stream handler that writes a WRONG version preamble and nothing
	// else: the client must refuse rather than read on.
	server.SetStreamHandler(ProtocolPortal, func(s network.Stream) {
		defer s.Close()
		_ = writeFrame(s, DefaultMaxFrame, portal.Frame{Kind: portal.FrameVersion, Version: portal.StreamVersion + 1})
	})

	c, err := NewClient(clientHost, peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = c.OpenStream(ctx)
	if err == nil {
		t.Fatal("a stream in a dialect the client does not speak must be refused")
	}
	if !errors.Is(err, gateway.ErrVersion) {
		t.Fatalf("OpenStream err = %v, want the version refusal", err)
	}
}

// TestP2PClientReportsACredentialRefusal pins that a refusal from the navi
// reaches the caller as an error naming WHY, rather than a bare reset: the
// adapter writes an error result frame before it ends the stream, and the
// client surfaces it from OpenStream.
func TestP2PClientReportsACredentialRefusal(t *testing.T) {
	server := newTestHost(t)
	clientHost := newTestHost(t)
	refuse := portal.AuthenticatorFunc(func(_ context.Context, cred portal.Credential) (principal.Ref, error) {
		if cred.Scheme == "" {
			return principal.Ref{}, fmt.Errorf("%w: no credential presented", portal.ErrUnauthenticated)
		}
		return principal.MustParse("service:test"), nil
	})
	newAdapter(t, server, refuse)

	c, err := NewClient(clientHost, peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = c.OpenStream(ctx)
	if err == nil {
		t.Fatal("a refused attachment must not open the stream")
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Fatalf("OpenStream err = %v, want the navi's refusal reason", err)
	}
}

// TestP2PClientPresentsTheCredentialFunc pins the credential path: a
// CredentialFunc is asked once per attachment and its credential is what rides
// the auth preamble — so a hub can present its operator default_credential on
// the p2p dial exactly as it does over HTTP (ADR 0072 decision 6).
func TestP2PClientPresentsTheCredentialFunc(t *testing.T) {
	server := newTestHost(t)
	clientHost := newTestHost(t)
	var seen []portal.Credential
	auth := portal.AuthenticatorFunc(func(_ context.Context, cred portal.Credential) (principal.Ref, error) {
		seen = append(seen, cred)
		if cred.Scheme != portal.SchemeBearer || cred.Token != "op-token" {
			return principal.Ref{}, fmt.Errorf("%w: want the operator bearer", portal.ErrUnauthenticated)
		}
		return principal.MustParse("user:operator"), nil
	})
	newAdapter(t, server, auth)

	called := 0
	present := func(time.Time) (portal.Credential, error) {
		called++
		return portal.Credential{Scheme: portal.SchemeBearer, Token: "op-token"}, nil
	}
	c, err := NewClient(clientHost, peer.AddrInfo{ID: server.ID(), Addrs: server.Addrs()}, present)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := c.OpenStream(ctx); err != nil {
		t.Fatalf("OpenStream with the operator credential: %v", err)
	}
	if called != 1 {
		t.Fatalf("the credential func was asked %d times, want once per attachment", called)
	}
	if len(seen) != 1 || seen[0].Token != "op-token" {
		t.Fatalf("the navi saw %+v, want the presented operator credential", seen)
	}
}
