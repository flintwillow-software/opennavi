package navi

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/libp2p/go-libp2p/core/host"

	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/portal/p2p"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the one-line way a navi serves a portal (ADR 0058 decision 3):
// a navi declares that it serves a portal by importing the portal packages and
// composing navi.WithPortal — the import graph is the capability surface
// (ADR 0014/0006), so a navi that does not import them cannot serve those
// connections, and one that does says so in its composition. The address is a
// deployment setting (NAVI_PORTAL_ADDR), not compiled in.
//
// A navi may serve the SAME unified portal stream over TWO bindings (ADR 0072):
// the HTTP SSE+POST gateway (the address WithPortal names) and the libp2p
// stream on the navi's own peer host (WithPortalPeer). The two share ONE
// transport-neutral serving core (portal/gateway.Core), so a client reaches
// the navi by whichever transport it can and the frames it sees are identical.

// WithPortal declares that this navi serves a portal on addr: the unified
// stream, the control channel, and the typed-object surface, over the same
// auth/trust the navi already compiles (ADR 0058 decision 3). It is the
// documented way a navi is drivable by an out-of-process portal client.
//
// An empty addr declares no portal — the fail-closed default, exactly as
// WithPeerHost's empty address does not open a socket. A deployment sets the
// address from the environment (NAVI_PORTAL_ADDR) rather than compiling it in.
//
// The authorizer is the navi's own compiled policy (ADR 0022 decision 8): the
// navi validates the requester's identity and decides what it may do, so a
// portal client cannot perform what an in-process caller could not. Trust is
// declared the way it always is (WithTrustSource, WithPortalAuthenticator); a
// navi with no trust source authenticates nobody and refuses every attachment.
//
// Options adjust the served portal (WithPortalBinding labels the transport and
// channel the connection arrived on, ADR 0021 decision 9; WithPortalPeer adds
// the libp2p binding, ADR 0072). The helper is the whole server half of a
// portal: composition no longer mounts portal.NewControl plus gateway.New by
// hand.
func WithPortal(addr string, opts ...PortalOption) Option {
	return func(n *Navi) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		s := &portalServer{navi: n, addr: addr}
		for _, o := range opts {
			if o != nil {
				o(s)
			}
		}
		// The composition error (a navi that already mounts a portal on this
		// address) is caught by validatePorts at Run, not here: New is
		// deliberately infallible. The collection records the add error so
		// validate reports it.
		if err := n.Portals.Add(s); err != nil {
			n.initErr = fmt.Errorf("navi: WithPortal: %w", err)
		}
	}
}

// PortalOption adjusts the portal a navi serves (WithPortal).
type PortalOption func(*portalServer)

// WithPortalBinding labels how the served portal's connections arrive
// (ADR 0021 decision 9): the transport that carried the connection ("lan",
// "tailnet", "http") and the input channel that carries the intent ("api",
// "console"). The labels are load-bearing — a policy scoped to a transport or
// channel matches on them — so one label must name one path. Empty values keep
// the gateway's default ("http", "api").
func WithPortalBinding(transport, channel string) PortalOption {
	return func(s *portalServer) {
		if strings.TrimSpace(transport) != "" {
			s.transport = strings.TrimSpace(transport)
		}
		if strings.TrimSpace(channel) != "" {
			s.channel = strings.TrimSpace(channel)
		}
	}
}

// WithPortalPeer adds the libp2p binding of the unified portal stream
// (ADR 0072): the navi serves the SAME frames on the SAME host its peer
// traffic speaks on, under ProtocolPortal (/navi/portal/1), so a peer navi or
// a hub that reached this navi by its assertion multiaddress can drive it over
// p2p rather than needing a gateway URL.
//
// It requires WithPeerHost — there is no portal stream to speak without a
// libp2p host — and fails at Start when the host is absent (the peerLinkFor
// discipline: name the missing declaration, not the symptom). One host, one
// PeerID (ADR 0042 decision 10): the binding registers a stream handler on the
// navi's own host, never a second one.
//
// The p2p binding's transport label is "libp2p" and its channel "api" (ADR
// 0021 decision 9): a policy scoped to a transport can tell the two bindings
// apart, and the label is the binding's own, not a reuse of the HTTP one.
func WithPortalPeer() PortalOption {
	return func(s *portalServer) { s.peer = true }
}

