package service

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	svc "github.com/flintwillow-software/opennavi/service"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// This file is the live client: the transport half of the connector. It is the
// navi-side MIRROR of service/p2p (the server adapter): where the adapter
// bridges an inbound stream to service/server's serving core, this bridges an
// outbound stream from a navi tool to the same wire.
//
// It imports libp2p, and that is why it is a SEPARATE concern from the contract
// packages: connector/ stays implementation-free (ADR 0004), and service/ stays
// stdlib + tool. A connector is an implementation package and may carry a
// transport (connector/discord carries an HTTP client; this one carries a
// libp2p stream).
//
// The client speaks the SAME wire the serving core does (service/wire.go,
// service/call.go): a length-prefixed JSON frame codec with an explicit version
// handshake, and a signed, timestamped call the provider verifies against a key
// it PINS (ADR 0042 decision 2). It re-implements none of that vocabulary — it
// uses service's own constructors and codec — so there is one definition of the
// protocol, not a second one on the client side.

// DefaultIdleTimeout mirrors service/p2p's bound: how long an outbound service
// stream may sit idle before it is closed.
const DefaultIdleTimeout = 30 * time.Second

// defaultCallTimeout bounds one tool call end to end.
const defaultCallTimeout = 60 * time.Second

// client is the live service client an egress handler is handed. It holds the
// caller's identity and the dialled host; it caches nothing the provider
// pinned.
type client struct {
	// host is the navi's libp2p host the outbound stream is opened from. It
	// is the navi's own host (navi/peerhost.go) — the connector reaches the
	// peer network through the navi, never by building a host of its own.
	host host.Host
	// peer is the resolved provider address to dial.
	peer peer.AddrInfo
	// proto is the protocol spoken (always svc.ProtocolID).
	proto protocol.ID
	// ref is the caller's principal reference; it is the call's Caller.
	ref principal.Ref
	// pub is the caller's Ed25519 public key: it is carried in the call and
	// identifies WHICH pinned key verifies it (ADR 0042 decision 2).
	pub ed25519.PublicKey
	// sign signs the call's signing payload (the navi's identity key).
	sign func([]byte) []byte
	// decl is the declaration the navi consumes; the served declaration is
	// verified against it after the handshake (never adopted).
	decl svc.Declaration
	// idle bounds a stalled stream; maxFrame bounds one frame.
	idle     time.Duration
	maxFrame int
	// callTimeout bounds one call end to end.
	callTimeout time.Duration
	// now is the clock, injected so tests control it. Nil = time.Now.
	now func() time.Time
}

// call opens a stream to the provider, performs the version handshake, sends
// the signed call for `operation`, and returns the rendered result.
//
// A call is request/response on a fresh stream: the connector opens one stream
// per call rather than multiplexing calls onto a long-lived stream. That keeps
// the client free of correlation state — a stream carries exactly one call and
// its one answer — which is the shape the serving core already answers (one
// call at a time, in order, per stream), and it means a failed stream fails one
// call rather than a session.
func (c *client) call(ctx context.Context, operation string, args map[string]any) (string, error) {
	if c.host == nil {
		return "", fmt.Errorf("connector/service: %s: no libp2p host", c.decl.ServiceName())
	}
	if err := c.ensureConnected(ctx); err != nil {
		return "", err
	}

	timeout := c.callTimeout
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stream, err := c.host.NewStream(cctx, c.peer.ID, c.proto)
	if err != nil {
		return "", fmt.Errorf("connector/service: %s: open stream: %w", c.decl.ServiceName(), err)
	}
	defer stream.Close()

	// The stream is wrapped so a stalled provider cannot hold a call open
	// forever: the deadline refreshes on every frame (the same discipline
	// service/p2p applies on its side).
	rw := &idleStream{Stream: stream, idle: c.idle}

	if err := c.handshake(rw); err != nil {
		return "", err
	}
	return c.exchange(rw, operation, args)
}

// ensureConnected dials the provider when not already connected. A libp2p host
// keeps the connection once made, so a second call reuses it.
func (c *client) ensureConnected(ctx context.Context) error {
	if c.host.Network().Connectedness(c.peer.ID) == network.Connected {
		return nil
	}
	if err := c.host.Connect(ctx, c.peer); err != nil {
		return fmt.Errorf("connector/service: %s: dial %s: %w", c.decl.ServiceName(), c.peer.ID, err)
	}
	return nil
}

