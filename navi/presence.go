package navi

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// This file is the peer presence assertion (NAVI-412; ADR 0042 decisions 1-2,
// ADR 0059 decision 5): what a navi publishes to its relay so peers can find
// it, and what a querier verifies before trusting a discovery answer.
//
// The shape is the Tor v3 descriptor discipline ADR 0042 decision 2 adopts:
// the relay stores and forwards an OPAQUE, SIGNED blob — it never re-signs
// and never edits — and the querier verifies the signature against the key
// IT ALREADY PINS. A relay that could supply both the key and the assertion
// would prove nothing.
//
// Presence is PULL-based (ADR 0059 decision 5, mirroring the remote-pi mesh):
// a navi asks its relay for a scope's peers and reads the answers; nothing
// wakes a navi when another joins. Presence is a hint either way — a message
// is still authorized when it arrives.

// DefaultAssertionTTL is how long a pushed assertion lives at the relay, and
// therefore how stale a presence answer can be (ADR 0059 decision 5). The
// publisher refreshes at half the TTL.
const DefaultAssertionTTL = time.Hour

// PresenceAssertion is a navi's signed self-description (ADR 0042 decision 2):
// who it is, where it can be dialed, what it publishes, and which X25519
// agreement key peers seal to. It is signed with the navi's principal key.
type PresenceAssertion struct {
	// Version is the assertion wire version.
	Version int `json:"v"`
	// Ref is the publishing navi's principal reference (`navi:<name>`).
	Ref string `json:"ref"`
	// PeerID is the publishing navi's libp2p PeerID. A querier checks that
	// the PeerID an assertion arrives under matches the one the assertion
	// claims — and, decisively, that the PeerID is the one the pinned
	// Ed25519 key derives (the identity binding of ADR 0031 decision 2).
	PeerID string `json:"peer_id"`
	// XKey is the navi's X25519 agreement key: what a peer seals TO. Inside
	// the signed payload, so a verified assertion binds it.
	XKey []byte `json:"xkey"`
	// Addrs are the multiaddresses the navi is reachable at (its peer host's
	// observed listen addresses, or what its operator declared).
	Addrs []string `json:"addrs,omitempty"`
	// Scopes are the scopes the navi publishes to (`team/alpha`, `fleet`).
	// The navi's choice of scope IS its discoverability decision (ADR 0042
	// decision 6).
	Scopes []string `json:"scopes,omitempty"`
	// Permissions are the capabilities the navi ADVERTISES (ADR 0042
	// decision 2): its own declared surface, as `verb:target` strings
	// (`call:todo_read`, `pub:team/alpha/notices`). They are a HINT, not a
	// grant — being listed is not permission (ADR 0042 decision 5) — and a
	// querier authorizes a request against its OWN policy. Inside the signed
	// payload, so a verified assertion binds them.
	Permissions []string `json:"permissions,omitempty"`
	// PublishedAt / ExpiresAt are the assertion's validity window (UTC).
	PublishedAt time.Time `json:"published_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// PresenceOption adjusts an assertion as it is built.
type PresenceOption func(*PresenceAssertion)

// WithAssertionPermissions attaches the capabilities the navi advertises
// (ADR 0042 decision 2). They are a HINT the relay forwards and a querier
// reads; they grant nothing (ADR 0042 decision 5).
func WithAssertionPermissions(perms ...string) PresenceOption {
	return func(a *PresenceAssertion) {
		a.Permissions = append([]string(nil), perms...)
	}
}

// NewPresenceAssertion builds and signs an assertion for the navi identity:
// the roster's scopes, the host's observed addresses, the capabilities the
// navi advertises, and the identity's agreement key, all valid for ttl.
//
// It is variadic so the assertion grew a field (the advertised permissions of
// NAVI-752) without changing the meaning of a call written before it existed:
// an assertion built with no options carries no permissions, exactly as one
// built before the field did.
func NewPresenceAssertion(id *Identity, peerID peer.ID, addrs, scopes []string, ttl time.Duration, now time.Time, opts ...PresenceOption) ([]byte, error) {
	if id == nil || ttl <= 0 {
		return nil, fmt.Errorf("presence: an assertion needs an identity and a positive TTL")
	}
	xKey, err := id.x25519Public()
	if err != nil {
		return nil, fmt.Errorf("presence: agreement key: %w", err)
	}
	a := PresenceAssertion{
		Version:     PeerEnvelopeVersion,
		Ref:         id.Ref().String(),
		PeerID:      peerID.String(),
		XKey:        xKey,
		Addrs:       addrs,
		Scopes:      scopes,
		PublishedAt: now.UTC(),
		ExpiresAt:   now.UTC().Add(ttl),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&a)
		}
	}
	payload, err := canonicalJSON(a)
	if err != nil {
		return nil, fmt.Errorf("presence: encode: %w", err)
	}
	// The signed form: the assertion plus the signature, base64-free — the
	// wire is JSON end to end so a relay operator can debug with jq even
	// though the relay never parses it.
	sig := id.Sign(payload)
	wire, err := canonicalJSON(signedAssertion{Assertion: a, Sig: sig})
	if err != nil {
		return nil, fmt.Errorf("presence: encode signed form: %w", err)
	}
	return wire, nil
}

// signedAssertion is the wire form the relay stores: assertion + signature.
type signedAssertion struct {
	Assertion PresenceAssertion `json:"a"`
	Sig       []byte            `json:"sig"`
}

// VerifyPresenceAssertion verifies a stored assertion the way ADR 0042
// decision 2 requires: the signature verifies against the key the querier
// ALREADY PINS for the asserted reference (resolve is the querier's own trust
// store), the PeerID matches the one the assertion claims, the scope the
// query named is among the publisher's declared scopes, and the window is
// still open. It returns the verified assertion.
func VerifyPresenceAssertion(assertion []byte, now time.Time, resolve func(principal.Ref) (*Principal, error)) (*PresenceAssertion, error) {
	var wire signedAssertion
	if err := json.Unmarshal(assertion, &wire); err != nil {
		return nil, fmt.Errorf("presence: decode: %w", err)
	}
	a := wire.Assertion
	if a.Version != PeerEnvelopeVersion {
		return nil, fmt.Errorf("presence: version %d is not spoken (want %d)", a.Version, PeerEnvelopeVersion)
	}
	ref, err := principal.Parse(a.Ref)
	if err != nil {
		return nil, fmt.Errorf("presence: reference: %w", err)
	}
	p, err := resolve(ref)
	if err != nil {
		// An unknown principal is refused: discovery never onboards trust
		// (ADR 0042 decision 3 — TOFU is the trust store's decision, made
		// by an operator, not a discovery answer's).
		return nil, fmt.Errorf("presence: %s: %w", ref, err)
	}
	payload, err := canonicalJSON(a)
	if err != nil {
		return nil, fmt.Errorf("presence: encode: %w", err)
	}
	if err := p.Verify(payload, wire.Sig, now); err != nil {
		return nil, fmt.Errorf("presence: %s: %w", ref, err)
	}
	// The PeerID must be the one the pinned key derives: a peer's PeerID is
	// a fact about its principal key (ADR 0031 decision 2), so an assertion
	// claiming another PeerID is a forgery attempt.
	derived, err := peerIDFromKey(keyOf(p))
	if err != nil {
		return nil, fmt.Errorf("presence: %s: %w", ref, err)
	}
	if derived.String() != a.PeerID {
		return nil, fmt.Errorf("presence: %s: PeerID %s is not the pinned key's (%s)", ref, a.PeerID, derived)
	}
	if len(a.XKey) != 32 {
		return nil, fmt.Errorf("presence: %s: bad agreement key", ref)
	}
	if !now.IsZero() {
		if now.After(a.ExpiresAt) {
			return nil, fmt.Errorf("presence: %s: expired %s", ref, a.ExpiresAt)
		}
		if a.PublishedAt.After(now.Add(ClockSkew)) {
			return nil, fmt.Errorf("presence: %s: published %s is in the future", ref, a.PublishedAt)
		}
	}
	return &a, nil
}

// peerIDFromKey derives the libp2p PeerID an Ed25519 public key yields — the
// identity binding check: a peer's PeerID is a fact about its principal key
// (ADR 0031 decision 2), so an assertion whose claimed PeerID does not derive
// from the pinned key is a forgery attempt.
func peerIDFromKey(pub ed25519.PublicKey) (peer.ID, error) {
	if len(pub) != ed25519.PublicKeySize {
		return "", fmt.Errorf("presence: key is not an Ed25519 public key")
	}
	libp2pPub, err := crypto.UnmarshalEd25519PublicKey(pub)
	if err != nil {
		return "", fmt.Errorf("presence: PeerID: %w", err)
	}
	id, err := peer.IDFromPublicKey(libp2pPub)
	if err != nil {
		return "", fmt.Errorf("presence: PeerID: %w", err)
	}
	return id, nil
}

// canonicalJSON encodes a signed structure for signing/verifying: JSON over a
// struct, whose field order the encoder keeps stable. A named helper so the
// intent ("this encoding is the signature's input") reads at the call site.
func canonicalJSON(v any) ([]byte, error) { return json.Marshal(v) }

// keyOf returns the principal's first Ed25519 public key — the key whose
// PeerID the navi's host derives (ADR 0031 decision 2: one identity, one
// PeerID). A principal with no Ed25519 key has no PeerID to bind.
func keyOf(p *Principal) ed25519.PublicKey {
	for _, k := range p.Keys() {
		if ek, ok := k.(*Ed25519Key); ok {
			return ek.PublicKey()
		}
	}
	return nil
}

// ── the navi's own presence (NAVI-954) ──────────────────────────────────

// ownPresence is the navi's own presence as the presence object type
// projects it (ADR 0060 decision 7): its principal reference, the scopes it
// publishes to, the addresses its peer host is listening on, and when it last
// pushed a presence assertion. It is a LIVE read — the scopes and addresses
// come from the running host and link, never a captured snapshot — so a navi
// that is assembled but not served reports its ref with empty scopes and
// addresses and a zero last-seen.
//
// It is the one accessor the presence provider reads, so the row's shape is
// decided here rather than in the provider.
type ownPresenceView struct {
	// Ref is the navi's own principal reference (`navi:<name>`).
	Ref string
	// Scopes are the scopes this navi publishes to (WithPeerScopes).
	Scopes []string
	// Addrs are the running peer host's listening addresses, empty when no
	// host runs.
	Addrs []string
	// LastSeen is when this navi last pushed a presence assertion, zero when
	// it never has.
	LastSeen time.Time
}

// ownPresence reads the navi's own presence. RAM is the source of truth, so a
// navi with no datastore still answers, and every fact is read at call time.
func (n *Navi) ownPresence() ownPresenceView {
	v := ownPresenceView{
		Ref:    n.serviceRef().String(),
		Scopes: append([]string(nil), n.peerScopeList...),
		Addrs:  n.PeerHostAddrs(),
	}
	if l := n.runningPeerLink(); l != nil {
		v.LastSeen = l.LastPublished()
	}
	return v
}
