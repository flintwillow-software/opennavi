// Package p2p is the libp2p binding of the unified portal stream (ADR 0072):
// it accepts an inbound stream speaking ProtocolPortal and serves it with the
// SAME frames the HTTP gateway serves, through the SAME transport-neutral
// core (portal/gateway.Core). A navi is therefore drivable over HTTP and over
// libp2p, and the two bindings cannot drift into two dialects — they are one
// implementation with two transports.
//
// It is deliberately a SEPARATE package from portal/ and portal/gateway/.
// Those are stdlib-only and must stay so (ADR 0004, ADR 0032 decision 3): the
// portal contract and the serving core are transport-neutral, and importing
// libp2p here keeps it out of that closure. The libp2p side lives here and
// speaks to the core through gateway.Core, which names bytes and nothing
// else.
//
// It does NOT import navi (the service/p2p precedent): the adapter bridges a
// libp2p stream and the serving core, and the navi composes it.
//
// The protocol id is /navi/portal/1, the navi's OWN stream namespace (the
// precedent is navi's ProtocolDeliver=/navi/deliver/1). It is deliberately
// NOT under /opennavi/service/, which is the provider↔consumer service
// protocol: a second id under that prefix would read as the same protocol at
// another version. The frame DIALECT is versioned by portal.StreamVersion,
// carried in a FrameVersion preamble frame (a stream has no headers), not by
// the protocol id — the same rule the HTTP binding follows with the
// X-Navi-Stream-Version header.
package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/flintwillow-software/opennavi/internal/framing"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
)

// ProtocolPortal is the libp2p protocol a navi serves its portal on: one
// bidirectional stream per portal, carrying the unified portal frames
// (ADR 0019, ADR 0072). It is the navi's own namespace, distinct from the
// relay-facing presence/mailbox/service protocols and from the peer
// delivery protocol, so a stream handler cannot drift between jobs and a
// relay cannot mistake portal traffic for presence traffic (ADR 0042
// decision 10).
const ProtocolPortal = protocol.ID("/navi/portal/1")

// DefaultMaxFrame bounds one frame's body. It is larger than the HTTP call
// bound because a frame may carry a snapshot page or a batch of deltas; a
// header naming more than this is refused before allocation.
const DefaultMaxFrame = 8 << 20 // 8 MiB

// DefaultIdleTimeout bounds how long a portal stream may sit with no read AND
// no write before the adapter closes it. It is generous because a portal
// stream is long-lived by design (ADR 0019 decision 2) — a quiet navi sends
// nothing — and it exists only to bound a stalled or hostile peer's hold on a
// stream, not to cut off a live-but-idle attachment. The deadline is
// refreshed on every frame read or written.
const DefaultIdleTimeout = 10 * time.Minute

// DefaultTransport and DefaultChannel label how a p2p portal stream arrived
// (ADR 0021 decision 9, ADR 0072 decision 8). They are the BINDING's own
// labels — "libp2p" is distinct from the HTTP gateway's "http", so a policy
// scoped to a transport can tell the two bindings apart — and they are
// exported because the navi composes this binding's identity seam with them:
// one label must name one path, and a second, drifting copy in the composition
// root would be a second answer.
const (
	DefaultTransport = "libp2p"
	DefaultChannel   = "api"
)

// RequestContext is the transport facts of an inbound stream: who the navi
// sees at the other end and how the stream arrived. It is the seam stage 3
// plugs the identity binding and the relay gate into (see Verifier).
type RequestContext struct {
	// RemotePeer is the transport-authenticated peer the stream arrived from
	// (s.Conn().RemotePeer()). On a DIRECT dial this is the client; on a
	// RELAYED dial it is the relay.
	RemotePeer peer.ID
	// RemoteMultiaddr is the connection's remote multiaddress. A
	// /p2p-circuit hop means the stream arrived over a relay.
	RemoteMultiaddr string
	// Relayed reports whether the connection rides a circuit-relay hop
	// (RemoteMultiaddr contains /p2p-circuit).
	Relayed bool
}

// Acceptor is the COARSE gate on an inbound stream: it is handed the
// transport facts BEFORE the credential is read, and a refusal ends the
// stream there (ADR 0072 decision 10). It exists so a peer the navi has not
// allowed — a relay it never declared, whose transport identity the navi
// would otherwise accept as the client's — is refused before the navi does
// any credential work at all. A nil Acceptor accepts every stream, which is
// the transport binding's own default: deciding who is allowed is the navi's
// business, not the adapter's.
type Acceptor func(rc RequestContext) error

