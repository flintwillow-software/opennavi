package navi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/json"
	"fmt"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/nacl/box"
)

// newPeerEnvelopeID mints a message id: a random UUID, generated with the
// same primitive the datastore uses (a duplicate id is the dedup key, so the
// source of randomness must be strong).
func newPeerEnvelopeID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("peer envelope: generate id: %v", err)) // crypto/rand failure is unrecoverable
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// This file is the peer message envelope (NAVI-412; ADR 0059 decisions 1-2).
//
// One Envelope is one peer message, and it is self-authenticating end to end.
// Two operations, in order:
//
//   - The sender SIGNS the canonical encoding with its principal key, so a
//     receiver verifies who sent it against the key its trust store already
//     pins — never against a key the message carried (ADR 0042 decision 2).
//   - The sender SEALS the signed form to the recipient's X25519 agreement
//     key, so a relay and a store-and-forward mailbox see ciphertext and
//     routing metadata only (ADR 0042 decision 4).
//
// The X25519 agreement keys travel INSIDE signed material — an envelope's
// signed payload carries the sender's, and a presence assertion carries the
// publisher's — because converting an Ed25519 public key to its X25519 form
// needs Edwards point decompression, which is a dependency the repo does not
// carry. A sealed message can therefore only be addressed to a peer whose
// agreement key the sender has learned from signed material; that is the
// fail-closed direction (ADR 0059 decision 2).
//
// The envelope is deliberately flat JSON with a stable wire version: a peer
// protocol a fleet can interoperate on beats a compact binary a relay could
// never debug.

// PeerEnvelopeVersion is the envelope's wire version. A receiver refuses an
// envelope whose version it does not speak rather than guessing.
const PeerEnvelopeVersion = 1

// ClockSkew is how far into the future a signed envelope's timestamp may sit
// before a receiver refuses it. Signed timestamps are load-bearing, so the
// bound forgives ordinary drift and nothing more (ADR 0059 decision 6).
const ClockSkew = 2 * time.Minute

// peerEnvelopeKind classifies what an envelope carries. The delivery
// protocol's own control traffic (acks) rides the same envelope so control
// messages are authenticated and sealed exactly like payloads.
type peerEnvelopeKind string

const (
	peerKindMessage peerEnvelopeKind = "message"
	peerKindAck     peerEnvelopeKind = "ack"
)

// Envelope is one peer message (ADR 0059 decision 1). Build with
// NewPeerEnvelope, sign with SignPeerEnvelope, seal with SealPeerEnvelope.
type Envelope struct {
	// Version is the envelope wire version.
	Version int `json:"v"`
	// Kind is what the envelope carries: a message or an ack.
	Kind peerEnvelopeKind `json:"k"`
	// ID is the message's unique id (UUID). It is the dedup key end to end:
	// the receiver drops a repeat, the relay keys the mailbox entry on it,
	// and the ack names it in Re.
	ID string `json:"id"`
	// From / To are the sender's and recipient's principal references
	// (`navi:<name>`). Addressing is by principal, never hostname (ADR 0021
	// decision 10).
	From string `json:"from"`
	To   string `json:"to"`
	// Re names the envelope id this one replies to (the mesh's `re` field);
	// empty when the message is not a reply.
	Re string `json:"re,omitempty"`
	// SentAt is when the sender created the envelope (UTC).
	SentAt time.Time `json:"sent_at"`
	// ExpiresAt is when the envelope becomes undeliverable: a relay drops an
	// expired mailbox entry and a receiver refuses an expired message. Zero
	// means the sender set no expiry.
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// Seq is the sender's per-peer monotonic sequence number (ADR 0059
	// decision 3): the receiver delivers in seq order per sender, so
	// at-least-once transport cannot reorder a conversation.
	Seq uint64 `json:"seq"`
	// Body is the payload. For a message, the text navi_send carried; for an
	// ack, empty (the acked envelope's id is in Re).
	Body []byte `json:"body,omitempty"`
}

