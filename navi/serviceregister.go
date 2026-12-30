package navi

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/p2p"
	"github.com/flintwillow-software/opennavi/service/rendezvous"
	"github.com/libp2p/go-libp2p/core/host"
)

// This file is the navi's rendezvous REGISTER half (NAVI-945; ADR 0064
// decision 4, ADR 0061 decisions 3, 6-7): how a navi that SERVES a service
// (navi/serviceprovider.go) PUBLISHES it so a consumer can find it. It is the
// deliberate sibling of navi/servicereg.go — that file is the QUERY half (how a
// navi finds what others publish), this one is the REGISTER half (how a navi
// says it exists) — and the two share the same relay-dial discipline: DECLARED
// RELAYS ONLY, an opaque signed blob the relay never parses, and a signature a
// consumer verifies against a key IT ALREADY PINS.
//
// It is COMPOSITION plus the EXISTING register path, and nothing else:
//
//   - composition — `WithServiceRegistration(relays…)`, a distinct operator
//     DECLARATION (ADR 0064 decision 4). Absent it, nothing registers: the
//     provider stays DIRECT-ONLY and byte-for-byte unchanged, which is the
//     fail-closed default the decision demands. It is a separate option rather
//     than a clause on WithService because WithService's variadic list is a list
//     of ServiceOp (the served surface); a registration clause there would be a
//     second kind of thing in one list and would read as an operation.
//   - the register path — `rendezvous.NewServiceRecord` → `SignServiceRecord`
//     with the navi's OWN identity key (the key that IS its PeerID, ADR 0031
//     decision 2) → `service/p2p`'s Client.Register at each declared relay. The
//     record carries the composed `service.Declaration` (one schema, not two)
//     and the declared scopes in the CLEAR beside the blob (ADR 0061 decision
//     3), so the relay holds a label and never a rule.
//   - the cadence — the record is built FRESH and re-signed at each push,
//     because it carries an absolute PublishedAt/ExpiresAt window (ADR 0061
//     decision 2) and a stale blob is a refused blob at a verifier. The push
//     refreshes at HALF the TTL, with a short retry backoff while a push fails,
//     the exact shape navi/peerlink.go's refreshLoop uses for the presence
//     assertion (ADR 0042 decision 1).
//
// Discovery INFORMS; it never widens (ADR 0032 decision 8, ADR 0061 decision
// 4). A registration makes the provider FINDABLE, never PERMITTED: the scopes
// it is published to are the navi's existing discoverability vocabulary
// (`WithPeerScopes`, ADR 0042 decision 6), reused rather than invented again,
// and a consumer still verifies the record against a key it pins before
// believing anything — an unpinned provider is listed to nobody, and adding a
// service connector stays a human's act.
//
// It is deliberately NOT folded into serviceProvider: serving (an inbound
// protocol handler) and publishing (an outbound refresh loop) are different
// lifecycles with different failure modes, and folding them would make a
// registration failure look like a serve failure.

// registrationPusher is the seam the registration door pushes a record
// through. `service/p2p`'s Client satisfies it; a test may inject a fake so the
// cadence, the retry, and "no declaration means no contact" are exercised
// without a live relay.
type registrationPusher interface {
	Register(ctx context.Context, relayAddr string, reg rendezvous.Registration) error
}

// WithServiceRegistration declares that this navi PUBLISHES a rendezvous record
// for its served service at the named relays (ADR 0064 decision 4), so a
// consumer that pins this navi's key can find it through discovery.
//
// It is a distinct declaration, not a clause on WithService, because the
// registration has its own failure modes (no service to register, no host, no
// identity, no scope) and its own lifecycle (an outbound refresh loop rather
// than an inbound handler). Absent this option nothing registers: the provider
// stays direct-only and its behaviour is unchanged — the fail-closed default
// (ADR 0031 decision 3, ADR 0064 decision 4).
//
// relays are the rendezvous relay multiaddrs this navi registers with, each
// naming the relay's PeerID (`/ip4/…/tcp/…/p2p/<id>`), exactly as
// WithPeerRelays declares the presence relays (ADR 0061 decision 6: a relay is
// DECLARED, not discovered). The scopes the record is published to are the
// navi's existing discoverability vocabulary — `WithPeerScopes` (ADR 0042
// decision 6) — because a record registered to no scope is listed to nobody
// (ADR 0061 decision 5), so a declared registration with no declared scope
// fails at assembly naming the missing declaration rather than registering into
// the void.
//
// A registration that cannot be honoured fails the run at assembly or serve
// naming the missing declaration — a navi that declared a registration but
// serves no service, declares no relay, has no peer host, has no identity, or
// declares no scope does not silently register nothing.
func WithServiceRegistration(relays ...string) Option {
	return func(n *Navi) {
		n.serviceRegistrationOn = true
		n.serviceRegistrationRelays = append(n.serviceRegistrationRelays, relays...)
	}
}