// Verifier resolves an inbound stream's credential and transport facts to an
// authorized portal.Actor. It is the ONE place a p2p stream's identity is
// decided, and it is the seam stage 3 fills:
//
//   - the PeerID binding (ADR 0031 decision 2): on a DIRECT dial, require the
//     credential's principal's PeerID to equal RequestContext.RemotePeer —
//     strictly stronger than HTTP, where no such cross-check exists;
//   - the declared-relay gate (ADR 0042 decision 5): refuse a stream whose
//     remote peer is a relay the navi has not declared and trusted, BEFORE
//     the credential is read — a relay the navi has not allowed must not
//     become a transparent conduit to its portal;
//   - the fine gate: verify and authorize the requester's principal exactly
//     as the HTTP gateway does.
//
// This binding supplies a CredentialVerifier, which performs the credential
// path (the same portal.Authenticator and the same attachment authorization
// as HTTP) and nothing else. Stage 3 replaces it with a navi-side verifier
// that adds the two checks above; nothing else in this package changes.
type Verifier func(ctx context.Context, cred portal.Credential, rc RequestContext) (portal.Actor, error)

// CredentialVerifier is the stage-2 Verifier: it resolves the credential
// through the core's authenticator and authorizes the attachment, exactly as
// the HTTP binding does (ADR 0022 decision 8), and treats the transport facts
// as conditions on the request rather than identity — the RequestInfo
// transport label is the binding's ("libp2p") and the remote address is the
// peer's multiaddr (ADR 0021 decision 9). It does NOT yet perform the PeerID
// cross-check or the declared-relay gate; those are stage 3.
func CredentialVerifier(core *gateway.Core, transport, channel string) Verifier {
	return func(ctx context.Context, cred portal.Credential, rc RequestContext) (portal.Actor, error) {
		return core.Attach(ctx, cred, transport, channel, rc.RemoteMultiaddr, time.Now().UTC())
	}
}

// Adapter serves a navi's portal over libp2p. Build with New, then Start it on
// a host.
type Adapter struct {
	h         host.Host
	core      *gateway.Core
	accept    Acceptor
	verify    Verifier
	transport string
	channel   string
	maxFrame  int
	idle      time.Duration
	log       *slog.Logger
	started   bool
}

// Option configures an Adapter.
type Option func(*Adapter)

// WithVerifier sets the identity seam (see Verifier). A nil verifier leaves
// the stage-2 credential path in place.
func WithVerifier(v Verifier) Option {
	return func(a *Adapter) {
		if v != nil {
			a.verify = v
		}
	}
}

// WithAcceptor sets the coarse gate (see Acceptor): a refusal ends the stream
// before the credential is read. A nil acceptor leaves the default in place
// (accept, then decide on the credential).
func WithAcceptor(a Acceptor) Option {
	return func(ad *Adapter) {
		if a != nil {
			ad.accept = a
		}
	}
}

// WithBinding labels how this binding's connections arrive (ADR 0021 decision
// 9). It defaults to ("libp2p", "api"); a deployment overrides it only if it
// genuinely names a different path, because the labels are load-bearing.
func WithBinding(transport, channel string) Option {
	return func(a *Adapter) {
		if transport != "" {
			a.transport = transport
		}
		if channel != "" {
			a.channel = channel
		}
	}
}

// WithIdleTimeout sets the idle deadline. A non-positive value uses
// DefaultIdleTimeout.
func WithIdleTimeout(d time.Duration) Option {
	return func(a *Adapter) { a.idle = d }
}

// WithMaxFrame sets the frame body bound. A non-positive value uses
// DefaultMaxFrame.
func WithMaxFrame(n int) Option {
	return func(a *Adapter) { a.maxFrame = n }
}

// WithLogger sets the logger a failed stream is reported on. A nil logger is
// discarded.
func WithLogger(l *slog.Logger) Option {
	return func(a *Adapter) { a.log = l }
}

// New builds an adapter that serves core on h over ProtocolPortal. It fails
// rather than deferring the error to the first connection: a nil host or a
// nil core is a wiring mistake.
func New(h host.Host, core *gateway.Core, opts ...Option) (*Adapter, error) {
	if h == nil {
		return nil, fmt.Errorf("portal/p2p: a libp2p host is required")
	}
	if core == nil {
		return nil, fmt.Errorf("portal/p2p: a serving core is required")
	}
	a := &Adapter{
		h:         h,
		core:      core,
		transport: DefaultTransport,
		channel:   DefaultChannel,
		maxFrame:  DefaultMaxFrame,
		idle:      DefaultIdleTimeout,
	}
	for _, opt := range opts {
		opt(a)
	}
	if a.idle <= 0 {
		a.idle = DefaultIdleTimeout
	}
	if a.maxFrame <= 0 {
		a.maxFrame = DefaultMaxFrame
	}
	if a.verify == nil {
		a.verify = CredentialVerifier(core, a.transport, a.channel)
	}
	if a.log == nil {
		a.log = slog.New(slog.DiscardHandler)
	}
	return a, nil
}

