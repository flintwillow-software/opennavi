package navi

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
)

// This file is the trust half of ADR 0021 decisions 4 and 6-8: where identity
// data comes from. A navi declares its trust sources at compile time (decision
// 6); each resolves its contents at runtime. A trust source supplies identity
// and claims and NEVER policy (decision 7) — policy is compiled (NAVI-399),
// and resolution cannot introduce a capability.
//
// Three forms exist, matching decision 6: principals declared inline
// (Principals), an OIDC identity provider (OIDC), and a keyed trust store
// (FileTrustStore). A navi composes them in one ordered TrustSources set, so
// an unreachable identity provider never disables the compiled principals that
// remain — the accepted break-glass.
//
// ADR 0068 adds a second QUESTION a source may answer: not only "who is this
// reference", but "which principal does this provider account belong to". A
// source that can answer it implements LinkSource (beside BearerSource), and
// TrustSources.ResolveExternal walks the same ordered set for a link the way
// Resolve walks it for a reference. The link is identity data and never a
// permission (decision 2); resolving one says who acted and grants nothing.
//
// Decision 9 unifies OIDC with the same vocabulary: a verified token names an
// ACCOUNT — `oidc:<issuer>` and the token's subject — and the principal is the
// one the directory links it to, so VerifyToken consults the link index rather
// than minting a reference from the token's claims. An OIDC login is then one
// more link on a `user:<name>` principal, in the same vocabulary as a Discord
// or GitHub account, and the principal's reference does not move when the IdP
// or its subject claim changes.

// Trust-source errors. Callers test with errors.Is.
var (
	// ErrTrustSource is a trust source that is misconfigured or cannot answer
	// (an unreachable identity provider, a store that cannot be read). It is
	// distinct from ErrUnknownPrincipal: the source could not decide, rather
	// than deciding "no".
	ErrTrustSource = errors.New("navi: trust source unavailable")
	// ErrInvalidTrustStore is a keyed trust store document that does not
	// describe principals.
	ErrInvalidTrustStore = errors.New("navi: invalid trust store")
)

// TrustSources is the compiled, ordered set of trust sources a navi declares
// (ADR 0021 decision 6). Resolution walks the sources in declaration order and
// returns the first hit. A source that errors never masks one that knows the
// reference — so the compiled inline principals remain the break-glass when an
// identity provider is unreachable (ADR 0021, "Consequences").
//
// A principal a CREDENTIAL resolved is remembered briefly (see
// ResolvedCacheTTL): an OIDC principal is derived from a token, not looked up,
// so its claims cannot be recovered from a bare reference — the identity has to
// survive from the authentication to the authorization that follows it.
type TrustSources struct {
	mu      sync.RWMutex
	sources []TrustSource
	// resolved caches principals a credential resolved, keyed by reference.
	// Only VerifyToken populates it; a reference resolved from a store is
	// cheap and stays uncached, so a revocation there takes effect at once.
	resolved map[principal.Ref]resolvedPrincipal
	// resolvedLinks caches principals an EXTERNAL LINK resolved, keyed by
	// (provider, subject). It is populated only by ResolveExternal, and only
	// for the same reason resolved is: a link carries the principal's CLAIMS
	// and GROUPS, which the authorization that follows the resolution needs —
	// a link resolution is not a bare lookup the way a store reference is, so
	// the answer has to survive from the resolution to the authorization.
	// Unlike a reference it IS cached, and that is the deliberate asymmetry:
	// a store-resolved reference stays uncached so a revocation lands at once,
	// while a link is remembered for the same short ResolvedCacheTTL a
	// credential is, so a revocation is masked by at most that window.
	resolvedLinks map[trustIdentityKey]resolvedPrincipal
	// ledger records the trust decisions the navi makes (ADR 0021 decision 12,
	// ADR 0027). It is operator-facing and separate from the interaction
	// record; the authenticator appends to it.
	ledger *TrustLedger
}

// ResolvedCacheTTL bounds how long a principal a bearer token resolved to is
// reused for its reference. The window is short because a remembered principal
// outlives a revocation by at most this long; the gateway re-authenticates per
// request, so the entry exists to carry identity from one request's
// authentication to its own authorization, not to keep a session alive.
const ResolvedCacheTTL = 30 * time.Second

// resolvedPrincipal is one remembered principal and when it stops being used.
type resolvedPrincipal struct {
	principal *Principal
	expires   time.Time
}

// NewTrustSources builds the ordered set. A nil source is refused rather than
// skipped, so a misconfigured declaration fails loudly at assembly.
func NewTrustSources(sources ...TrustSource) (*TrustSources, error) {
	ts := &TrustSources{ledger: NewTrustLedger(0)}
	for _, s := range sources {
		if err := ts.Add(s); err != nil {
			return nil, err
		}
	}
	return ts, nil
}

// Ledger returns the trust ledger this set records decisions into (ADR 0027).
// It is never nil for a set built by NewTrustSources.
func (ts *TrustSources) Ledger() *TrustLedger {
	if ts == nil {
		return nil
	}
	return ts.ledger
}

// Add appends a source. Order is resolution order.
func (ts *TrustSources) Add(s TrustSource) error {
	if s == nil {
		return fmt.Errorf("%w: nil trust source", ErrTrustSource)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.sources = append(ts.sources, s)
	return nil
}

// Sources returns the declared sources in resolution order.
func (ts *TrustSources) Sources() []TrustSource {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return append([]TrustSource(nil), ts.sources...)
}

// BearerSource is a trust source that can also derive a principal from a
// presented bearer token (an OIDC identity provider, ADR 0021 decisions 7-8).
// The token is the credential; there is no reference to look up first.
type BearerSource interface {
	TrustSource
	// VerifyToken returns the principal a bearer token authenticates, or an
	// ErrUnauthenticated refusal.
	VerifyToken(ctx context.Context, token string, now time.Time) (*Principal, error)
}

// VerifyToken authenticates a bearer token against the first bearer-capable
// source that accepts it. No bearer source declared, or no source accepting
// the token, is ErrUnauthenticated — never a default principal.
func (ts *TrustSources) VerifyToken(ctx context.Context, token string, now time.Time) (*Principal, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("%w: empty bearer token", ErrUnauthenticated)
	}
	var last error
	for _, source := range ts.Sources() {
		bearer, ok := source.(BearerSource)
		if !ok {
			continue
		}
		p, err := bearer.VerifyToken(ctx, token, now)
		if err == nil {
			// Keep the resolved identity: an OIDC principal cannot be resolved
			// from its reference alone, and the authorization that follows this
			// authentication needs its claims and groups.
			ts.remember(p, now)
			return p, nil
		}
		last = err
	}
	if last != nil {
		return nil, last
	}
	return nil, fmt.Errorf("%w: no OIDC trust source is declared", ErrUnauthenticated)
}

// LinkResolver is the narrow half of LinkSource that answers a link and nothing
// else: the ability to resolve a declared (provider, subject) to the principal
// it names. A source that must CONSULT the link index holds this — an OIDC
// identity provider wired with the trust directory (ADR 0068 decision 9) — so
// it is handed the one question it asks rather than the rest of a trust source
// it has no use for.
type LinkResolver interface {
	// ResolveExternal returns the principal the declared (provider, subject)
	// link names, or an ErrUnknownPrincipal refusal when no link matches.
	ResolveExternal(ctx context.Context, provider, subject string, now time.Time) (*Principal, error)
}

// LinkSource is a trust source that can also resolve an EXTERNAL identity
// link: a connector hands up the evidence it observed — the namespace of the
// provider the event arrived from, and the STABLE subject of an account there
// (a discord snowflake, a github numeric id, a huly Person id) — and receives
// the principal that link names (ADR 0068 decision 3). The provider link is
// identity data, never a permission (decision 2): resolving one says WHO
// acted and grants nothing.
//
// It is deliberately the sibling of BearerSource: both answer "which principal
// is this, and what may the navi know about it", one from a presented
// credential and one from a declared link. The connector never names a
// principal itself and never holds the link table — the navi owns resolution,
// refusal, and the ledger entry.
type LinkSource interface {
	TrustSource
	// LinkResolver is the resolving half: ResolveExternal returns the principal
	// the declared (provider, subject) link names, or an ErrUnknownPrincipal
	// refusal when no link matches.
	LinkResolver
}