// handshake performs the explicit version negotiation: send a hello naming the
// wire version this client speaks, and read the welcome carrying the served
// declaration — or an error frame refusing the version (ADR 0032 open Q2). The
// served declaration is then verified against the one the navi DECLARED: the
// handshake only confirms the contract still holds, it never adopts an
// operation the navi did not declare (ADR 0006/0013).
func (c *client) handshake(rw *idleStream) error {
	if err := svc.WriteFrame(rw, &svc.Frame{
		Version: svc.WireVersion,
		Type:    svc.FrameHello,
	}, c.maxFrame); err != nil {
		return fmt.Errorf("connector/service: %s: send hello: %w", c.decl.ServiceName(), err)
	}
	frame, err := svc.ReadFrame(rw, c.maxFrame)
	if err != nil {
		return fmt.Errorf("connector/service: %s: read welcome: %w", c.decl.ServiceName(), err)
	}
	if frame.Type == svc.FrameError {
		return fmt.Errorf("connector/service: %s: handshake refused: %s (%w)",
			c.decl.ServiceName(), frame.Error, svc.ErrVersionUnsupported)
	}
	if frame.Type != svc.FrameWelcome || frame.Declaration == nil {
		return fmt.Errorf("connector/service: %s: %w: expected a welcome, got %q",
			c.decl.ServiceName(), svc.ErrMalformedFrame, frame.Type)
	}
	return verifyServedDeclaration(c.decl, *frame.Declaration)
}

// exchange sends the signed call and reads its answer.
func (c *client) exchange(rw *idleStream, operation string, args map[string]any) (string, error) {
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	call, err := svc.NewCall(c.ref, c.decl.ServiceName(), operation, args, now())
	if err != nil {
		return "", fmt.Errorf("connector/service: %s: %w", c.decl.ServiceName(), err)
	}
	// Sign exactly as service.SignCall does — the canonical encoding plus the
	// caller's carried key, signed by the caller's principal key — but through
	// the Identity seam, which exposes Sign rather than the private key
	// (navi.Identity holds the private half; the connector never sees it).
	call.CallerKey = append(ed25519.PublicKey(nil), c.pub...)
	payload, err := svc.SigningPayload(call)
	if err != nil {
		return "", fmt.Errorf("connector/service: %s: encode call: %w", c.decl.ServiceName(), err)
	}
	call.Sig = c.sign(payload)

	if err := svc.WriteFrame(rw, &svc.Frame{
		Version: svc.WireVersion,
		Type:    svc.FrameCall,
		Call:    call,
	}, c.maxFrame); err != nil {
		return "", fmt.Errorf("connector/service: %s: send call: %w", c.decl.ServiceName(), err)
	}

	frame, err := svc.ReadFrame(rw, c.maxFrame)
	if err != nil {
		return "", fmt.Errorf("connector/service: %s: read answer: %w", c.decl.ServiceName(), err)
	}
	switch frame.Type {
	case svc.FrameResult:
		if frame.Re != "" && frame.Re != call.ID {
			return "", fmt.Errorf("connector/service: %s: answer for %q does not match call %q",
				c.decl.ServiceName(), frame.Re, call.ID)
		}
		return frame.Result, nil
	case svc.FrameError:
		return "", fmt.Errorf("connector/service: %s: %s: %w",
			c.decl.ServiceName(), frame.Error, errorForCode(frame.Code))
	default:
		return "", fmt.Errorf("connector/service: %s: %w: expected a result, got %q",
			c.decl.ServiceName(), svc.ErrMalformedFrame, frame.Type)
	}
}

// verifyServedDeclaration confirms the provider still serves the contract the
// navi declared: the same service name and, for every declared operation, an
// operation of the same name whose tool name, declared KIND and argument schema
// are unchanged. The kind is checked because it is what the welcome DECLARES
// (ADR 0063 decision 1): a provider that quietly turned a request/response
// operation into a stream (or back) has changed the contract, and the navi
// learns it at Start rather than from a frame it did not expect.
// A provider that has dropped or renamed an operation fails here, at Start,
// rather than at the first call — and an operation the navi did NOT declare is
// ignored: the handshake verifies, it never widens (ADR 0032 decision 8).
func verifyServedDeclaration(declared, served svc.Declaration) error {
	if declared.ServiceName() != served.ServiceName() {
		return fmt.Errorf("connector/service: served service %q, declared %q",
			served.ServiceName(), declared.ServiceName())
	}
	for _, op := range declared.Operations {
		servedOp, ok := served.Operation(op.Name)
		if !ok {
			return fmt.Errorf("connector/service: %s: served declaration is missing declared operation %q",
				declared.ServiceName(), op.Name)
		}
		if servedOp.Def.Name != op.Def.Name {
			return fmt.Errorf("connector/service: %s: operation %q tool name changed: served %q, declared %q",
				declared.ServiceName(), op.Name, servedOp.Def.Name, op.Def.Name)
		}
		if servedOp.Kind != op.Kind {
			return fmt.Errorf("connector/service: %s: operation %q declared kind changed: served %q, declared %q",
				declared.ServiceName(), op.Name, servedOp.Kind, op.Kind)
		}
		if string(servedOp.Def.InputSchema.Raw()) != string(op.Def.InputSchema.Raw()) {
			return fmt.Errorf("connector/service: %s: operation %q argument schema changed since it was declared",
				declared.ServiceName(), op.Name)
		}
	}
	return nil
}

