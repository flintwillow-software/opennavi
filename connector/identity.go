package connector

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the connector inbound AUTHOR-IDENTITY seam (ADR 0068): the
// contract by which a connector hands up EVIDENCE about who caused an inbound
// event, and the navi resolves that evidence to a principal through its trust
// directory. It is the connector half of ADR 0068 decision 3 — a connector
// presents `(provider, subject)` and receives a `principal.Ref` back (or a
// refusal); it never names a principal itself and never holds the link table,
// because a connector that could resolve identity would be a second policy
// engine beside the navi's.
//
// The seam is deliberately shaped like `portal.Authenticator` (ADR 0022
// decision 8): the navi satisfies it structurally, so this package imports no
// navi (ADR 0004 rule 2) and an out-of-repo connector author inherits nothing
// but the interface.
//
// What the seam does NOT do: it adds no capability and no policy (ADR 0068
// decision 2). A resolved author is a fact about who acted; authorization still
// runs against the compiled policy as that principal, with ADR 0021 decision
// 11's rules unchanged.

// ChannelConnector is the OriginInfo.Channel every connector inbound event
// carries: a KIND of input channel, like the peer path's "peer" and the
// console's "console", never a provider room id (ADR 0021 decision 9). The
// provider's own location (a guild, a repo, a project) rides the event's
// Context and Metadata, which are descriptive rather than the policy
// vocabulary a condition scopes on (ADR 0060).
const ChannelConnector = "connector"

// MetadataAuthorPrincipal is the thought metadata key that carries the RESOLVED
// author principal (ADR 0068 decision 5). It is present only on a link hit: its
// absence is what lets a reader tell a resolved human from the
// service-principal fallback, which is the whole point of recording it beside
// Metadata["principal"] (the principal the thought ACTS as) rather than instead
// of it.
const MetadataAuthorPrincipal = "author_principal"

// ExternalIdentity is the EVIDENCE a connector hands up about the author of one
// inbound event (ADR 0068 decision 3): facts about the request it received,
// never an assertion of identity. The navi decides what it means.
type ExternalIdentity struct {
	// Provider is the namespace of the service the account lives on
	// ("discord", "github", "huly", "oidc"): the provider half of a trust-store
	// link (ADR 0068 decision 1). It is the connector's own name for its
	// service.
	Provider string
	// Subject is the STABLE account identifier on that provider — a Discord
	// snowflake, a GitHub numeric user id, a Huly account id — never a display
	// name or a handle its owner can change (ADR 0068 decision 1). It is the
	// other half of the link key.
	Subject string
	// Display is the author's human-readable name, for the prompt and the
	// ledger. It is NEVER part of the link key: it is mutable and unverified,
	// so two accounts may share one and an account may change it.
	Display string
}

// IsZero reports whether the evidence names no ACCOUNT at all — an event whose
// payload carries no author (a Huly issue assignment, for one). The SUBJECT is
// what decides it: a link key needs both halves, so a provider with no subject
// is not an account and resolves to nothing (ADR 0068 decision 1). A zero
// ExternalIdentity is never handed to the resolver; the caller keeps the
// declared service principal.
func (e ExternalIdentity) IsZero() bool { return e.Subject == "" }

// IdentityResolver resolves the evidence a connector hands up to a principal
// through the navi's trust directory (ADR 0068 decision 3). The navi satisfies
// it structurally; a connector never implements it.
//
// It fails closed in the same sense as portal.Authenticator: the zero answer is
// "not linked", and an error is a resolution failure — never a default
// principal.
type IdentityResolver interface {
	// ResolveIdentity returns the principal a provider account is linked to.
	//
	// linked is false when no link matches the evidence: that is a MISS, not an
	// error, and the caller falls back to the subscription's declared service
	// principal or drops the event per the subscription (ADR 0068 decision 6).
	//
	// An error is a resolution FAILURE — the directory could not be read. The
	// caller treats it exactly as a miss (fail closed, never guess), and it is
	// the resolver's job to record the refusal in the trust ledger (ADR 0021
	// decision 12).
	ResolveIdentity(ctx context.Context, id ExternalIdentity) (principal.Ref, bool, error)
}

// IdentityResolverFunc adapts a function to IdentityResolver, mirroring
// portal.AuthenticatorFunc: it is what a test or a small composition uses to
// satisfy the seam without a type of its own.
type IdentityResolverFunc func(ctx context.Context, id ExternalIdentity) (principal.Ref, bool, error)

// ResolveIdentity implements IdentityResolver.
func (f IdentityResolverFunc) ResolveIdentity(ctx context.Context, id ExternalIdentity) (principal.Ref, bool, error) {
	return f(ctx, id)
}

// AuthorRequest is one inbound event's author question: the subscription's
// resolution declaration, the service principal it falls back to, the evidence
// the connector hands up, and the binding facts OriginInfo records.
type AuthorRequest struct {
	// Resolve is the subscription's opt-in (ADR 0068 decision 4). False = the
	// connector behaves exactly as it did before the seam existed: no link is
	// consulted and the thought acts as Service.
	Resolve bool
	// RequireKnown is the subscription's stricter opt-in: with Resolve set, a
	// miss DROPS the event rather than falling back to Service (ADR 0068
	// decision 6). Ignored when Resolve is false.
	RequireKnown bool
	// Service is the subscription's declared service principal (ADR 0023
	// decision 2): the origin when no resolution is declared, and the fallback
	// on a miss. A zero Ref means the connector's own principal, which the
	// caller resolves before it builds the request.
	Service principal.Ref
	// Identity is the evidence the connector hands up. Ignored when Resolve is
	// false or when the event carries no author.
	Identity ExternalIdentity
	// Transport names how the request arrived — the connector's own name for
	// its service ("discord", "github", "huly"). It is the transport half of
	// OriginInfo (ADR 0021 decision 9), matching the peer path's "libp2p".
	Transport string
	// Channel names the KIND of input channel the intent came through. For a
	// connector inbound event it is always "connector" — a kind, like the peer
	// path's "peer" and the console's "console", never a provider room id. The
	// provider's own location (a guild, a repo, a project) rides the event's
	// Context and Metadata, which are descriptive, not the policy vocabulary a
	// condition scopes on (ADR 0060).
	Channel string
	// At is when the event was admitted.
	At time.Time
}

