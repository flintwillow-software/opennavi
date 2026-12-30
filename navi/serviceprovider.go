package navi

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/service/p2p"
	"github.com/flintwillow-software/opennavi/service/server"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool/registry"
)

// This file is a navi AS A SERVICE PROVIDER (ADR 0064, settling ADR 0032 open
// question 5): the capability half of a navi's two surfaces. A navi's state and
// steering stay a PORTAL concern (thoughts, the queue, todos, notes, memory and
// their actions, over the typed object surface authorized by `act:`); its
// capabilities are a SERVICE — a `service.Declaration` composed from a subset of
// the tools the navi already declares, served over `/opennavi/service/1.0.0` on
// the navi's own peer host and consumed as an ordinary `connector/service`
// (ADR 0032 decision 2).
//
// It is COMPOSITION plus POLICY plus the EXISTING serve path, and nothing else:
//
//   - composition — `WithService(name, tools…)`, an explicit declaration naming
//     a subset of already-declared tools, so the exposed set is visible in
//     `main.go` and nothing is exposed by default (ADR 0064 decision 2;
//     ADR 0006/0013, capability by omission);
//   - policy — the caller is verified by PINNED KEY first (`service.VerifyCall`,
//     ADR 0042 decision 2) and the navi's OWN compiled policy is then consulted
//     for `call:<service>.<op>` on the EXISTING `server.Config.Allow`
//     (`CallerAllowed`) seam (ADR 0064 decision 3): default deny, explicit deny
//     wins, an allow is required, intersect the compiled ceiling (ADR 0021
//     decision 11). One capability vocabulary, two namespaces — `act:` for the
//     object surface, `call:` for capabilities;
//   - the serve path — `service/server` + `service/p2p`, the same core a
//     third-party provider runs, speaking on the navi's own libp2p host
//     (WithPeerHost / PeerHost). No new component kind, no new wire contract, no
//     new protocol ID (ADR 0032 decisions 1-3; ADR 0014 decision 2).
//
// The backend is the navi's OWN runtime tool registry, so a declared operation
// dispatches to the same handler the navi's own thoughts call: there is no
// second implementation to keep in step (ADR 0064 decision 5).
//
// A served operation may be REQUEST/RESPONSE or a declared STREAM (ADR 0064
// open question 2, settled by NAVI-946; ADR 0063 decision 1). The declaration
// spelling is the small struct of ADR 0064 open question 1 — `navi.Op(tool)` for
// request/response, `navi.Stream(tool)` for a stream — and it is still a subset
// of the tools the navi already declares, still carries each tool's own
// `tool.Def`, and still does NOT rename: the operation's name is the tool's
// name. What the kind adds is the shape, and the shape is what decides the
// dispatch: the handshake's welcome advertises `Kind: stream` so a consumer
// knows BEFORE it calls, and a stream operation is answered by chunk frames
// terminated by an end frame (ADR 0063 decisions 1 and 3).
//
// A tool streams by declaring a `tool.StreamHandler` beside its synchronous
// `Handler`; the provider's backend turns that handler into a subscription
// (sink-per-chunk, return on close) through `registry.DispatchStream`. A tool
// that declares no stream handler cannot stream, so a stream operation over it
// is refused with `service.ErrNotStreaming` — never silently answered with
// nothing.
//
// What this file deliberately does NOT do: it does not register a rendezvous
// record. Serving and publishing are different lifecycles with different
// failure modes, so the REGISTER half lives in its own door,
// navi/serviceregister.go (`WithServiceRegistration`, ADR 0064 decision 4): a
// navi that declares no registration stays direct-only and this file is
// unchanged (discovery is the operator's declaration, ADR 0064 decision 4).

// ServiceOp is one operation a navi's served service declares: the name of an
// ALREADY-DECLARED tool, and the KIND of operation it becomes (ADR 0064 open
// question 1's (name, kind, tool) shape, extended with the kind by NAVI-946,
// which settles open question 2). The name is the tool's own — a navi provider
// does not rename — and the descriptor is the tool's own `tool.Def`, so one
// schema serves both surfaces (ADR 0032 decision 1).
//
// Build one with Op (request/response) or Stream (a subscription), which is how
// the exposed set reads off `main.go` with nothing to translate.
type ServiceOp struct {
	// Tool is the name of an already-declared tool (n.Tools) the operation
	// serves. It is the operation's name too: no renaming.
	Tool string
	// Kind is the operation's declared shape (ADR 0063 decision 1): empty and
	// service.OpKindResponse are request/response — one call, one result — and
	// service.OpKindStream declares a subscription answered by chunk frames
	// terminated by an end frame. The declared kind decides the dispatch.
	Kind service.OpKind
}