// ProtocolID reports the protocol the adapter serves.
func (a *Adapter) ProtocolID() protocol.ID { return ProtocolPortal }

// Start registers the stream handler. Idempotent-safe to call once.
func (a *Adapter) Start() {
	if a.started {
		return
	}
	a.h.SetStreamHandler(ProtocolPortal, a.handle)
	a.started = true
}

// Stop removes the stream handler. A stream already being served runs to its
// own end; libp2p closes in-flight streams when the host closes.
func (a *Adapter) Stop() {
	if !a.started {
		return
	}
	a.h.RemoveStreamHandler(ProtocolPortal)
	a.started = false
}

// handle is the stream handler: it serves one portal stream to its end and
// closes it.
func (a *Adapter) handle(s network.Stream) {
	defer s.Close()
	if err := a.serve(s); err != nil && !isCleanEnd(err) {
		a.log.Warn("portal/p2p: stream ended with an error",
			"peer", s.Conn().RemotePeer().String(), "protocol", string(ProtocolPortal), "err", err)
	}
}

// isCleanEnd reports whether an error is an ordinary end of stream rather
// than a fault worth logging.
func isCleanEnd(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) ||
		errors.Is(err, network.ErrReset) || errors.Is(err, io.ErrClosedPipe)
}

// serve runs one portal stream. The order is forced by the dialect (ADR 0072):
//
//  1. the navi writes a FrameVersion preamble FIRST, so the client refuses a
//     stream it does not understand before reading anything else — the
//     stream's stand-in for the X-Navi-Stream-Version header;
//  2. the client writes a FrameAuth preamble carrying its credential, which
//     the Verifier resolves to a verified actor (fail closed: no credential,
//     or a credential the verifier refuses, ends the stream);
//  3. the navi writes the SAME opening snapshot the SSE path writes, then
//     pushes live deltas and observation events, then results — all through
//     the shared core.
func (a *Adapter) serve(s network.Stream) error {
	ws := &idleStream{Stream: s, idle: a.idle}

	// 1. The version preamble.
	if err := writeFrame(ws, a.maxFrame, gateway.VersionFrame()); err != nil {
		return err
	}

	// 2. The auth preamble. A stream that opens with anything else is treated
	// as presenting NO credential, which the verifier refuses (fail closed).
	rc := RequestContext{
		RemotePeer:      s.Conn().RemotePeer(),
		RemoteMultiaddr: s.Conn().RemoteMultiaddr().String(),
	}
	rc.Relayed = isRelayed(rc.RemoteMultiaddr)

	// 2a. The coarse gate (ADR 0072 decision 10): a stream from a peer the
	// navi has not allowed is refused BEFORE its credential is read, so a
	// relay the navi never declared cannot become a transparent conduit to
	// its portal and cannot even make the navi do credential work. The
	// version preamble has already been written, so the client reads the
	// dialect it is being refused under rather than a bare reset.
	if a.accept != nil {
		if err := a.accept(rc); err != nil {
			_ = writeFrame(ws, a.maxFrame, portal.Frame{
				Kind:   portal.FrameResult,
				Result: &portal.Result{Error: err.Error()},
			})
			return err
		}
	}

	cred, err := a.readCredential(ws)
	if err != nil {
		return err
	}
	actor, err := a.verify(context.Background(), cred, rc)
	if err != nil {
		// A refusal is reported to the client as an error result frame before
		// the stream ends, so a client sees WHY rather than a bare reset. The
		// reason is the verifier's, never a default-open.
		_ = writeFrame(ws, a.maxFrame, portal.Frame{
			Kind:   portal.FrameResult,
			Result: &portal.Result{Error: err.Error()},
		})
		return err
	}

	// 3. The opening snapshot, then the live loop. The delta cursor is
	// captured BEFORE the snapshot pages are read, so a change during the
	// snapshot is replayed as a delta rather than lost (the SSE path does the
	// same).
	deltaCursor := a.deltaCursor(actor)
	if err := a.writeSnapshot(ws, actor); err != nil {
		return err
	}
	return a.loop(ws, actor, deltaCursor)
}

// readCredential reads the auth preamble frame and decodes its credential. A
// frame that is not a FrameAuth yields the zero credential (no credential
// presented), so the verifier — not this binding — decides what that means
// (fail closed).
//
// The credential's signature covers a canonical message (ADR 0072 decision 7):
// the stream has no method or path, so the verb names what the frame is
// ("attach") and the client's timestamp bounds replay exactly as it does over
// HTTP. It is deliberately NOT a digest of the auth frame, because the
// credential rides INSIDE that frame — a signature over the bytes that carry
// it would be circular and could never verify (ADR 0073). A client signs each
// CALL's frame over the frame's own bytes with the verb "call", which is
// possible precisely because a call frame carries no credential.
func (a *Adapter) readCredential(ws network.Stream) (portal.Credential, error) {
	body, err := framing.Read(ws, a.maxFrame)
	if err != nil {
		return portal.Credential{}, err
	}
	if body == nil {
		return portal.Credential{}, nil
	}
	f, err := gateway.DecodeFrame(body)
	if err != nil {
		return portal.Credential{}, err
	}
	if f.Kind != portal.FrameAuth || f.Auth == nil {
		// Not an auth preamble: no credential. The verifier refuses it unless
		// it deliberately allows anonymous attachments.
		return portal.Credential{}, nil
	}
	return gateway.CredentialFromBytes(f.Auth, func(signedAt int64) []byte {
		return gateway.CanonicalStreamAuth(signedAt)
	}, time.Now())
}