// signedPeerEnvelope is the signed wire form: the envelope plus the sender's
// signature over the envelope's canonical encoding and both agreement keys.
// This is what gets sealed.
type signedPeerEnvelope struct {
	Envelope Envelope `json:"e"`
	// FromKey is the sender's Ed25519 public key. It identifies WHICH pinned
	// key to verify against; it never establishes trust by being present
	// (ADR 0042 decision 2).
	FromKey []byte `json:"from_key"`
	// XKey is the sender's X25519 agreement key, inside the signed payload so
	// a verified signature binds it. A receiver uses it to open the box; a
	// publisher asserts it so peers can seal replies.
	XKey []byte `json:"xkey"`
	Sig  []byte `json:"sig"`
}

// sealedEnvelope is the wire form that crosses a relay or sits in a mailbox:
// the signed envelope encrypted to the recipient's X25519 key (nacl/box).
// The sender's agreement key rides OUTSIDE the box — nacl/box's opening side
// needs it to derive the shared secret — but the signature inside the box
// covers the same key, so a swapped outer key fails verification, not trust.
type sealedEnvelope struct {
	Version int    `json:"v"`
	XKey    []byte `json:"xkey"`
	Nonce   []byte `json:"nonce"`
	Box     []byte `json:"box"`
}

// NewPeerEnvelope builds a message envelope with a fresh id. `now` is
// injected so tests control the clock; production passes time.Now.
func NewPeerEnvelope(from, to principal.Ref, re string, seq uint64, body []byte, now time.Time) (*Envelope, error) {
	if from.IsZero() || to.IsZero() {
		return nil, fmt.Errorf("peer envelope: from and to are required")
	}
	if from.Kind() != principal.KindNavi || to.Kind() != principal.KindNavi {
		return nil, fmt.Errorf("peer envelope: peers are navis (%s -> %s)", from, to)
	}
	if to == from {
		return nil, fmt.Errorf("peer envelope: %s cannot message itself", from)
	}
	return &Envelope{
		Version: PeerEnvelopeVersion,
		Kind:    peerKindMessage,
		ID:      newPeerEnvelopeID(),
		From:    from.String(),
		To:      to.String(),
		Re:      re,
		SentAt:  now.UTC(),
		Seq:     seq,
		Body:    body,
	}, nil
}

// canonical encodes the envelope for signing: field-order-stable JSON, which
// Go's encoder already guarantees for a struct.
func (e *Envelope) canonical() ([]byte, error) {
	return json.Marshal(struct {
		Version   int              `json:"v"`
		Kind      peerEnvelopeKind `json:"k"`
		ID        string           `json:"id"`
		From      string           `json:"from"`
		To        string           `json:"to"`
		Re        string           `json:"re,omitempty"`
		SentAt    time.Time        `json:"sent_at"`
		ExpiresAt time.Time        `json:"expires_at,omitempty"`
		Seq       uint64           `json:"seq"`
		Body      []byte           `json:"body,omitempty"`
	}{
		Version:   e.Version,
		Kind:      e.Kind,
		ID:        e.ID,
		From:      e.From,
		To:        e.To,
		Re:        e.Re,
		SentAt:    e.SentAt,
		ExpiresAt: e.ExpiresAt,
		Seq:       e.Seq,
		Body:      e.Body,
	})
}

// signingPayload binds the envelope to its keys: the canonical encoding plus
// the Ed25519 identity key and the X25519 agreement key, both of which the
// signature vouches for.
func signingPayload(e *Envelope, fromKey, xKey []byte) ([]byte, error) {
	env, err := e.canonical()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(env)+len(fromKey)+len(xKey))
	out = append(out, env...)
	out = append(out, fromKey...)
	out = append(out, xKey...)
	return out, nil
}

// SignPeerEnvelope signs a built envelope with the sender's principal key.
// The envelope's From must name the signing identity exactly.
func SignPeerEnvelope(e *Envelope, id *Identity) (*signedPeerEnvelope, error) {
	if e == nil || id == nil {
		return nil, fmt.Errorf("peer envelope: signing needs an envelope and an identity")
	}
	if e.From != id.Ref().String() {
		return nil, fmt.Errorf("peer envelope: envelope from %q does not match the signing identity %s", e.From, id.Ref())
	}
	xPub, err := id.x25519Public()
	if err != nil {
		return nil, fmt.Errorf("peer envelope: agreement key: %w", err)
	}
	payload, err := signingPayload(e, id.PublicKey(), xPub)
	if err != nil {
		return nil, fmt.Errorf("peer envelope: encode: %w", err)
	}
	return &signedPeerEnvelope{
		Envelope: *e,
		FromKey:  append(ed25519.PublicKey(nil), id.PublicKey()...),
		XKey:     append([]byte(nil), xPub...),
		Sig:      id.Sign(payload),
	}, nil
}