// Op declares a REQUEST/RESPONSE operation over the named tool: one call, one
// result frame. It is the default shape, so it is what most of a declaration is.
func Op(tool string) ServiceOp { return ServiceOp{Tool: tool} }

// Stream declares a STREAM operation over the named tool (ADR 0063 decision 1):
// a subscription whose chunks are yielded by the tool's `tool.StreamHandler` and
// terminated by an end frame. A tool that declares no stream handler cannot
// stream, so a call is refused with `service.ErrNotStreaming` rather than
// silently answered with nothing.
func Stream(tool string) ServiceOp { return ServiceOp{Tool: tool, Kind: service.OpKindStream} }

// WithService declares that this navi SERVES a service (ADR 0064 decision 2):
// the navi composes a `service.Declaration` from a subset of the tools it
// already declares, and serves it over `/opennavi/service/1.0.0` on its own
// peer host.
//
// Nothing is exposed by default. A navi that calls no WithService serves no
// service, and a navi that declares one but no host cannot serve it: the exposed
// set is what `main.go` names, never a consequence of declaring a host (ADR 0032
// decision 8). An empty name declares no service — the fail-closed default.
//
// name is the service name a consumer addresses (`discord`); ops are the
// operations it serves, each naming an ALREADY-DECLARED tool (n.Tools) and the
// kind it becomes (`navi.Op`, `navi.Stream`). An operation is named by its tool
// and carries that tool's own `tool.Def`, so a consumer maps it 1:1 to a tool
// with the same name and the same argument schema — one schema, not two (ADR
// 0032 decision 1). The declaration's version is the navi's own version
// (WithVersion), because the service a navi serves is the navi.
//
// The spelling is U6's to choose and record (ADR 0064 open questions 1-2); the
// constraint was fixed — a subset of already-declared tools, `tool.Def` reused.
// The chosen form is deliberately the narrowest: NO RENAMING, so the operation a
// consumer sees is exactly the tool the author declared and the exposed surface
// reads off `main.go` with nothing to translate; the KIND is the only thing the
// spelling adds, and it is what lets a stream be DECLARED rather than guessed
// (ADR 0063 decision 1). A declaration naming no operations, or a tool the navi
// does not declare, fails the run at assembly rather than serving something
// nobody meant (ADR 0033).
func WithService(name string, ops ...ServiceOp) Option {
	return func(n *Navi) {
		n.serviceName = strings.TrimSpace(name)
		n.serviceOps = append([]ServiceOp(nil), ops...)
	}
}

// ServiceDeclaration reports the declaration this navi serves, or nil when it
// declares no service. It is the operator-facing answer to "what does this navi
// expose?", which is otherwise readable only in `main.go` and the logs (ADR 0064
// open question 3 leaves the portal-side view to the portal lane; this is the
// fact such a view would read).
func (n *Navi) ServiceDeclaration() *service.Declaration {
	if n.serviceDecl == nil {
		return nil
	}
	cp := *n.serviceDecl
	cp.Operations = append([]service.Operation(nil), n.serviceDecl.Operations...)
	return &cp
}

// ServiceCapabilities returns the capability each operation of a served
// declaration is authorized as (ADR 0064 decision 3): `call:<service>.<op>`.
// They join the navi's compiled ceiling when it declares the service, so a
// policy grant naming one is inside the ceiling by construction and a grant
// naming an operation the navi does not serve is outside it — the referential
// rule, enforced the same way every other capability is.
func ServiceCapabilities(d *service.Declaration) []Capability {
	if d == nil {
		return nil
	}
	out := make([]Capability, 0, len(d.Operations))
	for _, op := range d.Operations {
		out = append(out, CallOp(d.ServiceName(), op.Name))
	}
	return out
}

