package service

import (
	"context"
	"crypto/ed25519"
	"fmt"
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
// STAGE 1 SCAFFOLD: the shape is here, the wire is not. Stage 2 fills in
// dialProvider, handshake and call.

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
	// priv signs the call's signing payload.
	priv ed25519.PrivateKey
	// decl is the declaration the navi consumes; the served declaration is
	// verified against it after the handshake (never adopted).
	decl svc.Declaration
	// idle bounds a stalled stream; maxFrame bounds one frame.
	idle     time.Duration
	maxFrame int
	// now is the clock, injected so tests control it. Nil = time.Now.
	now func() time.Time
}

// call opens a stream to the provider, performs the version handshake, sends
// the signed call for `operation`, and returns the rendered result.
//
// STAGE 1 SCAFFOLD: unimplemented. Stage 2 fills this in.
func (c *client) call(ctx context.Context, operation string, args map[string]any) (string, error) {
	_ = ctx
	_ = operation
	_ = args
	return "", fmt.Errorf("connector/service: %s: %w", c.decl.ServiceName(), ErrNotImplemented)
}

// dialProvider resolves Config.Peer and opens the outbound host-side stream on
// svc.ProtocolID.
//
// STAGE 1 SCAFFOLD: unimplemented. Stage 2 fills this in.
func dialProvider(ctx context.Context, h host.Host, addr string) (network.Stream, error) {
	_ = ctx
	_ = h
	_ = addr
	return nil, fmt.Errorf("connector/service: %w", ErrNotImplemented)
}