// serviceRegistration publishes the navi's served service to its declared
// relays. It is a connector.Connector so it starts, stops and reports health
// like every other door — but the navi builds it, because a navi provider is
// the navi itself rather than a component an author adds (the serviceProvider /
// peerHost precedent).
type serviceRegistration struct {
	name   string
	decl   service.Declaration
	relays []string
	scopes []string

	id     *Identity
	h      host.Host
	pusher registrationPusher
	log    *slog.Logger

	// ttl is how long the record lives at the relay, and therefore how stale a
	// discovery answer can be. The door refreshes at half of it. It is a field
	// rather than a constant so a test can shorten it (the peerLink.assertTTL
	// precedent).
	ttl time.Duration
	// refresh is the push cadence. Zero means ttl/2 — the half-TTL shape
	// (ADR 0042 decision 1) — and a test sets it short so the cadence is
	// exercised without waiting out a real half-TTL.
	refresh time.Duration
	// now is the clock, overridable in tests.
	now func() time.Time

	started bool
	close   context.CancelFunc
}

// Name identifies the door in diagnostics and the health view.
func (r *serviceRegistration) Name() string { return "service-registration" }

// Addr is what the health view shows for the door: the service name and the
// number of declared relays it publishes to.
func (r *serviceRegistration) Addr() string {
	return fmt.Sprintf("%s via %d relay(s)", r.name, len(r.relays))
}

// Start pushes the record to every declared relay, then keeps it warm. A failed
// first push is not a Start failure: the refresh loop retries on a short
// backoff, and a navi whose relay is down still serves its service directly —
// the peerLink.Start precedent.
func (r *serviceRegistration) Start(ctx context.Context, deps connector.Deps) error {
	run, cancel := context.WithCancel(ctx)
	r.close = cancel
	if r.log == nil {
		r.log = deps.Log
	}
	if r.log == nil {
		r.log = slog.New(slog.DiscardHandler)
	}
	for _, relayAddr := range r.relays {
		rctx, rcancel := context.WithTimeout(run, p2p.DefaultClientTimeout)
		if err := r.pushRecord(rctx, relayAddr); err != nil {
			r.log.Warn("service-registration: registration failed; the refresh loop retries",
				"relay", relayAddr, "service", r.name, "err", err)
		}
		rcancel()
	}
	go r.refreshLoop(run)
	r.started = true
	return nil
}

// Stop stops the refresh loop. The record already at a relay expires on its own
// TTL; nothing is withdrawn, because a relay is not asked to forget.
func (r *serviceRegistration) Stop() error {
	if !r.started {
		return nil
	}
	if r.close != nil {
		r.close()
	}
	r.started = false
	return nil
}

// pushRecord builds a FRESH record for the composed declaration, signs it with
// the navi's own identity key, and pushes it to one declared relay. It is built
// fresh at every push because the record carries an absolute validity window
// (ADR 0061 decision 2): a stale blob is a refused blob at a verifier, so the
// window must be re-anchored to now.
func (r *serviceRegistration) pushRecord(ctx context.Context, relayAddr string) error {
	addrs := make([]string, 0, len(r.h.Addrs()))
	for _, a := range r.h.Addrs() {
		addrs = append(addrs, a.String())
	}
	now := r.now()
	rec, err := rendezvous.NewServiceRecord(r.decl, r.id.Ref(), r.id.PeerID(), addrs, r.scopes, r.ttl, now)
	if err != nil {
		return fmt.Errorf("service-registration: build record: %w", err)
	}
	blob, err := rendezvous.SignServiceRecord(*rec, r.id.Ref(), r.id.priv)
	if err != nil {
		return fmt.Errorf("service-registration: sign record: %w", err)
	}
	// The relay holds the OPAQUE SIGNED BLOB and the labels declared in the
	// clear beside it (ADR 0061 decision 3): the name and scopes it indexes by
	// are the publisher's declaration, never a parse of the record.
	reg := rendezvous.Registration{
		Name:   r.decl.ServiceName(),
		Scopes: append([]string(nil), r.scopes...),
		TTL:    r.ttl,
		Record: blob,
	}
	if err := r.pusher.Register(ctx, relayAddr, reg); err != nil {
		return fmt.Errorf("service-registration: relay %s: %w", relayAddr, err)
	}
	return nil
}

// refreshLoop re-pushes the record at half the TTL, so a relay never holds a
// stale registration for longer than the publisher's own refresh (ADR 0042
// decision 1). A failed push retries on a short backoff instead of waiting out
// the whole cadence — a navi whose first registration failed should not sit
// undiscovered for half a TTL (the peerLink.refreshLoop shape).
func (r *serviceRegistration) refreshLoop(ctx context.Context) {
	cadence := r.refresh
	if cadence <= 0 {
		cadence = r.ttl / 2
	}
	if cadence <= 0 {
		return
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			ok := true
			for _, relayAddr := range r.relays {
				rctx, cancel := context.WithTimeout(ctx, p2p.DefaultClientTimeout)
				if err := r.pushRecord(rctx, relayAddr); err != nil {
					ok = false
					r.log.Warn("service-registration: registration refresh failed; retrying",
						"relay", relayAddr, "service", r.name, "err", err)
				}
				cancel()
			}
			next := cadence
			if !ok {
				next = 5 * time.Second
			}
			timer.Reset(next)
		}
	}
}

