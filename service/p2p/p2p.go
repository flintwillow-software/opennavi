// Package p2p adapts the transport-neutral service serving core
// (service/server) to libp2p: it accepts an inbound stream speaking
// service.ProtocolID and hands it to Server.Serve.
//
// It is deliberately a SEPARATE package from service/ and service/server/.
// The contract package service/ is stdlib + tool only and must stay so (ADR
// 0004: a provider runs the SDK as its own process and must never pull in the
// composition root, or a transport it does not use). Importing libp2p here
// keeps it out of that closure: a provider that only wants the wire contract
// and the serving core pays nothing for a p2p host.
//
// The adapter bridges BYTES and nothing else. The handshake, the version
// negotiation, the caller verification and the dispatch all live in
// server.Serve; this package does not re-implement any of them, and it does
// not import navi (ADR 0032 decision 3: the SDK is standalone).
package p2p

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/server"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// DefaultIdleTimeout is how long a service stream may sit idle — no read and
// no write — before the adapter closes it. It bounds a stalled or hostile
// peer's hold on a stream without cutting off a slow-but-live call, because
// the deadline is refreshed on every frame rather than fixed at accept.
//
// It applies to a declared STREAM operation too, and that is deliberate (ADR
// 0063 decision 2): a stream's flow control is the libp2p stream's OWN, and
// there is no keep-alive or credit frame beside it — a second flow-control
// concept is exactly what decision 2 refuses. So a subscription whose provider
// sends no chunk for longer than this bound is cut, and the cut is a stream
// reset — a SIGNAL, not a clean end (decision 3) — so the consumer sees the
// stream fail rather than silently believe the subscription finished. A
// provider that must keep a quiet subscription alive sends a chunk.
const DefaultIdleTimeout = 30 * time.Second

// Adapter serves a *server.Server over libp2p. Build with New, then Start it
// on a host.
type Adapter struct {
	h       host.Host
	srv     *server.Server
	proto   protocol.ID
	idle    time.Duration
	log     *slog.Logger
	started bool
}

// Option configures an Adapter.
type Option func(*Adapter)

// WithIdleTimeout sets the idle deadline. A non-positive value uses
// DefaultIdleTimeout.
func WithIdleTimeout(d time.Duration) Option {
	return func(a *Adapter) { a.idle = d }
}

// WithLogger sets the logger the adapter reports a failed stream on. A nil
// logger is discarded (the adapter never fails a connection for want of a
// log line).
func WithLogger(l *slog.Logger) Option {
	return func(a *Adapter) { a.log = l }
}

// New builds an adapter that serves srv on h over service.ProtocolID. It
// fails rather than deferring the error to the first connection: a nil host
// or a nil server is a wiring mistake, and the protocol ID is fixed by the
// contract (service.ProtocolID), not a per-adapter choice.
func New(h host.Host, srv *server.Server, opts ...Option) (*Adapter, error) {
	if h == nil {
		return nil, fmt.Errorf("service/p2p: a libp2p host is required")
	}
	if srv == nil {
		return nil, fmt.Errorf("service/p2p: a service server is required")
	}
	a := &Adapter{h: h, srv: srv, proto: service.ProtocolID, idle: DefaultIdleTimeout}
	for _, opt := range opts {
		opt(a)
	}
	if a.idle <= 0 {
		a.idle = DefaultIdleTimeout
	}
	if a.log == nil {
		a.log = slog.New(slog.DiscardHandler)
	}
	return a, nil
}

// ProtocolID reports the protocol the adapter serves.
func (a *Adapter) ProtocolID() protocol.ID { return a.proto }

// Start registers the stream handler for the service protocol. It is
// idempotent-safe to call once; a second Start is a no-op.
func (a *Adapter) Start() {
	if a.started {
		return
	}
	a.h.SetStreamHandler(a.proto, a.handle)
	a.started = true
}

// Stop removes the stream handler. A stream already being served runs to its
// own end; libp2p closes in-flight streams when the host closes.
func (a *Adapter) Stop() {
	if !a.started {
		return
	}
	a.h.RemoveStreamHandler(a.proto)
	a.started = false
}

// handle is the stream handler: it hands the stream to the serving core and
// closes it when Serve returns. It is the whole adapter — a stream is an
// io.ReadWriter, and the core speaks its frame codec over any such stream.
func (a *Adapter) handle(s network.Stream) {
	defer s.Close()
	// The serving core is transport-neutral and takes a context for
	// cancellation; the stream's own lifetime is the connection's, so a
	// background context with the idle deadline on the stream is enough.
	rw := &idleStream{Stream: s, idle: a.idle}
	if err := a.srv.Serve(context.Background(), rw); err != nil && !isCleanEnd(err) {
		a.log.Warn("service/p2p: stream ended with an error",
			"peer", s.Conn().RemotePeer().String(), "protocol", string(a.proto), "err", err)
	}
}

// isCleanEnd reports whether a Serve error is an ordinary end of stream
// rather than a fault worth logging.
func isCleanEnd(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) ||
		errors.Is(err, network.ErrReset) || errors.Is(err, io.ErrClosedPipe)
}

// idleStream wraps a libp2p stream so the deadline is refreshed on every read
// and write: a live call never trips it, and an idle or stalled one always
// does. It implements only io.ReadWriter — the core needs nothing else — so
// the adapter cannot accidentally depend on libp2p beyond the bytes.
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