// serviceDeclaration composes the declaration the navi serves, or nil when it
// declares no service. Every operation is a declared tool: its name is the
// tool's, its Def is the tool's, and its KIND is the one the declaration named —
// `navi.Op` (request/response) or `navi.Stream` (a subscription), which the
// handshake's welcome advertises so a consumer knows an operation's shape BEFORE
// it calls one (ADR 0063 decision 1).
//
// A stream operation is admitted over a tool whether or not the tool declares a
// `tool.StreamHandler`: the tool's streaming half is OPTIONAL, and where the two
// declarations disagree the SERVING CORE refuses the call with
// `service.ErrNotStreaming` (ADR 0063 decision 1 — the declared kind decides the
// dispatch). One rule, in one place: the navi provider adds no second check of
// its own, exactly as `service/server` refuses a stream against a backend that
// cannot stream.
func (n *Navi) serviceDeclaration() (*service.Declaration, error) {
	name := strings.TrimSpace(n.serviceName)
	if name == "" {
		return nil, nil
	}
	if len(n.serviceOps) == 0 {
		return nil, fmt.Errorf("%w: service %q declares no operations; name the tools it exposes", ErrInvalid, name)
	}
	decl := &service.Declaration{Name: name, Version: n.version}
	for _, declared := range n.serviceOps {
		toolName := strings.TrimSpace(declared.Tool)
		t, ok := n.Tools.Get(toolName)
		if !ok {
			return nil, fmt.Errorf("%w: service %q: operation %q is not a declared tool (ADR 0064 decision 2: the exposed set is a subset of what the navi declares)", ErrInvalid, name, toolName)
		}
		kind := declared.Kind
		if kind == "" {
			kind = service.OpKindResponse
		}
		decl.Operations = append(decl.Operations, service.Operation{
			Name: t.Def.Name,
			Kind: kind,
			Def:  t.Def,
		})
	}
	// The declaration IS the contract (ADR 0032 decision 1), so a malformed one
	// — a duplicate operation, no operation, an operation with no schema — is a
	// configuration error at assembly rather than a surprise at the first call.
	if err := decl.Validate(); err != nil {
		return nil, fmt.Errorf("navi: %w", err)
	}
	return decl, nil
}

// ensureService composes and caches the served declaration, so the derived
// capability ceiling can include its operations. It is idempotent and runs at
// Validate AND at assembly, so a navi that is only validated reports the same
// policy Run would compile — a role granting `call:<svc>.<op>` cannot fail one
// and pass the other (ADR 0033).
func (n *Navi) ensureService() error {
	decl, err := n.serviceDeclaration()
	if err != nil {
		return err
	}
	n.serviceDecl = decl
	return nil
}

// serviceProvider serves the navi's declared service. It is a
// connector.Connector so it starts, stops and reports health like every other
// door — but the navi builds it, because a navi provider is the navi itself
// rather than a component an author adds (the peerHost precedent).
type serviceProvider struct {
	name string
	decl service.Declaration
	srv  *server.Server
	// adapter is the libp2p bridge that hands an inbound stream on
	// service.ProtocolID to the serving core.
	adapter *p2p.Adapter
	// peerID is the PeerID a consumer dials, captured at build time from the
	// navi's own host so the health view names the provider's identity without
	// reaching through the host.
	peerID string

	started bool
}

// Name identifies the provider in diagnostics and the health view.
func (p *serviceProvider) Name() string { return "service" }

// Addr is what the health view shows for the provider: the service name and the
// PeerID a consumer dials. It is the provider's identity rather than a listen
// address — the navi's host already reports where it listens.
func (p *serviceProvider) Addr() string { return p.name + " on " + p.peerID }

// Declaration returns the declaration this provider serves.
func (p *serviceProvider) Declaration() service.Declaration { return p.decl }

// Start registers the service protocol's stream handler on the navi's host. It
// is idempotent-safe to call once, like the adapter it wraps.
func (p *serviceProvider) Start(context.Context, connector.Deps) error {
	p.adapter.Start()
	p.started = true
	return nil
}

// Stop removes the stream handler. A stream already being served runs to its own
// end; the host closes in-flight streams when it closes.
func (p *serviceProvider) Stop() error {
	if !p.started {
		return nil
	}
	p.adapter.Stop()
	p.started = false
	return nil
}