// TrustSchemeLink is the TrustEvent.Scheme value for a decision made by
// resolving an external identity link (ADR 0068): the mechanism is the link
// index, not a presented credential. The (provider, subject) it resolved or
// refused is carried in Detail.
const TrustSchemeLink = "link"

// ResolveExternal resolves an external identity link (ADR 0068 decision 3): it
// walks the declared sources IN ORDER and returns the first that knows the
// link. A source that does not implement LinkSource is skipped, so a navi's
// OIDC provider or its compiled inline principals cost the walk nothing. No
// source knowing the link is ErrUnknownPrincipal — fail closed, mirroring
// Resolve's walk — and a source that fails is reported inside that refusal only
// when nothing else resolved, so it can never mask a source that does know.
//
// An empty provider or subject is refused rather than matched: a link needs
// BOTH halves (ADR 0068 decision 1), and a blank half could only ever match a
// blank link, which the document refuses at load.
//
// A resolved link is remembered briefly, like a credential-resolved principal
// and for the same reason: the link carries the principal's claims and groups,
// and the authorization that follows needs them. The window is ResolvedCacheTTL
// and no longer — a link resolution is a store read whose revocation must not
// be masked by the cache for longer than a credential's is. Composed with the
// store's own reload window (ADR 0060 decision 8) that bounds a link REMOVED
// from the document: the removal lands within the reload TTL, and this cache
// serves the stale answer for at most ResolvedCacheTTL past it and never
// longer, because the remembered entry expires against the caller's now.
//
// Every decision is recorded in the trust ledger (ADR 0021 decision 12): the
// principal and the link on a hit, the link and the reason on a refusal, and
// never a credential (ADR 0027 decision 5).
func (ts *TrustSources) ResolveExternal(ctx context.Context, provider, subject string, now time.Time) (*Principal, error) {
	provider = strings.TrimSpace(provider)
	subject = strings.TrimSpace(subject)
	if provider == "" || subject == "" {
		err := fmt.Errorf("%w: an external identity link needs both a provider and a subject", ErrUnknownPrincipal)
		ts.recordLink(now, TrustRefused, principal.Ref{}, provider, subject, err.Error())
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	if p, ok := ts.rememberedLink(provider, subject, now); ok {
		ts.recordLink(now, TrustAuthenticated, p.Ref(), provider, subject, "")
		return p, nil
	}
	var unavailable error
	for _, source := range ts.Sources() {
		linker, ok := source.(LinkSource)
		if !ok {
			continue
		}
		p, err := linker.ResolveExternal(ctx, provider, subject, now)
		switch {
		case err == nil:
			ts.rememberLink(p, provider, subject, now)
			ts.recordLink(now, TrustAuthenticated, p.Ref(), provider, subject, "")
			return p, nil
		case errors.Is(err, ErrUnknownPrincipal):
			continue
		default:
			unavailable = err
		}
	}
	key := trustIdentityKey{provider: provider, subject: subject}
	err := fmt.Errorf("%w: %s", ErrUnknownPrincipal, key)
	if unavailable != nil {
		err = fmt.Errorf("%w: %s: %w", ErrUnknownPrincipal, key, unavailable)
	}
	ts.recordLink(now, TrustRefused, principal.Ref{}, provider, subject, err.Error())
	return nil, err
}

// recordLink appends a link decision to the trust ledger (ADR 0021 decision 12,
// ADR 0068 decisions 1 and 6). The event names the MECHANISM ("link"), the
// principal on a hit, and the (provider, subject) it resolved or refused —
// never a credential, and never anything else secret (ADR 0027 decision 5). A
// refusal is recorded as visibly as a hit, which is what makes a link that
// never fires measurable.
func (ts *TrustSources) recordLink(now time.Time, kind TrustEventKind, ref principal.Ref, provider, subject, reason string) {
	if ts == nil {
		return
	}
	if l := ts.Ledger(); l != nil {
		l.Append(TrustEvent{
			At: now.UTC(), Kind: kind, Principal: ref,
			Scheme: TrustSchemeLink, Detail: linkDetail(provider, subject, reason),
		})
	}
}

// linkDetail spells the link a decision was about, with the reason appended on
// a refusal. It is the link's two halves and a reason — never a credential. A
// missing half is named as missing rather than rendered as a bare colon, so a
// refusal of a blank link is legible in the ledger.
func linkDetail(provider, subject, reason string) string {
	var key string
	switch {
	case provider == "" && subject == "":
		key = "(empty link)"
	case provider == "":
		key = "(no provider):" + subject
	case subject == "":
		key = provider + ":(no subject)"
	default:
		key = provider + ":" + subject
	}
	if reason == "" {
		return key
	}
	return key + ": " + reason
}

// Resolve implements TrustSource: it returns the first source's answer, or
// ErrUnknownPrincipal when no source knows the reference. A source that fails
// (an unreachable identity provider) is reported inside ErrUnknownPrincipal
// only when nothing else resolved, so it can never mask a compiled principal.
//
// A reference a credential just resolved is answered from the remembered
// principal, so the identity data the credential carried (claims, groups) is
// available to the authorization that follows authentication.
func (ts *TrustSources) Resolve(ref principal.Ref) (*Principal, error) {
	if err := ref.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnknownPrincipal, err)
	}
	if p, ok := ts.remembered(ref, time.Now()); ok {
		return p, nil
	}
	sources := ts.Sources()
	var unavailable error
	for _, source := range sources {
		p, err := source.Resolve(ref)
		switch {
		case err == nil:
			return p, nil
		case errors.Is(err, ErrUnknownPrincipal):
			continue
		default:
			unavailable = err
		}
	}
	if unavailable != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrUnknownPrincipal, ref, unavailable)
	}
	return nil, fmt.Errorf("%w: %s", ErrUnknownPrincipal, ref)
}

