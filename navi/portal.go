package navi

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the one-line way a navi serves a portal (ADR 0058 decision 3):
// a navi declares that it serves a portal by importing the portal packages and
// composing navi.WithPortal — the import graph is the capability surface
// (ADR 0014/0006), so a navi that does not import them cannot serve those
// connections, and one that does says so in its composition. The address is a
// deployment setting (NAVI_PORTAL_ADDR), not compiled in.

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
// channel the connection arrived on, ADR 0021 decision 9). The helper is the
// whole server half of a portal: composition no longer mounts
// portal.NewControl plus gateway.New by hand.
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

// portalServer is the navi's served portal: a portal.Portal that owns a
// portal.Server (today the HTTP gateway) and the control portal it delegates
// to. It is added to n.Portals by WithPortal and started/stopped by serve like
// any other portal.
//
// It builds the gateway lazily at Start, because a gateway is a portal.Portal
// that receives its deps (observation, authenticator, object surface) at Start
// — the same reason portal.NewControl is assembled there by hand today.
type portalServer struct {
	navi      *Navi
	addr      string
	transport string
	channel   string

	mu      sync.Mutex
	control portal.Portal
	server  portal.Server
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

// Start mounts the control portal and the gateway and starts both. It builds
// the control portal around the navi's own compiled policy, so the control
// surface authorizes through the same engine the object surface does
// (ADR 0022 decision 8) — a portal client cannot perform what an in-process
// caller could not.
func (s *portalServer) Start(ctx context.Context, deps portal.Deps) error {
	control := portal.NewControl(s.navi)
	gw := gateway.New(s.addr, control)
	if s.transport != "" || s.channel != "" {
		gw.SetBinding(s.transport, s.channel)
	}
	if err := control.Start(ctx, deps); err != nil {
		return fmt.Errorf("navi: portal: control start: %w", err)
	}
	if err := gw.Start(ctx, deps); err != nil {
		_ = control.Stop()
		return fmt.Errorf("navi: portal: gateway start: %w", err)
	}
	s.mu.Lock()
	s.control = control
	s.server = gw
	s.mu.Unlock()
	return nil
}

// Stop shuts the served portal down: the gateway first, then the control
// portal it delegates to.
func (s *portalServer) Stop() error {
	s.mu.Lock()
	srv, ctl := s.server, s.control
	s.server, s.control = nil, nil
	s.mu.Unlock()
	var err error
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