// serviceProviderFor builds the provider a navi declared, or nil when it
// declared none. It requires the peer host — there is no service protocol
// without a libp2p host to speak it on — and a trust source, because a caller's
// key must be PINNED before its call verifies (ADR 0042 decision 2). Failing
// here names the missing declaration rather than the symptom, the discipline
// peerLinkFor follows.
func (n *Navi) serviceProviderFor() (*serviceProvider, error) {
	if n.serviceDecl == nil {
		return nil, nil
	}
	if n.peerHost == nil || n.peerHost.Host() == nil {
		return nil, fmt.Errorf("%w: serving %q requires WithPeerHost (there is no service protocol without a host to speak it on)", ErrInvalid, n.serviceDecl.ServiceName())
	}
	if n.trust == nil {
		return nil, fmt.Errorf("%w: serving %q requires a trust source (a caller's key must be pinned to verify it)", ErrInvalid, n.serviceDecl.ServiceName())
	}
	srv, err := server.New(server.Config{
		Declaration: *n.serviceDecl,
		Backend:     serviceBackend{registry: n.registry, log: n.log},
		// Identity first, then policy (ADR 0064 decision 3): the signature is
		// checked against the key this navi PINS, and only then is the compiled
		// policy asked about the operation.
		Verify: n.serviceVerifier(),
		Allow:  n.serviceGate(n.serviceDecl.ServiceName()),
	})
	if err != nil {
		return nil, fmt.Errorf("navi: service %q: %w", n.serviceDecl.ServiceName(), err)
	}
	adapter, err := p2p.New(n.peerHost.Host(), srv, p2p.WithLogger(n.log))
	if err != nil {
		return nil, fmt.Errorf("navi: service %q: %w", n.serviceDecl.ServiceName(), err)
	}
	return &serviceProvider{
		name:    n.serviceDecl.ServiceName(),
		decl:    *n.serviceDecl,
		srv:     srv,
		adapter: adapter,
		peerID:  n.peerHost.PeerID(),
	}, nil
}

// serviceBackend dispatches a served operation to the navi's OWN runtime tool
// registry (ADR 0064 decision 5): a declared operation reaches the same handler
// the navi's own thoughts call, so the provider's backend IS the navi's
// capability surface and there is no second implementation to keep in step.
//
// The serving core has already verified the caller and validated the arguments
// against the operation's declared schema, so this is a dispatch and nothing
// else. An operation the registry does not have ACTIVE — one the compiled
// permission ceiling excludes — is refused by the registry, so the ceiling
// bounds the service exactly as it bounds a thought.
type serviceBackend struct {
	registry *registry.Registry
	log      *slog.Logger
}

// Call implements server.Backend: one request/response operation.
func (b serviceBackend) Call(ctx context.Context, caller principal.Ref, operation string, args map[string]any) (string, error) {
	if b.registry == nil {
		return "", fmt.Errorf("%w: the tool registry is not assembled", ErrInvalid)
	}
	raw := json.RawMessage("{}")
	if len(args) > 0 {
		encoded, err := json.Marshal(args)
		if err != nil {
			return "", fmt.Errorf("%w: operation %q arguments: %v", ErrInvalid, operation, err)
		}
		raw = encoded
	}
	// The call acts as the VERIFIED caller (ADR 0053 decision 2): a tool that
	// reads its subject from the context — the memory tools do — acts as the
	// principal whose call this is, not as the navi.
	return b.registry.Dispatch(thought.WithOrigin(ctx, caller), operation, raw)
}

// Stream implements server.StreamBackend: one DECLARED STREAM operation,
// answered by the tool's own subscription half. It is the seam that turns a
// navi tool's streaming handler into a subscription — sink-per-chunk, return on
// close (ADR 0063 decisions 1-3) — and it adds nothing of its own: the serving
// core has already verified the caller and validated the arguments against the
// declared schema, and the registry applies the same active-set (compiled
// ceiling) check it applies to a dispatch, so the ceiling bounds a stream
// exactly as it bounds a thought.
//
// A tool that declares no stream handler cannot stream: the registry's refusal
// is mapped to `service.ErrNotStreaming` (this package does not import
// `service/server`), so the consumer sees the protocol's own named refusal
// rather than an empty answer or a chunkless clean end. The mapping is the only
// translation here — one vocabulary, one refusal.
func (b serviceBackend) Stream(ctx context.Context, caller principal.Ref, operation string, args map[string]any, sink server.StreamSink) error {
	if b.registry == nil {
		return fmt.Errorf("%w: the tool registry is not assembled", ErrInvalid)
	}
	raw := json.RawMessage("{}")
	if len(args) > 0 {
		encoded, err := json.Marshal(args)
		if err != nil {
			return fmt.Errorf("%w: operation %q arguments: %v", ErrInvalid, operation, err)
		}
		raw = encoded
	}
	// The stream acts as the VERIFIED caller, exactly as a call does.
	err := b.registry.DispatchStream(thought.WithOrigin(ctx, caller), operation, raw, sink)
	if errors.Is(err, registry.ErrNotStreaming) {
		return fmt.Errorf("%w: %q", service.ErrNotStreaming, operation)
	}
	return err
}