// remember records a principal a credential resolved, for ResolvedCacheTTL.
func (ts *TrustSources) remember(p *Principal, now time.Time) {
	if p == nil || p.Ref().IsZero() {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.resolved == nil {
		ts.resolved = map[principal.Ref]resolvedPrincipal{}
	}
	ts.resolved[p.Ref()] = resolvedPrincipal{principal: p, expires: now.Add(ResolvedCacheTTL)}
}

// remembered returns the principal remembered for ref while it is still fresh.
func (ts *TrustSources) remembered(ref principal.Ref, now time.Time) (*Principal, bool) {
	ts.mu.RLock()
	entry, ok := ts.resolved[ref]
	ts.mu.RUnlock()
	if !ok || now.After(entry.expires) {
		return nil, false
	}
	return entry.principal, true
}

// rememberLink records a principal an external link resolved, for
// ResolvedCacheTTL — the same window and the same rationale as remember: the
// link carried claims and groups, and the authorization that follows needs
// them. The window stays short so a link revoked in the document takes effect
// within it rather than being masked by the cache.
func (ts *TrustSources) rememberLink(p *Principal, provider, subject string, now time.Time) {
	if p == nil || p.Ref().IsZero() {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.resolvedLinks == nil {
		ts.resolvedLinks = map[trustIdentityKey]resolvedPrincipal{}
	}
	ts.resolvedLinks[trustIdentityKey{provider: provider, subject: subject}] = resolvedPrincipal{
		principal: p,
		expires:   now.Add(ResolvedCacheTTL),
	}
}

// rememberedLink returns the principal remembered for a (provider, subject)
// link while it is still fresh.
func (ts *TrustSources) rememberedLink(provider, subject string, now time.Time) (*Principal, bool) {
	ts.mu.RLock()
	entry, ok := ts.resolvedLinks[trustIdentityKey{provider: provider, subject: subject}]
	ts.mu.RUnlock()
	if !ok || now.After(entry.expires) {
		return nil, false
	}
	return entry.principal, true
}

// ── OIDC identity provider ──────────────────────────────────────────────

// DefaultOIDCClockSkew absorbs a small clock difference between this host and
// the identity provider. It is deliberately small: a generous skew is a
// generous acceptance window for an expired token.
const DefaultOIDCClockSkew = 60 * time.Second

// DefaultJWKSCacheTTL is how long a fetched key set is reused. Key rotation is
// also handled on a `kid` miss, so the TTL bounds staleness rather than
// correctness.
const DefaultJWKSCacheTTL = 5 * time.Minute

// OIDCConfig configures an OIDC identity-provider trust source (ADR 0021
// decisions 6-8). The provider supplies identity and claims; the navi supplies
// policy.
type OIDCConfig struct {
	// Issuer is the expected `iss` claim and, unless JWKSURL is set, the
	// base of the discovery document. Required.
	Issuer string
	// Audience is the expected `aud` claim — the client id this navi is
	// registered as. Required: a token minted for another client is not this
	// navi's to accept.
	Audience string
	// JWKSURL overrides the key-set endpoint. Empty derives it from Issuer's
	// `/.well-known/openid-configuration`.
	JWKSURL string
	// SubjectClaim names the claim that supplies the token's SUBJECT — the
	// stable account identifier this provider's links are spelled with and,
	// when no link directory is declared, the principal's name. Default "sub",
	// which an account's owner cannot change (ADR 0068 decision 1).
	SubjectClaim string
	// PrincipalKind is the kind of the principal when the token MINTS one,
	// which it does only with no link directory declared. Default KindUser: a
	// human authenticates through an OIDC session (ADR 0021 decision 8). A
	// linked principal's kind is the one the directory's reference carries.
	PrincipalKind principal.Kind
	// Links is the trust directory this provider resolves a token's subject
	// through (ADR 0068 decision 9, option (b)): the principal is the
	// `user:<name>` whose links include `oidc:<issuer>` and the token's
	// subject, so a verified token never mints a principal reference of its
	// own. Nil declares no directory, and the source then behaves exactly as it
	// did before links existed — the same opt-in shape as decision 4. Wire it
	// to the DIRECTORY (the trust store), never to the set of trust sources
	// this provider is itself part of: the set would ask the source, the source
	// would forward, and the set would ask again.
	Links LinkResolver
	// ClockSkew absorbs clock difference on exp/nbf. Default
	// DefaultOIDCClockSkew.
	ClockSkew time.Duration
	// JWKSCacheTTL bounds how long a fetched key set is reused. Default
	// DefaultJWKSCacheTTL.
	JWKSCacheTTL time.Duration
	// HTTPClient fetches the discovery document and key set. Default a client
	// with a 10s timeout.
	HTTPClient *http.Client
	// Now overrides the clock (tests).
	Now func() time.Time
}

// OIDC is an OIDC identity-provider trust source: it verifies a bearer token
// against the provider's published keys and resolves the principal the token
// authenticates (ADR 0021 decisions 7-8). With a link directory wired
// (ADR 0068 decision 9) that principal is the one the directory links the
// token's issuer-and-subject to, and the token's claims ride along; with none,
// the principal is minted from the token's subject claim, as it was before
// links existed. Only identity and claims come from the provider — never
// policy.
type OIDC struct {
	issuer       string
	audience     string
	jwksURL      string
	subjectClaim string
	kind         principal.Kind
	links        LinkResolver
	skew         time.Duration
	cacheTTL     time.Duration
	client       *http.Client
	now          func() time.Time

	mu        sync.Mutex
	keys      []jwk
	keysAt    time.Time
	keysURL   string
	discovery string
}

// NewOIDC builds an OIDC trust source. Issuer and Audience are required.
func NewOIDC(cfg OIDCConfig) (*OIDC, error) {
	issuer := strings.TrimRight(strings.TrimSpace(cfg.Issuer), "/")
	if issuer == "" {
		return nil, fmt.Errorf("%w: OIDC issuer is required", ErrTrustSource)
	}
	if strings.TrimSpace(cfg.Audience) == "" {
		return nil, fmt.Errorf("%w: OIDC audience is required", ErrTrustSource)
	}
	o := &OIDC{
		issuer:       issuer,
		audience:     cfg.Audience,
		jwksURL:      strings.TrimSpace(cfg.JWKSURL),
		subjectClaim: strings.TrimSpace(cfg.SubjectClaim),
		kind:         cfg.PrincipalKind,
		links:        cfg.Links,
		skew:         cfg.ClockSkew,
		cacheTTL:     cfg.JWKSCacheTTL,
		client:       cfg.HTTPClient,
		now:          cfg.Now,
	}
	if o.subjectClaim == "" {
		o.subjectClaim = "sub"
	}
	if o.kind == "" {
		o.kind = principal.KindUser
	}
	if o.skew == 0 {
		o.skew = DefaultOIDCClockSkew
	}
	if o.cacheTTL == 0 {
		o.cacheTTL = DefaultJWKSCacheTTL
	}
	if o.client == nil {
		o.client = &http.Client{Timeout: 10 * time.Second}
	}
	if o.now == nil {
		o.now = time.Now
	}
	return o, nil
}

// Resolve implements TrustSource. An OIDC principal exists only as a verified
// token, so a bare reference is not resolvable here — the token is the
// credential, and VerifyToken is the entry point.
func (o *OIDC) Resolve(principal.Ref) (*Principal, error) {
	return nil, fmt.Errorf("%w: an OIDC principal is resolved from a token, not a reference", ErrUnknownPrincipal)
}

// OIDCProviderPrefix names the provider namespace an OIDC account's link lives
// in: it is followed by the issuer, so a link is spelled `oidc:<issuer>` and
// the token's subject (ADR 0068 decisions 1 and 9). The issuer is the
// namespace because it is what identifies the instance — a self-hosted
// identity provider and a hosted one do not share links (decision 1; open
// question 2's "by issuer" naming for a self-hosted or federated instance).
const OIDCProviderPrefix = "oidc:"

// linkProvider is this source's link namespace: the prefix and its own issuer.
func (o *OIDC) linkProvider() string { return OIDCProviderPrefix + o.issuer }

// ResolveExternal implements LinkResolver (ADR 0068 decision 9): the source
// answers a link for the ONE provider namespace it is the identity provider
// for — `oidc:<issuer>` — and answers it from the directory it was wired with,
// never by minting a reference from a claim. A query naming another provider,
// or one asked of a source declared with no directory, is ErrUnknownPrincipal:
// this source knows no links of its own and says so rather than guessing.
func (o *OIDC) ResolveExternal(ctx context.Context, provider, subject string, now time.Time) (*Principal, error) {
	provider = strings.TrimSpace(provider)
	subject = strings.TrimSpace(subject)
	if o.links == nil || provider != o.linkProvider() {
		return nil, fmt.Errorf("%w: %s", ErrUnknownPrincipal, trustIdentityKey{provider: provider, subject: subject})
	}
	return o.links.ResolveExternal(ctx, provider, subject, now)
}

// VerifyToken verifies a bearer token and returns the principal it
// authenticates: identity and claims from the provider, keys none (a token is
// the credential). Every failure is ErrUnauthenticated — a token that does not
// verify is never partially trusted.
func (o *OIDC) VerifyToken(ctx context.Context, token string, now time.Time) (*Principal, error) {
	header, claims, signed, signature, err := splitJWT(token)
	if err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = o.now()
	}

	// Only asymmetric algorithms are accepted. `none` is not a signature, and
	// an HMAC algorithm would let a public key double as a signing secret
	// (algorithm confusion), so both are refused by name.
	alg := strings.ToUpper(strings.TrimSpace(header.Alg))
	switch alg {
	case "RS256", "ES256":
	default:
		return nil, fmt.Errorf("%w: OIDC token alg %q is not accepted", ErrUnauthenticated, header.Alg)
	}

	keys, err := o.keySet(ctx, header.Kid, alg, now)
	if err != nil {
		return nil, err
	}
	if err := verifyJWTSignature(alg, keys, header.Kid, signed, signature); err != nil {
		return nil, err
	}

	if err := o.checkClaims(claims, now); err != nil {
		return nil, err
	}
	subject := strings.TrimSpace(stringClaim(claims, o.subjectClaim))
	if subject == "" {
		return nil, fmt.Errorf("%w: OIDC token has no %q claim", ErrUnauthenticated, o.subjectClaim)
	}
	// OIDC unification (ADR 0068 decision 9, option (b)): with a directory
	// declared, the token names an ACCOUNT — this issuer and this subject — and
	// the principal is the one the directory links it to, so the reference does
	// not move when the IdP or its subject claim changes. The reference and the
	// groups come from the directory (a link names a principal and its
	// membership), the claims from the token (ADR 0021 decision 7: the identity
	// provider supplies identity and claims), and no key: the token is this
	// session's credential. A subject with no link resolves to NOTHING — fail
	// closed, never a minted reference — so a token whose account nobody has
	// linked is useless rather than mysterious.
	if o.links != nil {
		linked, err := o.links.ResolveExternal(ctx, o.linkProvider(), subject, now)
		if err != nil {
			return nil, fmt.Errorf("%w: OIDC subject %s is not a linked principal: %w", ErrUnauthenticated, o.linkProvider(), err)
		}
		return NewResolvedPrincipalWithPolicies(linked.Ref(), stringClaims(claims), linked.Groups(), linked.Policies())
	}
	ref, err := principal.New(o.kind, subject)
	if err != nil {
		return nil, fmt.Errorf("%w: OIDC subject: %w", ErrUnauthenticated, err)
	}
	return NewResolvedPrincipal(ref, stringClaims(claims), nil)
}

// keySet returns the provider's keys, fetching and caching the key set (and,
// when needed, the discovery document). A `kid` that is not in the cached set
// forces one refetch, so a rotated key is picked up without waiting for the
// TTL.
func (o *OIDC) keySet(ctx context.Context, kid, alg string, now time.Time) ([]jwk, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	fresh := len(o.keys) > 0 && now.Sub(o.keysAt) < o.cacheTTL
	if fresh && (kid == "" || hasKeyForAlg(o.keys, kid, alg)) {
		return o.keys, nil
	}
	url := o.jwksURL
	if url == "" {
		discovered, err := o.discover(ctx)
		if err != nil {
			return nil, err
		}
		url = discovered
	}
	keys, err := o.fetchKeys(ctx, url)
	if err != nil {
		return nil, err
	}
	o.keys, o.keysAt, o.keysURL = keys, now, url
	if kid != "" && !hasKeyForAlg(keys, kid, alg) {
		return nil, fmt.Errorf("%w: OIDC key set has no %s key %q", ErrUnauthenticated, alg, kid)
	}
	return keys, nil
}

// discover reads the issuer's discovery document and returns its jwks_uri.
func (o *OIDC) discover(ctx context.Context) (string, error) {
	if o.discovery != "" {
		return o.discovery, nil
	}
	url := o.issuer + "/.well-known/openid-configuration"
	var doc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := o.getJSON(ctx, url, &doc); err != nil {
		return "", err
	}
	if strings.TrimSpace(doc.JWKSURI) == "" {
		return "", fmt.Errorf("%w: OIDC discovery at %s has no jwks_uri", ErrTrustSource, url)
	}
	o.discovery = doc.JWKSURI
	return o.discovery, nil
}

// fetchKeys reads and parses a JWKS document.
func (o *OIDC) fetchKeys(ctx context.Context, url string) ([]jwk, error) {
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := o.getJSON(ctx, url, &doc); err != nil {
		return nil, err
	}
	if len(doc.Keys) == 0 {
		return nil, fmt.Errorf("%w: OIDC key set at %s is empty", ErrTrustSource, url)
	}
	return doc.Keys, nil
}

func (o *OIDC) getJSON(ctx context.Context, url string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrTrustSource, url, err)
	}
	resp, err := o.client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrTrustSource, url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: %s returned %s", ErrTrustSource, url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrTrustSource, url, err)
	}
	return nil
}