// portalServer is the navi's served portal: a portal.Portal that owns a
// portal.Server (the HTTP gateway, and optionally the libp2p binding) and the
// control portal it delegates to. It is added to n.Portals by WithPortal and
// started/stopped by serve like any other portal.
//
// It builds the gateway and the shared serving core lazily at Start, because a
// gateway is a portal.Portal that receives its deps (observation,
// authenticator, object surface) at Start — the same reason
// portal.NewControl is assembled there by hand today. The ONE core the two
// bindings share is built here too, so HTTP and p2p dispatch and push through
// the same implementation (ADR 0072).
type portalServer struct {
	navi      *Navi
	addr      string
	transport string
	channel   string
	// peer declares the libp2p binding (WithPortalPeer).
	peer bool

	mu      sync.Mutex
	control portal.Portal
	server  portal.Server
	// core is the shared serving core; the adapter below borrows it. It is
	// closed by the gateway's Stop (the core's single owner is the gateway
	// here), so the adapter must stop first.
	core    *gateway.Core
	adapter *p2p.Adapter
}

// Name identifies the served portal in diagnostics and the health view
// (NAVI-329): the gateway's own name.
func (s *portalServer) Name() string { return "portal" }

// Addr reports the configured listen address (portal.Addressed), so the
// composition root can detect port conflicts before serving.
func (s *portalServer) Addr() string { return s.addr }

// BoundAddr reports the address the served portal actually bound after Start.
func (s *portalServer) BoundAddr() string {
	s.mu.Lock()
	srv := s.server
	s.mu.Unlock()
	if srv == nil {
		return ""
	}
	return srv.BoundAddr()
}

// Start mounts the control portal, the shared serving core, the HTTP gateway,
// and (when declared) the libp2p binding, and starts them. It builds the
// control portal around the navi's own compiled policy, so the control surface
// authorizes through the same engine the object surface does (ADR 0022
// decision 8) — a portal client cannot perform what an in-process caller could
// not, over either binding.
func (s *portalServer) Start(ctx context.Context, deps portal.Deps) error {
	// A declared p2p binding requires the navi's peer host: there is no portal
	// stream to speak without one, and failing here names the missing
	// declaration rather than the symptom (the peerLinkFor discipline).
	var h host.Host
	if s.peer {
		ph := s.navi.runningPeerHost()
		if ph == nil || ph.Host() == nil {
			return fmt.Errorf("%w: WithPortalPeer requires WithPeerHost (there is no portal stream without a host to speak it on)", ErrInvalid)
		}
		h = ph.Host()
	}
	control := portal.NewControl(s.navi)
	gw := gateway.New(s.addr, control)
	if s.transport != "" || s.channel != "" {
		gw.SetBinding(s.transport, s.channel)
	}
	// Build ONE core from the deps and hand it to the gateway, so the p2p
	// adapter (built below) dispatches and pushes through the same
	// implementation — HTTP and p2p cannot drift into two dialects (ADR 0072).
	core := gateway.NewCore(control, deps.Objects, deps.Observation, deps.Authenticator, deps.Log)
	gw.SetCore(core)
	if err := control.Start(ctx, deps); err != nil {
		core.Close()
		return fmt.Errorf("navi: portal: control start: %w", err)
	}
	if err := gw.Start(ctx, deps); err != nil {
		_ = control.Stop()
		core.Close()
		return fmt.Errorf("navi: portal: gateway start: %w", err)
	}

	// The libp2p binding, when declared, serves the SAME core on the navi's
	// own host. Its identity seam is the NAVI's (ADR 0072 decisions 9-10,
	// ADR 0073): the fine gate is the HTTP gateway's own credential path
	// (core.Attach — the same portal.Authenticator and the same attachment
	// authorization) plus the PeerID cross-check a direct dial makes
	// possible, and the coarse gate refuses a stream from a relay the navi
	// did not declare before the credential is read.
	var adapter *p2p.Adapter
	if s.peer {
		a, err := p2p.New(h, core,
			p2p.WithLogger(deps.Log),
			p2p.WithVerifier(portalPeerVerifier(core, s.navi.trust)),
			p2p.WithAcceptor(portalPeerAcceptor(s.navi.portalPeerRelaysFor())),
		)
		if err != nil {
			_ = gw.Stop()
			_ = control.Stop()
			return fmt.Errorf("navi: portal: p2p binding: %w", err)
		}
		a.Start()
		adapter = a
	}

	s.mu.Lock()
	s.control = control
	s.server = gw
	s.core = core
	s.adapter = adapter
	s.mu.Unlock()
	return nil
}

