// Package rendezvous is the service-rendezvous contract (ADR 0061): the
// registration record a provider publishes so it can be found, the signed form
// the relay stores, the verification a querier performs, and the frame codec
// the relay's /navi/service/1 surface speaks.
//
// It is a CONTRACT package (ADR 0004): public, dependency-light, and free of
// any libp2p or navi import — stdlib + service + principal only. A provider
// that runs the SDK as its own process must be able to build, sign, and frame a
// record without pulling in a host (ADR 0032 decision 3), and a relay that
// serves the surface must be able to hand the bytes through without importing
// the code that made them.
//
// The discipline is the presence assertion's, reused verbatim (navi/presence.go;
// ADR 0042 decision 2): the publisher signs the canonical encoding of the
// record with its principal key — the same key that IS its PeerID (ADR 0031
// decision 2) — and the relay stores and forwards the OPAQUE SIGNED BLOB. The
// relay never re-signs, edits, or interprets it; it caches with a TTL and never
// decides. A querier verifies each record against a key IT ALREADY PINS: the
// carried identity identifies WHICH pin to use, it never establishes trust.
//
// Discovery INFORMS; it never widens (ADR 0032 decision 8). A verified record
// tells a human that a service exists and what it offers — adding it stays an
// operator's act.
package rendezvous

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
)

const (
	// ProtocolID is the relay's rendezvous protocol (ADR 0061 decision 1). It
	// sits beside /navi/presence/1 and /navi/mailbox/1 and takes the relay's
	// namespace: /opennavi/service/1.0.0 is the provider<->consumer protocol
	// (ADR 0032 decision 1), and the rendezvous surface is the RELAY's.
	ProtocolID = "/navi/service/1"

	// WireVersion is the record wire version. It is negotiated by REFUSAL,
	// never guessed — the service.WireVersion discipline (ADR 0032 open Q2).
	WireVersion = 1

	// DefaultTTL is how long a registration lives at the relay, and therefore
	// how stale a discovery answer can be. The publisher refreshes at half the
	// TTL, mirroring navi.DefaultAssertionTTL (ADR 0042 decision 1).
	DefaultTTL = time.Hour
	// MinTTL is the shortest TTL a registration may carry.
	MinTTL = time.Minute
	// MaxTTL is the longest TTL a registration may carry.
	MaxTTL = 24 * time.Hour

	// MaxRecordSize bounds one signed record. It is larger than the relay's
	// MaxAssertionSize (8 KiB) because a record carries a whole
	// service.Declaration, operations and their tool.Defs included.
	MaxRecordSize = 16 << 10 // 16 KiB

	// MaxScopes bounds the scope list a publisher may declare in the clear
	// beside its record, so a registration cannot make the relay hold
	// unbounded labels.
	MaxScopes = 64

	// DefaultClockSkew is how far into the future a record may be published
	// before a verifier refuses it — the same two-minute agreement the peer
	// envelope and the presence assertion use (ADR 0059 decision 6), shared
	// rather than invented a third time.
	DefaultClockSkew = 2 * time.Minute
)

// Errors reported by this package. Callers test with errors.Is. Every one is a
// refusal of the record in hand, never of the package: one bad record never
// poisons the rest.
var (
	// ErrVersionUnsupported is a record whose wire version this code does not
	// speak. It is refused by name rather than guessed at.
	ErrVersionUnsupported = errors.New("rendezvous: record version not spoken")
	// ErrMalformed is a record that cannot be decoded, or whose own fields do
	// not describe a publishable service.
	ErrMalformed = errors.New("rendezvous: malformed record")
	// ErrUnknownProvider is a record naming a provider the verifier does not
	// pin. Discovery never onboards trust (ADR 0042 decision 3): an unknown
	// principal is refused, and TOFU is the trust store's decision, made by an
	// operator.
	ErrUnknownProvider = errors.New("rendezvous: provider is not pinned")
	// ErrUnverified is a record whose signature did not verify against the
	// PINNED key, or whose claimed PeerID is not the one that key derives. The
	// carried identity proves nothing by being present (ADR 0042 decision 2).
	ErrUnverified = errors.New("rendezvous: record could not be verified")
	// ErrExpired is a record past its expiry, or published further into the
	// future than the clock skew allows.
	ErrExpired = errors.New("rendezvous: record is outside its validity window")
)