// checkClaims enforces the token's issuer, audience, and validity window.
func (o *OIDC) checkClaims(claims map[string]any, now time.Time) error {
	if got := stringClaim(claims, "iss"); got != o.issuer {
		return fmt.Errorf("%w: OIDC issuer %q is not %q", ErrUnauthenticated, got, o.issuer)
	}
	if !audienceMatches(claims["aud"], o.audience) {
		return fmt.Errorf("%w: OIDC token is not for audience %q", ErrUnauthenticated, o.audience)
	}
	if exp, ok := numericClaim(claims, "exp"); ok {
		if now.After(exp.Add(o.skew)) {
			return fmt.Errorf("%w: OIDC token expired at %s", ErrUnauthenticated, exp.UTC())
		}
	}
	if nbf, ok := numericClaim(claims, "nbf"); ok {
		if now.Add(o.skew).Before(nbf) {
			return fmt.Errorf("%w: OIDC token is not valid before %s", ErrUnauthenticated, nbf.UTC())
		}
	}
	return nil
}

// ── JWT / JWKS primitives ───────────────────────────────────────────────

// jwtHeader is the JOSE header this source reads. alg and kid are the only
// fields that affect verification.
type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

// jwk is one JSON Web Key. Only the asymmetric shapes OIDC providers publish
// for RS256 and ES256 are read.
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// splitJWT parses the compact JWS form into its header, claims, the exact
// bytes the signature covers, and the signature.
func splitJWT(token string) (jwtHeader, map[string]any, []byte, []byte, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return jwtHeader{}, nil, nil, nil, fmt.Errorf("%w: OIDC token is not a compact JWS", ErrUnauthenticated)
	}
	headerBytes, err := base64URLDecode(parts[0])
	if err != nil {
		return jwtHeader{}, nil, nil, nil, fmt.Errorf("%w: OIDC token header: %w", ErrUnauthenticated, err)
	}
	var header jwtHeader
	if err := json.Unmarshal(headerBytes, &header); err != nil {
		return jwtHeader{}, nil, nil, nil, fmt.Errorf("%w: OIDC token header: %w", ErrUnauthenticated, err)
	}
	claimsBytes, err := base64URLDecode(parts[1])
	if err != nil {
		return jwtHeader{}, nil, nil, nil, fmt.Errorf("%w: OIDC token claims: %w", ErrUnauthenticated, err)
	}
	var claims map[string]any
	if err := json.Unmarshal(claimsBytes, &claims); err != nil {
		return jwtHeader{}, nil, nil, nil, fmt.Errorf("%w: OIDC token claims: %w", ErrUnauthenticated, err)
	}
	signature, err := base64URLDecode(parts[2])
	if err != nil {
		return jwtHeader{}, nil, nil, nil, fmt.Errorf("%w: OIDC token signature: %w", ErrUnauthenticated, err)
	}
	return header, claims, []byte(parts[0] + "." + parts[1]), signature, nil
}

// verifyJWTSignature verifies signature over signed with the key set's key for
// kid. An empty kid accepts the first key whose algorithm family matches —
// providers that publish a single key omit it.
func verifyJWTSignature(alg string, keys []jwk, kid string, signed, signature []byte) error {
	digest := sha256.Sum256(signed)
	tried := 0
	for _, key := range keys {
		if kid != "" && key.Kid != kid {
			continue
		}
		if !keyMatchesAlg(key, alg) {
			continue
		}
		tried++
		switch alg {
		case "RS256":
			pub, err := rsaPublicKey(key)
			if err != nil {
				continue
			}
			if rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], signature) == nil {
				return nil
			}
		case "ES256":
			pub, err := ecdsaPublicKey(key)
			if err != nil {
				continue
			}
			if len(signature) == 64 {
				r := new(big.Int).SetBytes(signature[:32])
				s := new(big.Int).SetBytes(signature[32:])
				if ecdsa.Verify(pub, digest[:], r, s) {
					return nil
				}
			}
		}
	}
	if tried == 0 {
		return fmt.Errorf("%w: OIDC key set has no usable %s key", ErrUnauthenticated, alg)
	}
	return fmt.Errorf("%w: OIDC token signature did not verify", ErrUnauthenticated)
}