// Stop shuts the served portal down: the p2p binding first (it borrows the
// core), then the gateway (which closes the core), then the control portal it
// delegates to.
func (s *portalServer) Stop() error {
	s.mu.Lock()
	srv, ctl, adapter := s.server, s.control, s.adapter
	s.server, s.control, s.core, s.adapter = nil, nil, nil, nil
	s.mu.Unlock()
	var err error
	if adapter != nil {
		adapter.Stop()
	}
	if srv != nil {
		err = srv.Stop()
	}
	if ctl != nil {
		if cerr := ctl.Stop(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}

// delegate routes a control action to the wrapped control portal. Before Start
// (or after Stop) there is no control portal to delegate to, so the action is
// refused loudly rather than silently dropped.
func (s *portalServer) delegate(fn func(portal.Portal) error) error {
	s.mu.Lock()
	ctl := s.control
	s.mu.Unlock()
	if ctl == nil {
		return fmt.Errorf("%w: portal is not serving", portal.ErrUnauthorized)
	}
	return fn(ctl)
}

// Attach authorizes a verified actor for the portal attachment.
func (s *portalServer) Attach(actor portal.Actor) error {
	return s.delegate(func(p portal.Portal) error { return p.Attach(actor) })
}

// Steer routes a steering message to a thought.
func (s *portalServer) Steer(actor portal.Actor, thoughtID, message string) error {
	return s.delegate(func(p portal.Portal) error { return p.Steer(actor, thoughtID, message) })
}

// Pause parks a running thought.
func (s *portalServer) Pause(actor portal.Actor, thoughtID string) error {
	return s.delegate(func(p portal.Portal) error { return p.Pause(actor, thoughtID) })
}

// Resume re-queues a paused thought.
func (s *portalServer) Resume(actor portal.Actor, thoughtID string) error {
	return s.delegate(func(p portal.Portal) error { return p.Resume(actor, thoughtID) })
}

// Cancel removes queued/paused work.
func (s *portalServer) Cancel(actor portal.Actor, thoughtID string) error {
	return s.delegate(func(p portal.Portal) error { return p.Cancel(actor, thoughtID) })
}

// BumpPriority changes a queued thought's priority.
func (s *portalServer) BumpPriority(actor portal.Actor, thoughtID string, prio int) error {
	return s.delegate(func(p portal.Portal) error { return p.BumpPriority(actor, thoughtID, prio) })
}

// Retry re-queues a failed thought.
func (s *portalServer) Retry(actor portal.Actor, thoughtID string) error {
	return s.delegate(func(p portal.Portal) error { return p.Retry(actor, thoughtID) })
}

// Enqueue schedules a new thought through the control portal.
func (s *portalServer) Enqueue(actor portal.Actor, t *thought.Thought) error {
	return s.delegate(func(p portal.Portal) error { return p.Enqueue(actor, t) })
}