// serviceRegistrationFor builds the door a navi declared, or nil when it
// declared none. A declared registration requires the composed service (there
// is nothing to register otherwise), the peer host (the record names the
// addresses it can be dialled at), the navi's identity (the key that IS its
// PeerID, ADR 0031 decision 2), and at least one scope (a record registered to
// no scope is listed to nobody). Failing here names the missing declaration
// rather than the symptom, the serviceProviderFor / peerLinkFor discipline.
func (n *Navi) serviceRegistrationFor() (*serviceRegistration, error) {
	if !n.serviceRegistrationOn {
		return nil, nil
	}
	if len(n.serviceRegistrationRelays) == 0 {
		return nil, fmt.Errorf("%w: a declared service registration names no relay (WithServiceRegistration)", ErrInvalid)
	}
	if n.serviceDecl == nil {
		return nil, fmt.Errorf("%w: a service registration requires WithService (there is no service to register)", ErrInvalid)
	}
	if len(n.peerScopeList) == 0 {
		return nil, fmt.Errorf("%w: registering %q requires WithPeerScopes (a record registered to no scope is listed to nobody)", ErrInvalid, n.serviceDecl.ServiceName())
	}
	if n.peerHost == nil || n.peerHost.Host() == nil {
		return nil, fmt.Errorf("%w: registering %q requires WithPeerHost (the record names the addresses it can be dialled at)", ErrInvalid, n.serviceDecl.ServiceName())
	}
	if n.identity == nil {
		return nil, fmt.Errorf("%w: registering %q requires WithIdentity (the navi's key is its PeerID)", ErrNoIdentity, n.serviceDecl.ServiceName())
	}
	pusher := n.serviceRegistrationPusher
	if pusher == nil {
		client, err := p2p.NewClient(n.peerHost.Host(), p2p.WithClientLogger(n.logger()))
		if err != nil {
			return nil, fmt.Errorf("navi: service registration for %q: %w", n.serviceDecl.ServiceName(), err)
		}
		pusher = client
	}
	ttl := n.serviceRegistrationTTL
	if ttl <= 0 {
		ttl = DefaultAssertionTTL
	}
	return &serviceRegistration{
		name:    n.serviceDecl.ServiceName(),
		decl:    *n.serviceDecl,
		relays:  append([]string(nil), n.serviceRegistrationRelays...),
		scopes:  append([]string(nil), n.peerScopeList...),
		id:      n.identity,
		h:       n.peerHost.Host(),
		pusher:  pusher,
		log:     n.logger(),
		ttl:     ttl,
		refresh: n.serviceRegistrationRefresh,
		now:     time.Now,
	}, nil
}

// validateServiceRegistration checks the DECLARATION-time shape of a declared
// registration (ADR 0064 decision 4): a registration must name at least one
// relay, must have a service to register, and must declare at least one scope.
// The host and identity checks belong at serve, where both are resolved
// (serviceRegistrationFor names them). It is a no-op when nothing is declared,
// so a navi that registers nothing is unchanged.
func (n *Navi) validateServiceRegistration() error {
	if !n.serviceRegistrationOn {
		return nil
	}
	if len(n.serviceRegistrationRelays) == 0 {
		return fmt.Errorf("%w: a declared service registration names no relay (WithServiceRegistration)", ErrInvalid)
	}
	if err := n.ensureService(); err != nil {
		return err
	}
	if n.serviceDecl == nil {
		return fmt.Errorf("%w: a service registration requires WithService (there is no service to register)", ErrInvalid)
	}
	if len(n.peerScopeList) == 0 {
		return fmt.Errorf("%w: registering %q requires WithPeerScopes (a record registered to no scope is listed to nobody)", ErrInvalid, n.serviceDecl.ServiceName())
	}
	for _, relayAddr := range n.serviceRegistrationRelays {
		if strings.TrimSpace(relayAddr) == "" {
			return fmt.Errorf("%w: a declared service registration names an empty relay address", ErrInvalid)
		}
	}
	return nil
}

// setServiceRegistration / runningServiceRegistration guard the door field the
// way setServiceProvider does: serve assigns it from the run goroutine.
func (n *Navi) setServiceRegistration(r *serviceRegistration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.serviceRegistration = r
}

func (n *Navi) runningServiceRegistration() *serviceRegistration {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.serviceRegistration
}

// compile-time checks: the door is a connector like every other, and a
// service/p2p Client is a pusher.
var (
	_ connector.Connector = (*serviceRegistration)(nil)
	_ registrationPusher  = (*p2p.Client)(nil)
)