// keyMatchesAlg reports whether a JWK can verify alg. A key's declared `alg`
// is honoured when present; its type decides otherwise.
func keyMatchesAlg(key jwk, alg string) bool {
	if key.Use != "" && key.Use != "sig" {
		return false
	}
	if key.Alg != "" && !strings.EqualFold(key.Alg, alg) {
		return false
	}
	switch alg {
	case "RS256":
		return key.Kty == "RSA"
	case "ES256":
		return key.Kty == "EC" && (key.Crv == "" || key.Crv == "P-256")
	}
	return false
}

// hasKeyForAlg reports whether the set holds a key for kid that can verify alg.
func hasKeyForAlg(keys []jwk, kid, alg string) bool {
	for _, key := range keys {
		if key.Kid == kid && keyMatchesAlg(key, alg) {
			return true
		}
	}
	return false
}

// rsaPublicKey builds an RSA public key from a JWK's n and e.
func rsaPublicKey(key jwk) (*rsa.PublicKey, error) {
	nBytes, err := base64URLDecode(key.N)
	if err != nil {
		return nil, err
	}
	eBytes, err := base64URLDecode(key.E)
	if err != nil {
		return nil, err
	}
	if len(nBytes) == 0 || len(eBytes) == 0 {
		return nil, fmt.Errorf("jwk: RSA key is missing n or e")
	}
	e := 0
	for _, b := range eBytes {
		e = e<<8 | int(b)
	}
	if e < 2 {
		return nil, fmt.Errorf("jwk: RSA exponent %d is invalid", e)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(nBytes), E: e}, nil
}

// ecdsaPublicKey builds a P-256 public key from a JWK's x and y.
func ecdsaPublicKey(key jwk) (*ecdsa.PublicKey, error) {
	xBytes, err := base64URLDecode(key.X)
	if err != nil {
		return nil, err
	}
	yBytes, err := base64URLDecode(key.Y)
	if err != nil {
		return nil, err
	}
	if len(xBytes) == 0 || len(yBytes) == 0 {
		return nil, fmt.Errorf("jwk: EC key is missing x or y")
	}
	pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(xBytes), Y: new(big.Int).SetBytes(yBytes)}
	if !pub.Curve.IsOnCurve(pub.X, pub.Y) {
		return nil, fmt.Errorf("jwk: EC point is not on P-256")
	}
	return pub, nil
}

// base64URLDecode decodes base64url with or without padding.
func base64URLDecode(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.URLEncoding.DecodeString(s)
}