// errorForCode maps an error frame's machine-readable code back to the service
// package's sentinel, so a caller can test a refusal with errors.Is rather than
// by string. An unknown code is a malformed frame.
func errorForCode(code string) error {
	switch code {
	case svc.CodeVersion:
		return svc.ErrVersionUnsupported
	case svc.CodeUnknownOperation:
		return svc.ErrUnknownOperation
	case svc.CodeUnverified:
		return svc.ErrCallerUnverified
	case svc.CodeExpired:
		return svc.ErrCallExpired
	case svc.CodeRefused:
		return svc.ErrCallerRefused
	case svc.CodeMalformed:
		return svc.ErrMalformedFrame
	case svc.CodeTooLarge:
		return svc.ErrFrameTooLarge
	default:
		return svc.ErrMalformedFrame
	}
}

// resolvePeer turns a configured provider address into a dialable AddrInfo.
// The address is either a full multiaddr naming its PeerID
// ("/ip4/…/udp/4001/quic-v1/p2p/<peerid>") or a bare peer id string. A bare
// peer id has no transport address, so it is dialable only once the host has
// learned one (through discovery or a prior connection); resolving it here is
// still useful — the ID is the trust fact the connection is made against.
func resolvePeer(addr string) (peer.AddrInfo, error) {
	if ai, err := peer.AddrInfoFromString(addr); err == nil {
		return *ai, nil
	}
	if id, err := peer.Decode(addr); err == nil {
		return peer.AddrInfo{ID: id}, nil
	}
	return peer.AddrInfo{}, fmt.Errorf("connector/service: provider address %q is neither a multiaddr nor a peer id", addr)
}

// idleStream wraps a libp2p stream so the deadline is refreshed on every read
// and write: a live call never trips it, and an idle or stalled one always
// does. It implements only io.ReadWriter — the codec needs nothing else.
type idleStream struct {
	network.Stream
	idle time.Duration
}

// Read refreshes the read deadline, then reads.
func (s *idleStream) Read(p []byte) (int, error) {
	if s.idle > 0 {
		_ = s.Stream.SetReadDeadline(time.Now().Add(s.idle))
	}
	return s.Stream.Read(p)
}

// Write refreshes the write deadline, then writes.
func (s *idleStream) Write(p []byte) (int, error) {
	if s.idle > 0 {
		_ = s.Stream.SetWriteDeadline(time.Now().Add(s.idle))
	}
	return s.Stream.Write(p)
}

// compile-time checks: the client's bridge is exactly an io.ReadWriter.
var (
	_ io.ReadWriter = (*idleStream)(nil)
	_ io.ReadWriter = (network.Stream)(nil)
)

// probe connects to the provider, negotiates the version, and verifies the
// served declaration — the whole of a call except sending one. Start runs it
// so an unreachable provider or a changed contract is a Start failure, not a
// mid-task surprise.
func (c *client) probe(ctx context.Context) error {
	if c.host == nil {
		return fmt.Errorf("connector/service: %s: no libp2p host", c.decl.ServiceName())
	}
	timeout := c.callTimeout
	if timeout <= 0 {
		timeout = defaultCallTimeout
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := c.ensureConnected(pctx); err != nil {
		return err
	}
	stream, err := c.host.NewStream(pctx, c.peer.ID, c.proto)
	if err != nil {
		return fmt.Errorf("connector/service: %s: open stream: %w", c.decl.ServiceName(), err)
	}
	defer stream.Close()
	return c.handshake(&idleStream{Stream: stream, idle: c.idle})
}
