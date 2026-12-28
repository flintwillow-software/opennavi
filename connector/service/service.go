// Package service is the p2p SERVICE connector (ADR 0032 decision 2): the
// navi-side client for a service exposed over the navi p2p transport. Its
// transport is the service protocol (service.ProtocolID) instead of HTTP, so
// the tools it contributes keep the names and schemas the service declares —
// only the wire differs. It is an ordinary connector (ADR 0014/0020): no new
// component kind, no new interaction surface, and it is as visible in main.go
// as an HTTP connector.
//
// # Capability is declared at build time, never widened by the network
//
// The operations this connector consumes are DECLARED in Config.Declaration —
// the same discipline ADR 0006/0013/0032 decision 8 impose everywhere else. A
// discovery result may tell an operator a service exists, but it never adds a
// tool: adding one is an edit to the navi's source, a rebuild, and a redeploy.
// The handshake at Start only VERIFIES that the served declaration still
// carries the declared operations; it never adopts one the navi did not
// declare.
//
// # Identity (ADR 0032 decision 4; ADR 0042 decision 2)
//
// A call carries the caller's principal in a signed, timestamped request
// (service.SignCall), and the provider verifies it against the key IT PINS.
// The caller's identity is the navi's own Ed25519 key (navi.Identity) — the
// same key that is its PeerID — supplied here as Config.Identity.
//
// # Both halves of one connector (ADR 0014 decision 1; ADR 0063 decision 4)
//
// This connector is BIDIRECTIONAL. The egress half (SendTools) exposes the
// declared operations as tools; the INBOUND half (Config.Subscriptions) opens a
// declared STREAM operation at Start and turns each chunk into a thought
// through connector.Deps.ThoughtSystem — the same inbound path cron, huly and
// discord use. The stream is a new SOURCE on that path, not a new component and
// not a second seam beside connector.Deps.Webhooks: both halves share one
// Config, one live client, one identity and one connection, and what a navi
// consumes inbound is a build-time declaration visible in main.go the way its
// tools are. See inbound.go for the subscription, the backpressure policy and
// the clean stop.
//
// # Layout
//
//	connector/service/service.go  — this file: the connector and its lifecycle
//	connector/service/client.go   — the live client: dial, handshake, call, stream
//	connector/service/inbound.go  — the inbound half: subscriptions -> thoughts
//	connector/service/tools.go    — declaration -> tool.Def mapping
package service

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	svc "github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/tool"
	"github.com/libp2p/go-libp2p/core/host"
)

// Config declares the connector at build time (ADR 0013).
type Config struct {
	// Declaration is what the navi chose to consume: the service name and the
	// operations it declares as tools. REQUIRED — the tool surface is compiled
	// in, never discovered (ADR 0032 decision 8). Start verifies the served
	// declaration carries these operations.
	Declaration svc.Declaration

	// Peer is the provider's address: a multiaddr or peer id string
	// (e.g. "/ip4/203.0.113.7/udp/4001/quic-v1/p2p/<peerid>"). REQUIRED.
	Peer string

	// Host returns the navi's libp2p host the outbound stream is opened from.
	// It is a PROVIDER, not a host value, because the navi builds its peer
	// host at serve — after this connector is constructed at assembly — so the
	// host does not exist yet when Config is written. Wire it to the navi's
	// own accessor (`Host: n.PeerHost`). REQUIRED: the connector reaches the
	// peer network through the navi's host, never by building one of its own
	// (ADR 0004 — a component does not own a transport identity).
	Host func() host.Host

	// Identity is the caller's principal keypair — the navi's own Ed25519
	// identity (navi.Identity). Its Ref is the call's Caller and its key signs
	// the call (ADR 0032 decision 4). REQUIRED.
	Identity Identity

	// IdleTimeout bounds a stalled stream. Zero = DefaultIdleTimeout.
	IdleTimeout time.Duration

	// MaxFrame bounds one frame's payload. Zero = svc.DefaultMaxFrame.
	MaxFrame int

	// CallTimeout bounds one call end to end. Zero = defaultCallTimeout.
	CallTimeout time.Duration

	// Subscriptions are the build-time INBOUND declarations (ADR 0063
	// decision 4). Empty = the connector has no inbound half and Start
	// launches no subscription. Each names a DECLARED STREAM operation this
	// connector consumes; a subscription naming a request/response operation
	// is refused at Start. The stream is a source on the connector's
	// EXISTING inbound path (connector.Deps.ThoughtSystem), not a new
	// component and not a second seam beside connector.Deps.Webhooks.
	Subscriptions []Subscription

	// ResubscribeBackoff is how long a supervisor waits before
	// re-subscribing after a cut. Zero = defaultResubscribeBackoff. There is
	// no resume: a re-subscription is a NEW call (ADR 0063 decision 3).
	ResubscribeBackoff time.Duration

	// Log is the connector's logger. Nil = slog.DiscardHandler.
	Log *slog.Logger
}

// Identity is the caller's principal identity: the reference a call is made
// under, the public key the provider pins, and the private key that signs the
// call. navi.Identity satisfies it structurally (ADR 0004 rule 2: no navi
// import here).
type Identity interface {
	// Ref is the caller's principal reference (`navi:<name>`).
	Ref() principal.Ref
	// PublicKey is the caller's Ed25519 public key.
	PublicKey() ed25519.PublicKey
	// Sign signs the call's signing payload.
	Sign(message []byte) []byte
}