// audienceMatches reports whether an `aud` claim (a string or a list) contains
// want.
func audienceMatches(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

// stringClaim reads a string claim.
func stringClaim(claims map[string]any, name string) string {
	s, _ := claims[name].(string)
	return s
}

// numericClaim reads a NumericDate claim as a time.
func numericClaim(claims map[string]any, name string) (time.Time, bool) {
	switch v := claims[name].(type) {
	case float64:
		return time.Unix(int64(v), 0), true
	case json.Number:
		secs, err := v.Int64()
		if err != nil {
			return time.Time{}, false
		}
		return time.Unix(secs, 0), true
	}
	return time.Time{}, false
}

// stringClaims collects the token's string-valued top-level claims. They are
// identity data a condition or the trust ledger may consult; never policy.
func stringClaims(claims map[string]any) map[string]string {
	out := map[string]string{}
	for name, value := range claims {
		if s, ok := value.(string); ok && s != "" {
			out[name] = s
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ── keyed trust store ───────────────────────────────────────────────────

// DefaultTrustStoreReloadTTL is how long a loaded trust store is reused. Zero
// would re-read on every resolution; this bounds the read rate while keeping a
// revocation's effect bounded by the TTL.
const DefaultTrustStoreReloadTTL = 30 * time.Second

// FileTrustStoreConfig configures a file-backed keyed trust store (ADR 0021
// decisions 6 and 8): a principals-and-keys document resolved at runtime.
type FileTrustStoreConfig struct {
	// Path is the ADR 0008 reference: an environment variable name whose
	// value is the document path, else the path itself.
	Path string
	// ReloadTTL bounds how often the document is re-read. Default
	// DefaultTrustStoreReloadTTL. A shorter TTL narrows a revocation sooner.
	ReloadTTL time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
}

// FileTrustStore is a keyed trust store backed by a document on disk: which
// principals exist, their keys, their claims, and their group membership come
// from the file, and the file is re-read so a revocation or expiry narrows
// what is accepted at runtime (ADR 0021 decisions 4 and 8). It is the "keyed
// trust store" of decision 6 in its file form; a database-backed store
// implements the same TrustSource interface. It also implements LinkSource
// (ADR 0068 decision 3): the document's `identities` entries are the reverse
// index a connector's evidence is resolved against.
//
// The document is not a secret — it holds public keys and claims — but it is a
// trust anchor, so its path is a reference (an environment variable name or a
// path) resolved at runtime like every other ADR 0008 reference.
type FileTrustStore struct {
	ref       string
	reloadTTL time.Duration
	now       func() time.Time

	mu sync.Mutex
	// dir is the parsed document — its principals, its reverse link index
	// (ADR 0068 decision 1) and the groups it defines (ADR 0060 decision 1) —
	// replaced whole on each reload, so a link or a group that disappears from
	// the document stops resolving with the rest of the document's changes
	// (ADR 0060 decision 8).
	dir      *trustStoreDirectory
	loadedAt time.Time
}

// trustStoreDoc is the document shape.
type trustStoreDoc struct {
	Principals []trustStorePrincipal `yaml:"principals"`
	// Groups is the optional `groups:` section (ADR 0060 decision 1): the KEY is
	// a group reference and the value names the group's members — principals or
	// other groups — and the policy bundles attached to the group entry
	// (decision 2a). A document without it is the flat store: membership written
	// only on each principal, which behaves exactly as it always has.
	Groups map[string]trustStoreGroup `yaml:"groups"`
}

type trustStorePrincipal struct {
	Ref        string               `yaml:"ref"`
	Claims     map[string]string    `yaml:"claims"`
	Groups     []string             `yaml:"groups"`
	Policies   []string             `yaml:"policies"`
	Keys       []trustStoreKey      `yaml:"keys"`
	Identities []trustStoreIdentity `yaml:"identities"`
}

// trustStoreGroup is one entry under the document's optional `groups:` section
// (ADR 0060 decision 1): the group's members — each a principal or another
// group — and the policy bundles attached to the group entry (decision 2a),
// which propagate to every (transitive) member. Membership is the transitive
// closure the loader computes; the loader refuses a cycle among the groups the
// document defines.
type trustStoreGroup struct {
	Members  []string `yaml:"members"`
	Policies []string `yaml:"policies"`
}

// trustStoreGroupDef is a parsed group entry plus the transitive member closure
// computed at load (ADR 0060 decision 1). closure holds the group's members and
// their members, recursively — every ref that is transitively a member of this
// group — with a defined group contributing its own closure and a leaf (a
// principal, or a group the document never defines) contributing only itself.
type trustStoreGroupDef struct {
	members  []principal.Ref
	policies []string
	closure  []principal.Ref
}

// trustStoreDirectory is a parsed trust-store document: the principals it
// declares, the reverse index of external identity links (ADR 0068 decision 1),
// and the groups it defines (ADR 0060 decision 1). It is what load caches and
// what Resolve, ResolveExternal, Refs and Group read.
type trustStoreDirectory struct {
	principals map[principal.Ref]*Principal
	links      map[trustIdentityKey]principal.Ref
	groups     map[principal.Ref]GroupEntry
}

// GroupEntry is a group the trust-store document defines (ADR 0060 decision 1):
// its DIRECT members as written (principals or other groups), the groups it is
// itself transitively a member of (its ancestors), and the policy bundles
// attached to the group entry (decision 2a). A group a principal lists but the
// document never defines is not an entry — it is a leaf reference — which is
// what keeps a flat store working unchanged.
type GroupEntry struct {
	ref      principal.Ref
	members  []principal.Ref
	groups   []principal.Ref
	policies []string
}

// Ref returns the group's own reference.
func (g GroupEntry) Ref() principal.Ref { return g.ref }

// Members returns a copy of the group's direct members, as the document wrote
// them.
func (g GroupEntry) Members() []principal.Ref { return append([]principal.Ref(nil), g.members...) }

// Groups returns a copy of the groups this group is transitively a member of,
// for a caller that needs the upward closure.
func (g GroupEntry) Groups() []principal.Ref { return append([]principal.Ref(nil), g.groups...) }

// Policies returns a copy of the policy bundles attached to the group entry
// (ADR 0060 decision 2a). They propagate to every transitive member.
func (g GroupEntry) Policies() []string { return append([]string(nil), g.policies...) }

// trustStoreIdentity is one external identity link (ADR 0068 decision 1): the
// namespace of a provider the navi receives work from, and the STABLE subject
// of an account there — a discord snowflake, a github numeric user id, a huly
// Person id, an `oidc:<issuer>/<subject>` — carried on the principal that
// account belongs to. It is identity data and never a permission (ADR 0068
// decision 2): a link says WHO acted and grants nothing.
type trustStoreIdentity struct {
	Provider string `yaml:"provider"`
	Subject  string `yaml:"subject"`
}

// trustIdentityKey is the reverse index's key: a provider namespace and the
// stable subject of an account on it (ADR 0068 decision 1). Both halves are
// trimmed of surrounding whitespace and otherwise matched EXACTLY — nothing is
// case-folded, so a provider that spells itself with case (a self-hosted
// instance named by URL) keeps its spelling, and the evidence a connector
// presents has to match what the operator wrote.
type trustIdentityKey struct {
	provider string
	subject  string
}

func (k trustIdentityKey) String() string { return k.provider + ":" + k.subject }

type trustStoreKey struct {
	ID        string `yaml:"id"`
	Type      string `yaml:"type"`
	PublicKey string `yaml:"public_key"`
	NotBefore string `yaml:"not_before"`
	NotAfter  string `yaml:"not_after"`
	Revoked   bool   `yaml:"revoked"`
}

// NewFileTrustStore builds a file-backed keyed trust store. Path is required;
// the document itself is read at resolution, so a missing file is a runtime
// refusal rather than an assembly failure (a navi still serves its compiled
// principals — the break-glass).
func NewFileTrustStore(cfg FileTrustStoreConfig) (*FileTrustStore, error) {
	ref := strings.TrimSpace(cfg.Path)
	if ref == "" {
		return nil, fmt.Errorf("%w: trust store path is required", ErrTrustSource)
	}
	s := &FileTrustStore{ref: ref, reloadTTL: cfg.ReloadTTL, now: cfg.Now}
	if s.reloadTTL == 0 {
		s.reloadTTL = DefaultTrustStoreReloadTTL
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// Path reports the resolved document path, so a running navi can say where its
// trust came from.
func (s *FileTrustStore) Path() string { return resolvePathRef(s.ref) }

// Resolve implements TrustSource.
func (s *FileTrustStore) Resolve(ref principal.Ref) (*Principal, error) {
	if err := ref.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnknownPrincipal, err)
	}
	dir, err := s.load(s.now())
	if err != nil {
		return nil, err
	}
	p, ok := dir.principals[ref]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownPrincipal, ref)
	}
	return p, nil
}

// Group returns the entry for a group the document defines (ADR 0060 decision
// 1). A group a principal lists but the document never defines has no entry —
// it is a leaf reference — so ok is false; a store that cannot be read returns
// the read error rather than a false answer.
func (s *FileTrustStore) Group(ref principal.Ref) (GroupEntry, error) {
	if err := ref.Validate(); err != nil {
		return GroupEntry{}, fmt.Errorf("%w: %w", ErrUnknownPrincipal, err)
	}
	dir, err := s.load(s.now())
	if err != nil {
		return GroupEntry{}, err
	}
	g, ok := dir.groups[ref]
	if !ok {
		return GroupEntry{}, fmt.Errorf("%w: %s is not a defined group", ErrUnknownPrincipal, ref)
	}
	return g, nil
}

// ResolveExternal implements LinkSource (ADR 0068 decisions 1, 3 and 7): it
// answers (provider, subject) from the reverse index the document builds, and
// returns the principal that link names WITH its claims and groups — the
// identity data the authorization that follows the resolution needs. A link
// that matches nothing is ErrUnknownPrincipal; so is a link naming a principal
// this store does not carry, which the index does not hold either: the link
// indexes principals, it does not create them.
//
// Both halves are required, as at load: an empty provider or subject is refused
// rather than matched. Expiry is checked against the caller's now, so the
// document's own reload and a key's validity window are evaluated at the same
// instant the decision is made (ADR 0060 decision 8).
//
// The store itself keeps no ledger and records nothing — it answers, and
// TrustSources.ResolveExternal is where a link decision is audited — and it
// reads, never mutates, so it stays safe for concurrent use. ctx is the
// caller's request context and is unused here: the answer comes from an
// in-memory index, and the read that refreshes it is bounded by the reload TTL
// rather than by a remote call.
func (s *FileTrustStore) ResolveExternal(_ context.Context, provider, subject string, now time.Time) (*Principal, error) {
	provider = strings.TrimSpace(provider)
	subject = strings.TrimSpace(subject)
	if provider == "" || subject == "" {
		return nil, fmt.Errorf("%w: an external identity link needs both a provider and a subject", ErrUnknownPrincipal)
	}
	if now.IsZero() {
		now = s.now()
	}
	dir, err := s.load(now)
	if err != nil {
		return nil, err
	}
	key := trustIdentityKey{provider: provider, subject: subject}
	ref, ok := dir.links[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnknownPrincipal, key)
	}
	p, ok := dir.principals[ref]
	if !ok {
		// The index is built only where the store carries the principal, so this
		// is unreachable; fail closed rather than invent an identity.
		return nil, fmt.Errorf("%w: %s", ErrUnknownPrincipal, key)
	}
	return p, nil
}

// Refs returns the references the store declares, for a deterministic
// diagnostic surface. A store that cannot be read returns the read error.
func (s *FileTrustStore) Refs() ([]principal.Ref, error) {
	dir, err := s.load(s.now())
	if err != nil {
		return nil, err
	}
	out := make([]principal.Ref, 0, len(dir.principals))
	for ref := range dir.principals {
		out = append(out, ref)
	}
	return out, nil
}

// load returns the parsed document — its principals, its link index and its
// groups — re-reading it when the cache is stale.
func (s *FileTrustStore) load(now time.Time) (*trustStoreDirectory, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir != nil && now.Sub(s.loadedAt) < s.reloadTTL {
		return s.dir, nil
	}
	path := resolvePathRef(s.ref)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrTrustSource, path, err)
	}
	dir, err := parseTrustStore(data, now)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrInvalidTrustStore, path, err)
	}
	s.dir, s.loadedAt = dir, now
	return dir, nil
}

// externalIdentity resolves a declared link to the principal it names, and
// reports whether one matched (ADR 0068 decision 7). A subject with no link,
// and a link naming a principal this store does not carry, both resolve to
// nothing: the link indexes principals, it does not create them. A store that
// cannot be read resolves nothing — resolution never invents an identity.
func (s *FileTrustStore) externalIdentity(provider, subject string) (principal.Ref, bool) {
	dir, err := s.load(s.now())
	if err != nil {
		return principal.Ref{}, false
	}
	ref, ok := dir.links[trustIdentityKey{provider: strings.TrimSpace(provider), subject: strings.TrimSpace(subject)}]
	return ref, ok
}