// writeSnapshot writes the opening snapshot the shared core produces, frame
// by frame. A fresh stream always opens with the snapshot; a client that
// wants to resume sends a Watch call with its cursor.
func (a *Adapter) writeSnapshot(ws network.Stream, actor portal.Actor) error {
	for _, f := range a.core.Snapshot(actor) {
		if err := writeFrame(ws, a.maxFrame, f); err != nil {
			return err
		}
	}
	return nil
}

// deltaCursor captures the surface's delta cursor before the snapshot pages
// are read, so a change during the snapshot is replayed as a delta rather
// than lost. A surface that cannot be read leaves it at zero.
func (a *Adapter) deltaCursor(actor portal.Actor) int {
	if a.core.HasObjects() {
		if _, next, _, err := a.core.SurfaceFor(actor).Watch(0); err == nil {
			return next
		}
	}
	return 0
}

// loop is the stream's main writer: it reads calls in one goroutine, pushes
// deltas and observation events, and writes each call's result back on this
// one goroutine (so writes are serialized). Concurrent calls are dispatched
// concurrently and their results funnel back here, correlated by the call's
// Req id (ADR 0072).
func (a *Adapter) loop(ws network.Stream, actor portal.Actor, deltaCursor int) error {
	calls := make(chan portal.Frame, 16)
	results := make(chan portal.Frame, 16)
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }
	defer finish()

	// Reader: read call frames until the stream ends.
	go func() {
		defer close(calls)
		for {
			body, err := framing.Read(ws, a.maxFrame)
			if err != nil {
				finish()
				return
			}
			if body == nil {
				continue
			}
			f, err := gateway.DecodeFrame(body)
			if err != nil {
				finish()
				return
			}
			if f.Kind != portal.FrameCall || f.Call == nil {
				// Unknown or downstream frames are ignored on the upstream
				// path: the dialect is fixed, so a stray frame cannot widen it.
				continue
			}
			select {
			case calls <- f:
			case <-done:
				return
			}
		}
	}()

	// Dispatcher: run each call and funnel its result to the writer.
	go func() {
		for f := range calls {
			go func(f portal.Frame) {
				res := a.core.Dispatch(actor, f.Call)
				select {
				case results <- portal.Frame{Kind: portal.FrameResult, Result: &res}:
				case <-done:
				}
			}(f)
		}
	}()

	obsCursor := 0
	for {
		surfaceCh, obsCh := a.core.Notify()
		if !a.core.Flush(&deltaCursor, &obsCursor, func(f portal.Frame) bool {
			return writeFrame(ws, a.maxFrame, f) == nil
		}) {
			return nil
		}
		select {
		case <-done:
			return nil
		case f := <-results:
			if err := writeFrame(ws, a.maxFrame, f); err != nil {
				return err
			}
		case <-surfaceCh:
		case <-obsCh:
		}
	}
}
func writeFrame(w io.Writer, max int, f portal.Frame) error {
	body, err := gateway.EncodeFrame(f)
	if err != nil {
		return err
	}
	return framing.Write(w, body)
}

// isRelayed reports whether a remote multiaddress rides a circuit-relay hop.
func isRelayed(addr string) bool {
	return contains(addr, "/p2p-circuit")
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// idleStream wraps a libp2p stream so the deadline is refreshed on every read
// and write: a live stream never trips it, and a stalled one always does.
type idleStream struct {
	network.Stream
	idle time.Duration
}

// Read refreshes the read deadline, then reads.
func (s *idleStream) Read(p []byte) (int, error) {
	_ = s.Stream.SetReadDeadline(time.Now().Add(s.idle))
	return s.Stream.Read(p)
}

// Write refreshes the write deadline, then writes.
func (s *idleStream) Write(p []byte) (int, error) {
	_ = s.Stream.SetWriteDeadline(time.Now().Add(s.idle))
	return s.Stream.Write(p)
}

// compile-time checks: the adapter's bridge is exactly an io.ReadWriter.
var (
	_ io.ReadWriter = (*idleStream)(nil)
	_ io.ReadWriter = (network.Stream)(nil)
)