// SealPeerEnvelope encrypts a signed envelope to the recipient's X25519
// agreement key. The output is what crosses a relay or sits in a mailbox —
// opaque to both (ADR 0042 decision 4). The recipient's agreement key comes
// from signed material: its presence assertion, or the trust record an
// operator provisioned. The sender's own agreement scalar is derived from
// its principal key, and the signed form's carried key is checked against it.
func SealPeerEnvelope(s *signedPeerEnvelope, sender *Identity, recipientX25519 []byte) ([]byte, error) {
	if s == nil || sender == nil || len(recipientX25519) != 32 {
		return nil, fmt.Errorf("peer envelope: sealing needs a signed envelope, the sender identity, and a 32-byte recipient agreement key")
	}
	if len(s.XKey) != 32 {
		return nil, fmt.Errorf("peer envelope: sender agreement key is missing or malformed")
	}
	if !bytes.Equal(s.FromKey, sender.PublicKey()) {
		return nil, fmt.Errorf("peer envelope: signed form does not name the sealing identity")
	}
	myX := sender.x25519Priv()
	if myX == nil || !bytes.Equal(s.XKey, x25519PublicFromScalar(myX)) {
		return nil, fmt.Errorf("peer envelope: signed form does not carry the sealing identity's agreement key")
	}
	plaintext, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("peer envelope: encode signed form: %w", err)
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, fmt.Errorf("peer envelope: nonce: %w", err)
	}
	sealed := box.Seal(nil, plaintext, &nonce,
		(*[32]byte)(recipientX25519), myX)
	out, err := json.Marshal(sealedEnvelope{
		Version: PeerEnvelopeVersion,
		XKey:    append([]byte(nil), s.XKey...),
		Nonce:   nonce[:],
		Box:     sealed,
	})
	if err != nil {
		return nil, fmt.Errorf("peer envelope: encode sealed form: %w", err)
	}
	return out, nil
}

// PeerVerifyFunc verifies an envelope's signature against the key a trust
// store already pins for the named principal (ADR 0042 decision 2). It
// returns an error when the principal is unknown or the signature does not
// verify; the envelope's carried key is never trusted on its own.
type PeerVerifyFunc func(from principal.Ref, payload, sig []byte) error