// parseTrustStore builds the directory a document describes: its principals
// (with their claims, keys, expanded group membership and attached policy
// bundles), the reverse index of external identity links, and the groups the
// document defines. Revoked and expired keys are dropped here, so they can
// never verify — revocation and expiry are runtime narrowing (ADR 0021
// decision 8).
//
// Group membership is the transitive closure (ADR 0060 decision 1): a group's
// members are principals or other groups, and a principal belongs to every
// group that reaches it, directly or through a group. A cycle among the groups
// the document DEFINES — including a group that names itself — is an operator's
// error and fails the load rather than looping; a member that names a group the
// document never defines is a leaf, and a principal that lists an undefined
// group is in that group, which is what keeps a flat store (membership written
// only on each principal) behaving exactly as it always has.
//
// Links are validated here, at load, and fail closed (ADR 0068 decision 7): a
// link needs both halves, and one (provider, subject) maps to exactly ONE
// principal, so a document that points the same account at two principals is
// an operator's error rather than a race resolved at request time. The same
// link repeated on the same principal is not a conflict.
func parseTrustStore(data []byte, now time.Time) (*trustStoreDirectory, error) {
	var doc trustStoreDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}

	// The `groups:` section is parsed first: the principals' expanded
	// membership and unioned bundles depend on it.
	defs := map[principal.Ref]*trustStoreGroupDef{}
	for key, g := range doc.Groups {
		ref, err := principal.Parse(key)
		if err != nil {
			return nil, fmt.Errorf("group %q: %w", key, err)
		}
		if ref.Kind() != principal.KindGroup {
			return nil, fmt.Errorf("group %q: %s is not a group reference", key, ref)
		}
		if _, dup := defs[ref]; dup {
			return nil, fmt.Errorf("group %s is defined twice", ref)
		}
		members := make([]principal.Ref, 0, len(g.Members))
		for _, m := range g.Members {
			mref, err := principal.Parse(m)
			if err != nil {
				return nil, fmt.Errorf("group %s member %q: %w", ref, m, err)
			}
			members = append(members, mref)
		}
		policies, err := cleanBundleNames(g.Policies)
		if err != nil {
			return nil, fmt.Errorf("group %s: %w", ref, err)
		}
		defs[ref] = &trustStoreGroupDef{members: members, policies: policies}
	}
	if err := detectGroupCycles(defs); err != nil {
		return nil, err
	}

	// A principal's entry declares membership in each group it lists, so those
	// principals are members of the group in the closure below (the flat form).
	declares := map[principal.Ref][]principal.Ref{}

	type principalEntry struct {
		index  int
		ref    principal.Ref
		entry  trustStorePrincipal
		groups []principal.Ref
	}
	entries := make([]principalEntry, 0, len(doc.Principals))
	for i, entry := range doc.Principals {
		ref, err := principal.Parse(entry.Ref)
		if err != nil {
			return nil, fmt.Errorf("principal %d: %w", i, err)
		}
		groups := make([]principal.Ref, 0, len(entry.Groups))
		for _, g := range entry.Groups {
			group, err := principal.Parse(g)
			if err != nil {
				return nil, fmt.Errorf("principal %d group %q: %w", i, g, err)
			}
			if group.Kind() != principal.KindGroup {
				return nil, fmt.Errorf("principal %d: %s is not a group reference", i, group)
			}
			groups = append(groups, group)
			declares[group] = append(declares[group], ref)
		}
		entries = append(entries, principalEntry{index: i, ref: ref, entry: entry, groups: groups})
	}

	// down[G] is the set of refs that are transitively members of a defined
	// group G — its direct members, each defined-group member's own members,
	// and the principals whose entry declares membership in G — computed once
	// and shared by the principals that belong to it.
	down := make(map[principal.Ref]map[principal.Ref]bool, len(defs))
	for ref := range defs {
		seen := map[principal.Ref]bool{}
		var visit func(r principal.Ref)
		visit = func(r principal.Ref) {
			if seen[r] {
				return
			}
			seen[r] = true
			if def, ok := defs[r]; ok {
				for _, m := range def.members {
					visit(m)
				}
			}
			for _, p := range declares[r] {
				visit(p)
			}
		}
		for _, m := range defs[ref].members {
			visit(m)
		}
		for _, p := range declares[ref] {
			visit(p)
		}
		down[ref] = seen
	}

	out := map[principal.Ref]*Principal{}
	// named maps each declared link to the principal it names, across the whole
	// document, so a duplicate is caught whatever entry declares it.
	named := map[trustIdentityKey]principal.Ref{}
	for _, pe := range entries {
		groups := map[principal.Ref]bool{}
		for _, g := range pe.groups {
			groups[g] = true
		}
		// A group the principal belongs to transitively, and every bundle
		// attached to the principal entry or to a group that reaches it
		// (ADR 0060 decisions 1 and 2a).
		bundles := append([]string(nil), pe.entry.Policies...)
		for ref, members := range down {
			if !members[pe.ref] {
				continue
			}
			groups[ref] = true
			bundles = append(bundles, defs[ref].policies...)
		}
		expandedGroups := sortedRefs(groups)
		expandedPolicies := sortedStrings(bundles)

		keys, err := storeKeys(pe.entry.Keys, now)
		if err != nil {
			return nil, fmt.Errorf("principal %d: %w", pe.index, err)
		}
		p, err := NewResolvedPrincipalWithPolicies(pe.ref, pe.entry.Claims, expandedGroups, expandedPolicies, keys...)
		if err != nil {
			return nil, fmt.Errorf("principal %d: %w", pe.index, err)
		}
		if _, dup := out[pe.ref]; dup {
			return nil, fmt.Errorf("%s is declared twice", pe.ref)
		}
		out[pe.ref] = p
		// An entry may name several providers, and a principal may hold several
		// subjects (ADR 0068 decision 1).
		for j, link := range pe.entry.Identities {
			key, err := linkKey(link)
			if err != nil {
				return nil, fmt.Errorf("principal %d identity %d: %w", pe.index, j, err)
			}
			if prior, dup := named[key]; dup && prior != pe.ref {
				return nil, fmt.Errorf("principal %d: %s is linked to both %s and %s", pe.index, key, prior, pe.ref)
			}
			named[key] = pe.ref
		}
	}

	// The index points into the loaded principals and is built only where the
	// principal is actually carried: a link naming a principal the store does
	// not hold resolves to nothing (ADR 0068 decision 7).
	links := make(map[trustIdentityKey]principal.Ref, len(named))
	for key, ref := range named {
		if _, ok := out[ref]; ok {
			links[key] = ref
		}
	}

	// The group lookup: each defined group with its direct members, the groups
	// it is itself a member of (its ancestors), and its own bundle attachments.
	groups := make(map[principal.Ref]GroupEntry, len(defs))
	for ref, def := range defs {
		ancestors := map[principal.Ref]bool{}
		for other, members := range down {
			if other != ref && members[ref] {
				ancestors[other] = true
			}
		}
		groups[ref] = GroupEntry{
			ref:      ref,
			members:  append([]principal.Ref(nil), def.members...),
			groups:   sortedRefs(ancestors),
			policies: append([]string(nil), def.policies...),
		}
	}

	return &trustStoreDirectory{principals: out, links: links, groups: groups}, nil
}

// detectGroupCycles refuses a cycle among the groups a document DEFINES,
// including a group that names itself (ADR 0060 decision 1). Membership of an
// undefined group is a leaf and cannot close a cycle, so only edges between
// defined groups are walked. The error names the cycle path.
func detectGroupCycles(defs map[principal.Ref]*trustStoreGroupDef) error {
	const (
		grey  = 1
		black = 2
	)
	state := map[principal.Ref]int{}
	var walk func(ref principal.Ref, path []principal.Ref) error
	walk = func(ref principal.Ref, path []principal.Ref) error {
		switch state[ref] {
		case black:
			return nil
		case grey:
			cycle := append(append([]principal.Ref(nil), path...), ref)
			names := make([]string, len(cycle))
			for i, r := range cycle {
				names[i] = r.String()
			}
			return fmt.Errorf("group membership is cyclic: %s", strings.Join(names, " -> "))
		}
		state[ref] = grey
		for _, m := range defs[ref].members {
			if _, defined := defs[m]; !defined {
				continue
			}
			if err := walk(m, append(path, ref)); err != nil {
				return err
			}
		}
		state[ref] = black
		return nil
	}
	refs := make([]principal.Ref, 0, len(defs))
	for ref := range defs {
		refs = append(refs, ref)
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].String() < refs[j].String() })
	for _, ref := range refs {
		if err := walk(ref, nil); err != nil {
			return err
		}
	}
	return nil
}