// Connector is the p2p service integration. It implements connector.Connector
// for the lifecycle and exposes the declared operations through SendTools.
type Connector struct {
	cfg  Config
	live *connector.Live[*client]

	// subCancel / subWG control the inbound subscription supervisors (ADR
	// 0063 decision 4). They are zero until Start launches the inbound half;
	// Stop cancels and waits, so a stopped connector leaves no reader.
	subCancel context.CancelFunc
	subWG     sync.WaitGroup
}

// New builds the connector. It performs no I/O and dials nothing: the client
// arrives at Start (ADR 0014 — the egress seam is lifecycle-gated).
func New(cfg Config) *Connector {
	return &Connector{cfg: cfg, live: connector.NewLive[*client]()}
}

// Name identifies the connector in diagnostics and the health view.
func (c *Connector) Name() string { return c.cfg.Declaration.ServiceName() }

// Start dials the provider, performs the version handshake, verifies the
// served declaration still carries the declared operations, and publishes the
// live client so a tool bound at authoring time can reach it.
//
// The dial and the probe handshake happen HERE rather than at the first call so
// a provider that is unreachable or that no longer serves the declared contract
// is a Start failure — reported through the same health path as every other
// door (NAVI-329) — rather than a surprise the model hits mid-task. The
// published client keeps the resolved peer and the navi's host; a later call
// reuses the host's connection.
func (c *Connector) Start(ctx context.Context, deps connector.Deps) error {
	if err := c.cfg.Declaration.Validate(); err != nil {
		return err
	}
	if c.cfg.Host == nil {
		return fmt.Errorf("connector/service: %s: Host is required (the navi's peer host)", c.cfg.Declaration.ServiceName())
	}
	if c.cfg.Identity == nil {
		return fmt.Errorf("connector/service: %s: Identity is required (the caller's principal key)", c.cfg.Declaration.ServiceName())
	}
	h := c.cfg.Host()
	if h == nil {
		return fmt.Errorf("connector/service: %s: the navi runs no peer host (declare WithPeerHost)", c.cfg.Declaration.ServiceName())
	}
	ai, err := resolvePeer(c.cfg.Peer)
	if err != nil {
		return err
	}

	log := c.cfg.Log
	if log == nil {
		if deps.Log != nil {
			log = deps.Log
		} else {
			log = slog.New(slog.DiscardHandler)
		}
	}
	idle := c.cfg.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	maxFrame := c.cfg.MaxFrame
	if maxFrame <= 0 {
		maxFrame = svc.DefaultMaxFrame
	}

	cl := &client{
		host:        h,
		peer:        ai,
		proto:       svc.ProtocolID,
		ref:         c.cfg.Identity.Ref(),
		pub:         c.cfg.Identity.PublicKey(),
		sign:        c.cfg.Identity.Sign,
		decl:        c.cfg.Declaration,
		idle:        idle,
		maxFrame:    maxFrame,
		callTimeout: c.cfg.CallTimeout,
		now:         time.Now,
	}

	// Probe the provider once: connect, negotiate, and verify the served
	// declaration. A provider that fails this is not serving what the navi
	// declared, and Start fails rather than publishing a client whose first
	// call would.
	if err := cl.probe(ctx); err != nil {
		return err
	}

	c.live.Set(cl)

	// Launch the inbound half (ADR 0063 decision 4). It runs AFTER the probe
	// and the publish, so a subscription is only opened against a provider
	// whose declaration the navi verified, and a Start that fails below
	// releases the client the way the lifecycle contract requires.
	if err := c.startInbound(ctx, deps); err != nil {
		c.live.Clear()
		return err
	}

	log.Info("service connector started",
		"service", c.cfg.Declaration.ServiceName(),
		"peer", ai.ID.String(),
		"operations", len(c.cfg.Declaration.Operations),
		"subscriptions", len(c.cfg.Subscriptions))
	return nil
}

// Stop stops the inbound half and releases the client, so a call after Stop
// fails the same way a call before Start does. The subscription context is
// cancelled and every supervisor is WAITED on, so a stopped connector leaves
// no reader and no goroutine behind; there is no resume state to keep (ADR
// 0063 decisions 3 and 4).
func (c *Connector) Stop() error {
	c.stopInbound()
	c.live.Clear()
	return nil
}

// SendTools returns the connector's egress tools for the author to add
// explicitly:
//
//	svcConn := service.New(service.Config{Declaration: decl, Peer: addr, Host: n.PeerHost, Identity: n.Identity()})
//	n.Connectors.Add(svcConn)
//	for _, t := range mustTools(svcConn.SendTools()) { n.Tools.Add(t) }
//
// One tool per declared operation, named by the operation's Def.Name (the
// fully-qualified `<service>_<op>`), so the name and schema a consumer uses are
// exactly the ones the provider declared — one schema, not two (ADR 0032
// decision 1).
func (c *Connector) SendTools() ([]tool.Tool, error) {
	tools := make([]tool.Tool, 0, len(c.cfg.Declaration.Operations))
	for _, op := range c.cfg.Declaration.Operations {
		t, err := connector.SendTool(op.Def, c.live, c.handler(op.Name))
		if err != nil {
			return nil, err
		}
		tools = append(tools, t)
	}
	return tools, nil
}

// handler builds the egress handler for one operation. It closes over the
// operation NAME (the wire names the operation, not the tool) and calls it
// through the live client.
func (c *Connector) handler(operation string) func(ctx context.Context, cl *client, args map[string]any) (string, error) {
	return func(ctx context.Context, cl *client, args map[string]any) (string, error) {
		return cl.call(ctx, operation, args)
	}
}