// OpenPeerEnvelope decrypts and verifies a sealed envelope, in order: the
// recipient unseals with its own key and the sender's carried agreement key
// (only the recipient can read the box), the signature is verified against
// the sender's PINNED key (never the carried one, ADR 0042 decision 2), the
// carried agreement key is checked against the signed copy, and the timestamp
// and expiry checks are applied. It returns the plaintext envelope and the
// sender's verified agreement key — what a reply seals to.
func OpenPeerEnvelope(sealed []byte, recipient *Identity, now time.Time, verify PeerVerifyFunc) (*Envelope, []byte, error) {
	if recipient == nil {
		return nil, nil, fmt.Errorf("peer envelope: opening needs the recipient identity")
	}
	if verify == nil {
		return nil, nil, fmt.Errorf("peer envelope: opening needs a trust check (a key that arrives in the message proves nothing)")
	}

	var wire sealedEnvelope
	if err := json.Unmarshal(sealed, &wire); err != nil {
		return nil, nil, fmt.Errorf("peer envelope: decode sealed form: %w", err)
	}
	if wire.Version != PeerEnvelopeVersion {
		return nil, nil, fmt.Errorf("peer envelope: version %d is not spoken (want %d)", wire.Version, PeerEnvelopeVersion)
	}
	if len(wire.Nonce) != 24 || len(wire.XKey) != 32 {
		return nil, nil, fmt.Errorf("peer envelope: sealed form is malformed")
	}

	plaintext, ok := box.Open(nil, wire.Box, (*[24]byte)(wire.Nonce),
		(*[32]byte)(wire.XKey), recipient.x25519Priv())
	if !ok {
		return nil, nil, fmt.Errorf("peer envelope: open failed (not for us, or tampered)")
	}
	var s signedPeerEnvelope
	if err := json.Unmarshal(plaintext, &s); err != nil {
		return nil, nil, fmt.Errorf("peer envelope: decode signed form: %w", err)
	}
	// The outer agreement key must match the signed copy: a swapped outer key
	// would otherwise make a forged box the receiver's problem to diagnose.
	if !bytes.Equal(wire.XKey, s.XKey) {
		return nil, nil, fmt.Errorf("peer envelope: agreement key does not match the signed envelope")
	}

	from, err := principal.Parse(s.Envelope.From)
	if err != nil {
		return nil, nil, fmt.Errorf("peer envelope: sender reference: %w", err)
	}
	payload, err := signingPayload(&s.Envelope, s.FromKey, s.XKey)
	if err != nil {
		return nil, nil, fmt.Errorf("peer envelope: encode: %w", err)
	}
	if err := verify(from, payload, s.Sig); err != nil {
		return nil, nil, fmt.Errorf("peer envelope: sender %s: %w", from, err)
	}

	env := s.Envelope
	if env.ID == "" || env.To != recipient.Ref().String() {
		return nil, nil, fmt.Errorf("peer envelope: message for %q does not name this navi", env.To)
	}
	if !now.IsZero() {
		if env.SentAt.After(now.Add(ClockSkew)) {
			return nil, nil, fmt.Errorf("peer envelope: timestamp %s is more than %s in the future", env.SentAt, ClockSkew)
		}
		if !env.ExpiresAt.IsZero() && env.ExpiresAt.Before(now) {
			return nil, nil, fmt.Errorf("peer envelope: expired %s", env.ExpiresAt)
		}
	}
	return &env, append([]byte(nil), s.XKey...), nil
}

// ── X25519 agreement keys from the principal key ─────────────────────────
//
// The PRIVATE conversion (Ed25519 seed → clamped X25519 scalar) is the
// libsodium standard and is exact: SHA-512 of the seed's first half, clamped.
// There is no PUBLIC conversion here on purpose — deriving a peer's X25519
// public key from its Ed25519 public key needs Edwards point decompression,
// which is a dependency the repo does not carry. Agreement keys travel inside
// signed material instead (see the file comment).

// x25519Scalar derives the X25519 agreement scalar from an Ed25519 private
// key: SHA-512 of the seed's first 32 bytes, clamped per RFC 7748 §5.
func x25519Scalar(priv ed25519.PrivateKey) ([32]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return [32]byte{}, fmt.Errorf("peer envelope: key is not an Ed25519 private key")
	}
	digest := sha512.Sum512(priv.Seed())
	var scalar [32]byte
	copy(scalar[:], digest[:32])
	scalar[0] &= 248
	scalar[31] &= 127
	scalar[31] |= 64
	return scalar, nil
}

// x25519Public derives the X25519 agreement key a navi publishes: the scalar
// times the curve base point. It is safe to publish — it is a public key —
// and it is what a peer seals TO.
func (i *Identity) x25519Public() ([]byte, error) {
	s, err := x25519Scalar(i.priv)
	if err != nil {
		return nil, err
	}
	return x25519PublicFromScalar(&s), nil
}

// x25519PublicFromScalar is the public agreement key for a scalar: scalar *
// base point.
func x25519PublicFromScalar(scalar *[32]byte) []byte {
	pub := make([]byte, 32)
	curve25519.ScalarBaseMult((*[32]byte)(pub), scalar)
	return pub
}

// x25519Priv returns the navi's X25519 agreement scalar as the boxed array
// nacl/box takes.
func (i *Identity) x25519Priv() *[32]byte {
	scalar, err := x25519Scalar(i.priv)
	if err != nil {
		// An identity's key length is checked at construction; this is
		// unreachable for a valid Identity.
		return nil
	}
	return &scalar
}