// cleanBundleNames trims the policy bundle names a group entry attaches and
// refuses an empty one, so a group cannot attach a nameless bundle (ADR 0060
// decision 2a). The store carries the names as opaque strings; the policy
// engine resolves them against the compiled policy document.
func cleanBundleNames(names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			return nil, fmt.Errorf("an empty policy bundle name")
		}
		out = append(out, trimmed)
	}
	return out, nil
}

// sortedRefs returns the refs of set in a deterministic order, for a stable
// membership list across reloads.
func sortedRefs(set map[principal.Ref]bool) []principal.Ref {
	out := make([]principal.Ref, 0, len(set))
	for ref := range set {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// sortedStrings returns names deduplicated and in a deterministic order, so a
// principal's bundle list is stable across reloads.
func sortedStrings(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// linkKey validates a declared link and reduces it to its index key. Both
// halves are required: an empty provider or subject is a malformed document and
// fails the load, rather than indexing a link that nothing can ever match
// (ADR 0068 decision 1).
func linkKey(link trustStoreIdentity) (trustIdentityKey, error) {
	provider := strings.TrimSpace(link.Provider)
	subject := strings.TrimSpace(link.Subject)
	if provider == "" || subject == "" {
		return trustIdentityKey{}, fmt.Errorf("an identity link needs both a provider and a subject")
	}
	return trustIdentityKey{provider: provider, subject: subject}, nil
}

// storeKeys builds the usable authenticators from a document's key entries.
func storeKeys(entries []trustStoreKey, now time.Time) ([]Authenticator, error) {
	keys := make([]Authenticator, 0, len(entries))
	for _, entry := range entries {
		if entry.Revoked {
			continue
		}
		if kind := strings.ToLower(strings.TrimSpace(entry.Type)); kind != "ed25519" {
			return nil, fmt.Errorf("key %q: unsupported type %q", entry.ID, entry.Type)
		}
		pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(entry.PublicKey))
		if err != nil {
			return nil, fmt.Errorf("key %q: public_key: %w", entry.ID, err)
		}
		var opts []KeyOption
		if entry.NotBefore != "" {
			from, err := time.Parse(time.RFC3339, entry.NotBefore)
			if err != nil {
				return nil, fmt.Errorf("key %q: not_before: %w", entry.ID, err)
			}
			opts = append(opts, KeyValidFrom(from))
		}
		if entry.NotAfter != "" {
			until, err := time.Parse(time.RFC3339, entry.NotAfter)
			if err != nil {
				return nil, fmt.Errorf("key %q: not_after: %w", entry.ID, err)
			}
			opts = append(opts, KeyValidUntil(until))
		}
		key, err := NewEd25519Key(entry.ID, pub, opts...)
		if err != nil {
			return nil, err
		}
		if !key.ValidAt(now) {
			continue
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// resolvePathRef resolves an ADR 0008 reference: an environment variable name
// whose value is the path, else the reference itself as a path.
func resolvePathRef(ref string) string {
	if !strings.ContainsAny(ref, `/\`) {
		if v := strings.TrimSpace(os.Getenv(ref)); v != "" {
			return v
		}
	}
	return ref
}

// ── the portal seam ─────────────────────────────────────────────────────

// PortalAuthenticator adapts the navi's compiled trust sources to the portal
// seam (ADR 0022 decision 8): the navi resolves the credential a portal
// presents, and the portal receives a verified principal reference or a
// refusal — never the vocabulary, roles, or trust sources. It is the only
// place a credential is interpreted, so no portal can reimplement
// verification.
type PortalAuthenticator struct{ trust *TrustSources }

// NewPortalAuthenticator builds the authenticator a portal receives through
// portal.Deps. A nil trust set authenticates nobody (fail closed).
func NewPortalAuthenticator(trust *TrustSources) PortalAuthenticator {
	return PortalAuthenticator{trust: trust}
}

// Authenticate implements portal.Authenticator. Every failure wraps
// portal.ErrUnauthenticated: a credential that does not verify is never
// partially trusted, and an unknown scheme is refused rather than ignored.
//
// Each decision is recorded in the trust ledger (ADR 0027): an authenticated
// credential with the principal it resolved, and a refusal with what was
// presented and why. The ledger never sees the credential itself.
func (a PortalAuthenticator) Authenticate(ctx context.Context, cred portal.Credential) (principal.Ref, error) {
	now := cred.Now
	if now.IsZero() {
		now = time.Now()
	}
	if a.trust == nil {
		return a.refuse(now, cred, "no trust source is declared",
			fmt.Errorf("%w: %w: no trust source is declared", portal.ErrUnauthenticated, ErrUnauthenticated))
	}
	switch strings.ToLower(strings.TrimSpace(cred.Scheme)) {
	case portal.SchemeBearer:
		p, err := a.trust.VerifyToken(ctx, cred.Token, now)
		if err != nil {
			return a.refuse(now, cred, err.Error(), fmt.Errorf("%w: %w", portal.ErrUnauthenticated, err))
		}
		return a.grant(now, cred, p.Ref())
	case portal.SchemeEd25519:
		p, err := a.trust.Resolve(cred.Principal)
		if err != nil {
			return a.refuse(now, cred, err.Error(), fmt.Errorf("%w: %w", portal.ErrUnauthenticated, err))
		}
		if err := p.Verify(cred.Message, cred.Proof, now); err != nil {
			return a.refuse(now, cred, err.Error(), fmt.Errorf("%w: %w", portal.ErrUnauthenticated, err))
		}
		return a.grant(now, cred, p.Ref())
	case "":
		return a.refuse(now, cred, "no credential presented",
			fmt.Errorf("%w: %w: no credential presented", portal.ErrUnauthenticated, ErrUnauthenticated))
	default:
		return a.refuse(now, cred, "unsupported credential scheme",
			fmt.Errorf("%w: %w: unsupported credential scheme %q", portal.ErrUnauthenticated, ErrUnauthenticated, cred.Scheme))
	}
}

// grant records an authenticated credential and returns its principal.
func (a PortalAuthenticator) grant(now time.Time, cred portal.Credential, ref principal.Ref) (principal.Ref, error) {
	if l := a.trust.Ledger(); l != nil {
		l.Append(TrustEvent{
			At: now.UTC(), Kind: TrustAuthenticated, Principal: ref,
			Scheme: strings.ToLower(strings.TrimSpace(cred.Scheme)),
		})
	}
	return ref, nil
}

// refuse records a refusal — with the CLAIMED principal when the presentation
// named one, so an operator sees who was turned away — and returns the error.
// detail is a reason, never the presented material.
func (a PortalAuthenticator) refuse(now time.Time, cred portal.Credential, detail string, err error) (principal.Ref, error) {
	if l := a.trust.Ledger(); l != nil {
		l.Append(TrustEvent{
			At: now.UTC(), Kind: TrustRefused, Principal: cred.Principal,
			Scheme: strings.ToLower(strings.TrimSpace(cred.Scheme)), Detail: detail,
		})
	}
	return principal.Ref{}, err
}

// Compile-time checks: the declared sources satisfy the trust seam, and the
// ordered set is itself a source (a set of sets composes).
var (
	_ TrustSource          = (*TrustSources)(nil)
	_ TrustSource          = (*FileTrustStore)(nil)
	_ TrustSource          = (*OIDC)(nil)
	_ BearerSource         = (*OIDC)(nil)
	_ LinkResolver         = (*OIDC)(nil)
	_ LinkSource           = (*OIDC)(nil)
	_ LinkSource           = (*FileTrustStore)(nil)
	_ portal.Authenticator = PortalAuthenticator{}
)
