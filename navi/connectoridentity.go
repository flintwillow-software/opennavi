package navi

import (
	"context"
	"errors"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
	"github.com/flintwillow-software/opennavi/principal"
)

// This file is the navi's half of the connector author-identity seam (ADR
// 0068 decision 3): the composition root that hands a connector a resolver so
// the evidence it presents — a provider namespace and a stable account subject
// — is answered from the navi's own trust directory. The connector never sees
// the trust document, and the navi owns resolution, refusal and the ledger
// entry, exactly as ADR 0022 decision 8 has the navi resolve trust for a
// portal.

// connectorIdentityResolver adapts the navi's compiled trust sources to the
// connector.IdentityResolver seam (ADR 0068 decision 3). It answers with the
// principal a declared (provider, subject) link names, a MISS when no link
// matches, and a resolution FAILURE when the directory could not be read — the
// three answers the seam distinguishes (fail closed, never a default
// principal).
type connectorIdentityResolver struct{ trust *TrustSources }

// ResolveIdentity implements connector.IdentityResolver. A link that matches
// is a hit; ErrUnknownPrincipal is a MISS rather than an error (ADR 0068
// decision 6), so the caller falls back to the subscription's declared service
// principal or drops the event per its declaration; any other error is a
// resolution FAILURE the caller fails closed on exactly as a miss. The trust
// ledger entry is written by TrustSources.ResolveExternal, not here.
func (r connectorIdentityResolver) ResolveIdentity(ctx context.Context, id connector.ExternalIdentity) (principal.Ref, bool, error) {
	if r.trust == nil {
		return principal.Ref{}, false, nil
	}
	p, err := r.trust.ResolveExternal(ctx, id.Provider, id.Subject, time.Now())
	switch {
	case err == nil:
		return p.Ref(), true, nil
	case errors.Is(err, ErrUnknownPrincipal):
		return principal.Ref{}, false, nil
	default:
		return principal.Ref{}, false, err
	}
}

// connectorIdentityResolver returns the resolver a connector receives through
// connector.Deps.Identity, or nil when the navi declared no source that can
// resolve a link.
//
// Nil is MEANINGFUL, not merely absent: connector.CheckRequireKnownAuthor
// refuses a subscription that requires a known author when the navi composed
// no resolver (ADR 0068 decision 4), because such a subscription would drop
// every event it serves. A navi whose sources only resolve REFERENCES — an
// inline principal set, an OIDC source with no directory wired — can never
// answer a link, so handing it a resolver that always misses would silently
// turn that refusal off and swallow the whole inbound path. So a resolver is
// composed only when at least one declared source is a LinkSource.
func (n *Navi) connectorIdentityResolver() connector.IdentityResolver {
	if n.trust == nil {
		return nil
	}
	for _, s := range n.trust.Sources() {
		if _, ok := s.(LinkSource); ok {
			return connectorIdentityResolver{trust: n.trust}
		}
	}
	return nil
}

// Compile-time check: the adapter satisfies the seam a connector presents
// (ADR 0068 decision 3), satisfied structurally so the connector package
// imports no navi (ADR 0004 rule 2).
var _ connector.IdentityResolver = connectorIdentityResolver{}
