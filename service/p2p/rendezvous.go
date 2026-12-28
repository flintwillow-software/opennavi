package p2p

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/flintwillow-software/opennavi/service/rendezvous"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
)

// This file is the libp2p CLIENT half of the rendezvous (ADR 0061 decision 7):
// the adapter that carries a register or a query over a libp2p stream, so a
// standalone provider registers from its own process and a navi registers and
// queries from its own host.
//
// It lives in service/p2p for the same reason the serving adapter does: the
// contract package service/rendezvous must stay stdlib + service + principal so
// a non-navi provider can build, sign, and frame a record without pulling in a
// host (ADR 0004, ADR 0032 decision 3). Importing libp2p here keeps it out of
// that closure.
//
// The client DECIDES NOTHING. It does not parse the record, does not verify a
// signature, and does not know which providers are trusted: Query returns the
// relay's bytes and the caller verifies each one against keys IT pins
// (rendezvous.VerifyServiceRecord). A client that verified would be a second
// trust decision point, and the relay's answer is a hint either way (ADR 0042
// decision 2).

// DefaultClientTimeout bounds one register or query round trip. A relay that
// has gone away must not hold a publisher's refresh loop open.
const DefaultClientTimeout = 20 * time.Second

// ClientOption configures a Client.
type ClientOption func(*Client)

// WithClientTimeout sets the round-trip deadline. A non-positive value uses
// DefaultClientTimeout.
func WithClientTimeout(d time.Duration) ClientOption {
	return func(c *Client) { c.timeout = d }
}

// WithClientLogger sets the logger a refused or failed relay is reported on.
// A nil logger is discarded.
func WithClientLogger(l *slog.Logger) ClientOption {
	return func(c *Client) { c.log = l }
}

// Client speaks the rendezvous protocol over a libp2p host. It is safe for
// concurrent use.
type Client struct {
	h       host.Host
	timeout time.Duration
	log     *slog.Logger
}

// NewClient builds a rendezvous client over h. A nil host is refused at
// construction: the client has nothing to speak on, and that is a wiring
// mistake rather than a per-call surprise.
func NewClient(h host.Host, opts ...ClientOption) (*Client, error) {
	if h == nil {
		return nil, fmt.Errorf("service/p2p: a libp2p host is required")
	}
	c := &Client{h: h, timeout: DefaultClientTimeout}
	for _, opt := range opts {
		opt(c)
	}
	if c.timeout <= 0 {
		c.timeout = DefaultClientTimeout
	}
	if c.log == nil {
		c.log = slog.New(slog.DiscardHandler)
	}
	return c, nil
}

// Register pushes a signed record to ONE relay and waits for the submit ack.
// The relay address is a multiaddress naming the relay's PeerID
// (`/ip4/…/tcp/…/p2p/<id>`), which is how a relay is declared.
//
// A relay that refuses the registration (an oversize record, a TTL outside the
// bounds, too many scopes) is an error, not a silent success: a publisher that
// cannot tell whether it is listed has not registered. Registering with several
// relays is a loop over the declared addresses, so one unreachable relay is a
// failure the caller can see and retry without losing the others.
func (c *Client) Register(ctx context.Context, relayAddr string, reg rendezvous.Registration) error {
	if err := reg.Validate(); err != nil {
		return err
	}
	s, rp, err := c.dial(ctx, relayAddr)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := rendezvous.WriteRegister(s, reg); err != nil {
		return fmt.Errorf("service/p2p: register with %s: %w", rp, err)
	}
	stored, err := rendezvous.ReadAck(s)
	if err != nil {
		return fmt.Errorf("service/p2p: register with %s: %w", rp, err)
	}
	if !stored {
		return fmt.Errorf("service/p2p: %s refused the registration of %q", rp, reg.Name)
	}
	return nil
}

// Query asks ONE relay for the records matching a scope and a name, and returns
// the blobs the relay answered with — byte for byte, unverified and unparsed.
// An empty name means every name in the scope; an empty scope means everything
// the relay holds.
//
// Verification is the CALLER's job (ADR 0061 decision 4): the returned blobs
// are the relay's claim, and each one is verified against a key the caller
// already pins before anything is believed about it.
func (c *Client) Query(ctx context.Context, relayAddr, scope, name string) ([][]byte, error) {
	s, rp, err := c.dial(ctx, relayAddr)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if err := rendezvous.WriteQuery(s, scope, name); err != nil {
		return nil, fmt.Errorf("service/p2p: query %s: %w", rp, err)
	}
	blobs, err := rendezvous.ReadRecords(s)
	if err != nil {
		return nil, fmt.Errorf("service/p2p: query %s: %w", rp, err)
	}
	return blobs, nil
}

// dial connects to a declared relay and opens a rendezvous stream on it. The
// address must name the relay's PeerID: a relay is DECLARED, not discovered, so
// the identity is part of the declaration and the client never dials a bare
// address (ADR 0061 decision 6).
func (c *Client) dial(ctx context.Context, relayAddr string) (network.Stream, peer.ID, error) {
	ai, err := peer.AddrInfoFromP2pAddr(multiaddr.StringCast(relayAddr))
	if err != nil {
		return nil, "", fmt.Errorf("service/p2p: relay %s: %w", relayAddr, err)
	}
	dctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if err := c.h.Connect(dctx, *ai); err != nil {
		return nil, ai.ID, fmt.Errorf("service/p2p: relay %s: %w", relayAddr, err)
	}
	s, err := c.h.NewStream(dctx, ai.ID, rendezvous.ProtocolID)
	if err != nil {
		return nil, ai.ID, fmt.Errorf("service/p2p: relay %s: %w", relayAddr, err)
	}
	// The stream's own deadline bounds the round trip; the context above
	// bounds the dial. Both are set so a relay that accepts and then stalls
	// cannot hold the caller.
	_ = s.SetDeadline(time.Now().Add(c.timeout))
	return s, ai.ID, nil
}

// compile-time check: a stream is all the client needs from libp2p, and the
// codec speaks to it as an io.ReadWriter.
var _ io.ReadWriter = (network.Stream)(nil)

// Timeout reports the round-trip deadline the client applies. It is the
// operator-facing answer to "how long will a discovery call wait?", and it is
// how a test asserts the option landed.
func (c *Client) Timeout() time.Duration { return c.timeout }