// AuthorAttribution is what the shared seam decided about one inbound event's
// author (ADR 0068 decisions 5 and 6).
type AuthorAttribution struct {
	// Origin is the principal the thought ACTS as: the resolved author on a
	// link hit, else the subscription's declared service principal.
	Origin principal.Ref
	// Author is the resolved author principal, non-zero ONLY on a link hit. It
	// is what the caller records as Metadata[MetadataAuthorPrincipal].
	Author principal.Ref
	// Info is the OriginInfo the thought carries — the binding facts, which are
	// the same on a hit and a miss: the identity is Origin, the facts are how
	// the request arrived (ADR 0021 decision 9).
	Info thought.OriginInfo
	// Drop reports that the event must not be enqueued at all: the subscription
	// requires a known author and no link resolved (ADR 0068 decision 6).
	Drop bool
}

// AttributeAuthor resolves one inbound event's author and decides which
// principal the resulting thought acts as (ADR 0068 decisions 5 and 6).
//
// It is the ONE place a connector decides attribution, so all three connectors
// answer the question the same way and a change to the rule lands once. A link
// hit attributes the thought to the resolved human; a miss falls back to the
// subscription's declared service principal, or drops the event when the
// subscription requires a known author. Every miss is logged (ADR 0068
// decision 6); the trust-ledger entry is the resolver's to write, since the
// connector cannot reach the ledger.
//
// The caller records the result on the thought — Origin, OriginInfo, and
// Metadata[MetadataAuthorPrincipal] on a hit — and treats a Drop as HANDLED
// rather than as an error: a missing link is an operator's omission, not a
// transient failure, and retrying it every poll would only spam.
func AttributeAuthor(ctx context.Context, deps Deps, req AuthorRequest) AuthorAttribution {
	att := AuthorAttribution{
		Origin: req.Service,
		Info: thought.OriginInfo{
			Transport: req.Transport,
			Channel:   req.Channel,
			At:        req.At,
		},
	}
	if !req.Resolve || deps.Identity == nil || req.Identity.IsZero() {
		return att
	}
	ref, linked, err := deps.Identity.ResolveIdentity(ctx, req.Identity)
	switch {
	case err != nil:
		// A resolution FAILURE fails closed the same way a miss does: the navi
		// could not say who acted, so it does not guess.
		logAuthorMiss(deps.Log, "connector: author identity resolution failed; failing closed", req, err)
	case !linked:
		logAuthorMiss(deps.Log, "connector: inbound author is not linked to a principal", req, nil)
	default:
		att.Origin = ref
		att.Author = ref
		return att
	}
	if req.RequireKnown {
		att.Drop = true
	}
	return att
}

// logAuthorMiss records a miss (or a resolution failure) without a credential
// and without a display name: the evidence and the outcome are what a reader
// needs, and the display name is unverified (ADR 0027 decision 5).
func logAuthorMiss(log *slog.Logger, msg string, req AuthorRequest, err error) {
	if log == nil {
		return
	}
	attrs := []any{
		"provider", req.Identity.Provider,
		"subject", req.Identity.Subject,
		"require_known_author", req.RequireKnown,
	}
	if err != nil {
		attrs = append(attrs, "err", err.Error())
	}
	log.Warn(msg, attrs...)
}

// CheckRequireKnownAuthor refuses a subscription declaration this navi cannot
// serve, at COMPOSITION time rather than as a silent runtime surprise (ADR
// 0068 decisions 4 and 6).
//
// A subscription that REQUIRES a known author makes an unresolved inbound
// event drop rather than fall back to the declared service principal. That is
// only meaningful when the navi actually resolves authors: with no resolver
// composed, `Deps.Identity` is nil, every event is a miss, and the subscription
// would drop every event it serves — a declaration that silently swallows its
// whole inbound path. So it is refused here, where the connector is composed,
// rather than discovered as missing work.
//
// name is the subscription's declared name (it is what the error must name so
// the author can find it among the declared bindings). resolve and requireKnown
// are the subscription's own two flags; hasResolver reports whether the navi
// composed an IdentityResolver (Deps.Identity != nil).
//
// The check lives in the contract package because all three connectors answer
// it the same way: a change to the rule lands once, exactly as with
// AttributeAuthor (ADR 0004 rule 2 — stdlib + contract only).
func CheckRequireKnownAuthor(name string, resolve, requireKnown, hasResolver bool) error {
	if requireKnown && !resolve {
		// RequireKnownAuthor is documented as ignored unless ResolveAuthor is
		// set, so this pair is a declaration that does nothing — refused for the
		// same reason a blank scope entry is: it declares nothing.
		return fmt.Errorf("subscription %q: RequireKnownAuthor is set without ResolveAuthor; it would have no effect", name)
	}
	if requireKnown && !hasResolver {
		// The real trap: it would drop EVERY event, because nothing can resolve
		// an author when no resolver is composed (ADR 0068 decision 4).
		return fmt.Errorf("subscription %q: RequireKnownAuthor needs an identity resolver, but the navi composed none (ADR 0068 decision 4)", name)
	}
	return nil
}