// serviceVerifier verifies a call's signature against the key THIS navi PINS for
// the named caller (ADR 0042 decision 2; ADR 0064 decision 3). The key the call
// CARRIED only identifies which pin to use; it never establishes trust by being
// present. An unpinned caller is refused — a call does not onboard trust, exactly
// as a discovered record does not.
func (n *Navi) serviceVerifier() service.CallerVerifier {
	return func(caller principal.Ref, payload, sig []byte) error {
		if n.trust == nil {
			return fmt.Errorf("%w: no trust source is declared, so no caller is pinned", ErrInvalid)
		}
		p, err := n.trust.Resolve(caller)
		if err != nil {
			return err
		}
		key := keyOf(p)
		if key == nil {
			return fmt.Errorf("%w: %s holds no Ed25519 key to verify a call against", ErrUnauthenticated, caller)
		}
		if !ed25519.Verify(key, payload, sig) {
			return fmt.Errorf("%w: call signature does not verify for %s", ErrUnauthenticated, caller)
		}
		return nil
	}
}

// serviceGate is the navi provider's admission gate (ADR 0064 decision 3): the
// navi's OWN compiled policy, consulted for `call:<service>.<op>` — may this
// verified principal call this operation of this service? It is the same engine
// that decides `act:` on the object surface, so the rules are ADR 0021 decision
// 11's unchanged: default deny, an explicit deny wins, an allow is required, and
// the result intersects the compiled ceiling.
//
// The gate is asked about the operation the call CLAIMS, before the declaration
// is consulted, so an operation the navi does not serve has no capability in the
// ceiling and is refused by policy — and it is wired onto the EXISTING
// `server.Config.Allow` seam, so a navi provider needs no admission mechanism and
// no policy code of its own.
func (n *Navi) serviceGate(serviceName string) server.CallerAllowed {
	return func(caller principal.Ref, operation string) error {
		if n.policy == nil {
			return fmt.Errorf("%w: the navi has no compiled policy", ErrInvalid)
		}
		// The verified caller is resolved through the navi's own trust sources
		// (claims and group membership included), so the decision is made about
		// the identity the trust source supplies and never about what the call
		// asserted (ADR 0021 decision 4).
		who, err := n.principalFor(caller)
		if err != nil {
			return err
		}
		cap := CallOp(serviceName, operation)
		ctx := RequestContext{
			Principal: who,
			Now:       time.Now(),
			Transport: "libp2p",
			Channel:   "service",
		}
		// The served-service gate goes through the one decision seam (U4,
		// ADR 0060 decision 2), so a runtime document declared on a serving
		// navi is the authority here too. A navi that serves no service
		// declares no operation, so its ceiling is unchanged.
		d := n.decide(who, cap, ctx, nil)
		if !d.Allowed {
			return fmt.Errorf("%s: %s", cap, d.Reason)
		}
		return nil
	}
}

// setServiceProvider / runningServiceProvider guard the provider field the way
// setPeerHost does: serve assigns it from the run goroutine.
func (n *Navi) setServiceProvider(p *serviceProvider) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.serviceProvider = p
}

func (n *Navi) runningServiceProvider() *serviceProvider {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.serviceProvider
}

// compile-time checks: the provider is a door like every other, and the backend
// is the serving core's own seam.
var (
	_ connector.Connector  = (*serviceProvider)(nil)
	_ server.Backend       = serviceBackend{}
	_ server.StreamBackend = serviceBackend{}
)