// ServiceRecord is what a provider publishes so it can be found (ADR 0061
// decision 2). It carries the service's Declaration rather than restating it,
// so the operations a consumer reads in a discovery answer are the very
// Operations it will bind as tools — one schema, not two (ADR 0032 decision 1).
type ServiceRecord struct {
	// Version is the record wire version (WireVersion), not the service's.
	Version int `json:"v"`
	// Name is the service name, matching Declaration.Name. It is the label the
	// relay indexes the blob under, declared in the clear beside it.
	Name string `json:"name"`
	// Provider is the publisher's principal reference (`navi:<name>` or
	// `service:<name>`). It identifies WHICH pin a verifier uses.
	Provider string `json:"provider"`
	// PeerID is the publisher's libp2p PeerID. A verifier checks it is the one
	// the pinned Ed25519 key derives (ADR 0031 decision 2).
	PeerID string `json:"peer_id"`
	// Declaration is the service's own declaration — name, version, operations
	// — reused, never duplicated.
	Declaration service.Declaration `json:"declaration"`
	// Addrs are the multiaddresses the provider can be dialed at. A discovery
	// answer that cannot be dialed is not a discovery answer.
	Addrs []string `json:"addrs,omitempty"`
	// Scopes are the scopes this record is published to — ADR 0042 decision 6's
	// discoverability vocabulary, reused rather than invented again. A record
	// registered to no scope is listed to nobody.
	Scopes []string `json:"scopes,omitempty"`
	// PublishedAt / ExpiresAt are the record's validity window (UTC). The
	// absolute expiry is what makes the signer<->verifier clock agreement
	// load-bearing.
	PublishedAt time.Time `json:"published_at"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// SignedRecord is the wire form the relay stores and forwards: the record's
// canonical encoding plus the publisher's signature over it. It is a byte
// slice, not a struct, on purpose — a blob is what the relay handles, and the
// relay must be able to pass it through without knowing this type.
type SignedRecord []byte

// signedRecord is the JSON shape a SignedRecord carries.
type signedRecord struct {
	Record ServiceRecord `json:"r"`
	Sig    []byte        `json:"sig"`
}

// KeyResolver resolves a provider's principal reference to the Ed25519 public
// key the verifier ALREADY PINS for it. It is the querier's own trust store;
// the record's carried key is never consulted (ADR 0042 decision 2). A
// resolver that cannot resolve the reference refuses the record.
type KeyResolver func(ref principal.Ref) (ed25519.PublicKey, error)

// NewServiceRecord builds a record for a declaration, valid for ttl. It does
// not sign: SignServiceRecord does, because signing is the publisher's act and
// a built-but-unsigned record is still a useful thing to inspect.
func NewServiceRecord(decl service.Declaration, provider principal.Ref, peerID string, addrs, scopes []string, ttl time.Duration, now time.Time) (*ServiceRecord, error) {
	if provider.IsZero() {
		return nil, fmt.Errorf("%w: a record needs a provider principal", ErrMalformed)
	}
	if ttl < MinTTL || ttl > MaxTTL {
		return nil, fmt.Errorf("%w: TTL %s is outside [%s, %s]", ErrMalformed, ttl, MinTTL, MaxTTL)
	}
	if now.IsZero() {
		now = time.Now()
	}
	rec := &ServiceRecord{
		Version:     WireVersion,
		Name:        decl.ServiceName(),
		Provider:    provider.String(),
		PeerID:      strings.TrimSpace(peerID),
		Declaration: decl,
		Addrs:       append([]string(nil), addrs...),
		Scopes:      append([]string(nil), scopes...),
		PublishedAt: now.UTC(),
		ExpiresAt:   now.UTC().Add(ttl),
	}
	if err := rec.Validate(); err != nil {
		return nil, err
	}
	return rec, nil
}

// Validate reports whether the record describes a publishable service. It is
// the shape check, not the trust check: a record can be well-formed and still
// be refused by a verifier that does not pin its provider.
func (r ServiceRecord) Validate() error {
	if r.Version != WireVersion {
		return fmt.Errorf("%w: record version %d (want %d)", ErrVersionUnsupported, r.Version, WireVersion)
	}
	if strings.TrimSpace(r.Name) == "" {
		return fmt.Errorf("%w: a record needs a service name", ErrMalformed)
	}
	if _, err := principal.Parse(r.Provider); err != nil {
		return fmt.Errorf("%w: provider reference: %v", ErrMalformed, err)
	}
	if strings.TrimSpace(r.PeerID) == "" {
		return fmt.Errorf("%w: a record needs the publisher's PeerID", ErrMalformed)
	}
	if err := r.Declaration.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	// Declaration.Validate accepts any non-empty schema document, and a
	// decoded operation can carry the JSON literal `null` there — an operation
	// whose argument schema is nothing. A record that cannot be served is not
	// one to hand a human, so the emptiness is refused here too (ADR 0061
	// decision 4). The check is the rendezvous' own because it is about what
	// crosses THIS wire, where a schema is JSON and can decode to null.
	for _, op := range r.Declaration.Operations {
		raw := bytes.TrimSpace(op.Def.InputSchema.Raw())
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			return fmt.Errorf("%w: operation %q declares no argument schema", ErrMalformed, op.Name)
		}
	}
	if r.Declaration.ServiceName() != strings.TrimSpace(r.Name) {
		return fmt.Errorf("%w: name %q does not match the declaration's %q", ErrMalformed, r.Name, r.Declaration.ServiceName())
	}
	if len(r.Scopes) > MaxScopes {
		return fmt.Errorf("%w: %d scopes exceeds the %d allowed", ErrMalformed, len(r.Scopes), MaxScopes)
	}
	if r.PublishedAt.IsZero() || r.ExpiresAt.IsZero() || !r.ExpiresAt.After(r.PublishedAt) {
		return fmt.Errorf("%w: the validity window is empty", ErrMalformed)
	}
	return nil
}

// SigningPayload is the material a record's signature covers: the canonical
// JSON encoding of the record. Field order is the struct's, which Go's encoder
// keeps stable, and the signature is excluded because it cannot cover itself.
func SigningPayload(rec ServiceRecord) ([]byte, error) {
	return json.Marshal(rec)
}

// SignServiceRecord signs a record with the publisher's principal key and
// returns the wire form the relay stores. The record's Provider must name the
// signing identity exactly — a record that claims another principal is refused
// here rather than at a querier that would have to notice.
func SignServiceRecord(rec ServiceRecord, ref principal.Ref, priv ed25519.PrivateKey) (SignedRecord, error) {
	if ref.IsZero() {
		return nil, fmt.Errorf("%w: signing needs a provider reference", ErrMalformed)
	}
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("%w: signing needs an Ed25519 private key", ErrMalformed)
	}
	if rec.Provider != ref.String() {
		return nil, fmt.Errorf("%w: record provider %q is not the signing identity %s", ErrMalformed, rec.Provider, ref)
	}
	if err := rec.Validate(); err != nil {
		return nil, err
	}
	payload, err := SigningPayload(rec)
	if err != nil {
		return nil, fmt.Errorf("%w: encode: %v", ErrMalformed, err)
	}
	sig := ed25519.Sign(priv, payload)
	blob, err := json.Marshal(signedRecord{Record: rec, Sig: sig})
	if err != nil {
		return nil, fmt.Errorf("%w: encode signed form: %v", ErrMalformed, err)
	}
	return SignedRecord(blob), nil
}

// DecodeServiceRecord splits a stored blob into the record and its signature.
// It performs no trust decision — a decoded record is not a verified one — but
// it does refuse a blob that is not a signed record at all.
func DecodeServiceRecord(blob []byte) (ServiceRecord, []byte, error) {
	if len(blob) == 0 || len(blob) > MaxRecordSize {
		return ServiceRecord{}, nil, fmt.Errorf("%w: %d bytes is outside (0, %d]", ErrMalformed, len(blob), MaxRecordSize)
	}
	var wire signedRecord
	if err := json.Unmarshal(blob, &wire); err != nil {
		return ServiceRecord{}, nil, fmt.Errorf("%w: decode: %v", ErrMalformed, err)
	}
	return wire.Record, wire.Sig, nil
}

// VerifyServiceRecord verifies a stored blob the way ADR 0061 decision 4
// requires, each step fail-closed and in this order: decode; the wire version
// is spoken; the provider resolves against the verifier's OWN pins; the
// signature verifies against the PINNED key (never the carried one); the
// claimed PeerID is the one that key derives; the window is open; and the
// declaration validates. It returns the verified record.
//
// A nil resolver is refused rather than defaulting open: a record that arrives
// with its own key proves nothing (ADR 0042 decision 2, the fail-closed
// direction of ADR 0021).
func VerifyServiceRecord(blob []byte, now time.Time, resolve KeyResolver) (*ServiceRecord, error) {
	if resolve == nil {
		return nil, fmt.Errorf("%w: a key that arrives in the record proves nothing", ErrUnverified)
	}
	rec, sig, err := DecodeServiceRecord(blob)
	if err != nil {
		return nil, err
	}
	if rec.Version != WireVersion {
		return nil, fmt.Errorf("%w: record version %d (want %d)", ErrVersionUnsupported, rec.Version, WireVersion)
	}
	if len(sig) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: the record is not signed", ErrUnverified)
	}
	provider, err := principal.Parse(rec.Provider)
	if err != nil {
		return nil, fmt.Errorf("%w: provider reference: %v", ErrMalformed, err)
	}
	pinned, err := resolve(provider)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrUnknownProvider, provider, err)
	}
	if len(pinned) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: %s: the pinned key is not Ed25519", ErrUnknownProvider, provider)
	}
	payload, err := SigningPayload(rec)
	if err != nil {
		return nil, fmt.Errorf("%w: encode: %v", ErrMalformed, err)
	}
	if !ed25519.Verify(pinned, payload, sig) {
		return nil, fmt.Errorf("%w: %s: signature does not verify against the pinned key", ErrUnverified, provider)
	}
	derived, err := PeerIDFor(pinned)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrUnverified, provider, err)
	}
	if derived != rec.PeerID {
		return nil, fmt.Errorf("%w: %s: PeerID %s is not the pinned key's (%s)", ErrUnverified, provider, rec.PeerID, derived)
	}
	if !now.IsZero() {
		if now.After(rec.ExpiresAt) {
			return nil, fmt.Errorf("%w: %s: expired %s", ErrExpired, provider, rec.ExpiresAt)
		}
		if rec.PublishedAt.After(now.Add(DefaultClockSkew)) {
			return nil, fmt.Errorf("%w: %s: published %s is in the future", ErrExpired, provider, rec.PublishedAt)
		}
	}
	if err := rec.Validate(); err != nil {
		return nil, err
	}
	return &rec, nil
}
