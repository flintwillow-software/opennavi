package service

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
)

// This file is the caller's signed, timestamped request (ADR 0032 decision 4):
// a call carries the caller's PRINCIPAL, proved by a signature over the call's
// canonical encoding, and the service verifies it with the caller's public
// key.
//
// The discipline is the peer message's, reused verbatim (navi/peermsg.go; ADR
// 0059 decision 1): the caller SIGNS the canonical encoding with its principal
// key, and the service verifies against the key IT ALREADY PINS — never
// against a key the call carried. A carried key IDENTIFIES which pin to use;
// it never establishes trust by being present (ADR 0042 decision 2). A call
// whose timestamp sits more than the clock skew in the future, or past its
// expiry, is refused (ADR 0032 decision 4; the clock agreement of ADR 0031 /
// NAVI-412).

// Call is one operation invocation. Build it with NewCall and sign it with
// SignCall; the service opens it with VerifyCall.
type Call struct {
	// Version is the wire version the call is made under.
	Version int `json:"v"`
	// ID is the call's unique id, minted by NewCall. It is the correlation
	// key a result names, so a client can match an answer to its call.
	ID string `json:"id"`
	// Service is the service name the call is addressed to.
	Service string `json:"service"`
	// Operation is the operation name within the service.
	Operation string `json:"operation"`
	// Args are the operation arguments, validated against the declared
	// operation's Def.InputSchema by the serving core.
	Args map[string]any `json:"args,omitempty"`
	// Caller is the caller's principal reference (`navi:<name>`,
	// `service:<name>`). Addressing is by principal, never hostname.
	Caller string `json:"caller"`
	// SentAt is when the caller created the call (UTC).
	SentAt time.Time `json:"sent_at"`
	// ExpiresAt is when the call becomes stale; zero means the caller set no
	// expiry.
	ExpiresAt time.Time `json:"expires_at,omitempty"`
	// CallerKey is the caller's Ed25519 public key. It identifies WHICH pinned
	// key to verify against; it never establishes trust by being present
	// (ADR 0042 decision 2).
	CallerKey []byte `json:"caller_key"`
	// Sig is the caller's signature over SigningPayload(call, CallerKey).
	Sig []byte `json:"sig,omitempty"`
}

// NewCall builds a call with a fresh id. `now` is injected so tests control
// the clock; production passes time.Now.
func NewCall(caller principal.Ref, serviceName, operation string, args map[string]any, now time.Time) (*Call, error) {
	if caller.IsZero() {
		return nil, fmt.Errorf("service: call needs a caller principal")
	}
	if serviceName == "" {
		return nil, fmt.Errorf("service: call needs a service name")
	}
	if operation == "" {
		return nil, fmt.Errorf("service: call needs an operation name")
	}
	return &Call{
		Version:   WireVersion,
		ID:        newCallID(),
		Service:   serviceName,
		Operation: operation,
		Args:      args,
		Caller:    caller.String(),
		SentAt:    now.UTC(),
	}, nil
}

// canonical encodes the call for signing: field-order-stable JSON, which Go's
// encoder already guarantees for a struct. Sig is deliberately excluded — a
// signature cannot cover itself.
func (c *Call) canonical() ([]byte, error) {
	return json.Marshal(struct {
		Version   int            `json:"v"`
		ID        string         `json:"id"`
		Service   string         `json:"service"`
		Operation string         `json:"operation"`
		Args      map[string]any `json:"args,omitempty"`
		Caller    string         `json:"caller"`
		SentAt    time.Time      `json:"sent_at"`
		ExpiresAt time.Time      `json:"expires_at,omitempty"`
		CallerKey []byte         `json:"caller_key"`
	}{
		Version:   c.Version,
		ID:        c.ID,
		Service:   c.Service,
		Operation: c.Operation,
		Args:      c.Args,
		Caller:    c.Caller,
		SentAt:    c.SentAt,
		ExpiresAt: c.ExpiresAt,
		CallerKey: c.CallerKey,
	})
}

// SigningPayload is the material a call's signature covers: the canonical
// encoding plus the caller's Ed25519 public key, which the signature therefore
// vouches for.
func SigningPayload(c *Call) ([]byte, error) {
	env, err := c.canonical()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(env)+len(c.CallerKey))
	out = append(out, env...)
	out = append(out, c.CallerKey...)
	return out, nil
}

// SignCall signs a built call with the caller's principal key. The call's
// Caller must name the signing identity's reference exactly, and the carried
// key is the signer's public key.
func SignCall(c *Call, ref principal.Ref, priv ed25519.PrivateKey) error {
	if c == nil {
		return fmt.Errorf("service: signing needs a call")
	}
	if ref.IsZero() {
		return fmt.Errorf("service: signing needs a caller reference")
	}
	if len(priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("service: signing needs an Ed25519 private key")
	}
	if c.Caller != ref.String() {
		return fmt.Errorf("service: call caller %q does not match the signing identity %s", c.Caller, ref)
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("service: signing key has no public half")
	}
	c.CallerKey = append(ed25519.PublicKey(nil), pub...)
	payload, err := SigningPayload(c)
	if err != nil {
		return fmt.Errorf("service: encode call: %w", err)
	}
	c.Sig = ed25519.Sign(priv, payload)
	return nil
}

// CallerVerifier verifies a call's signature against the key a service ALREADY
// PINS for the named caller (ADR 0042 decision 2). It returns an error when
// the caller is unknown or the signature does not verify; the call's carried
// key is never trusted on its own. A service supplies this — the SDK provides
// identity and transport, and the verifier is how a service says which callers
// it recognises.
type CallerVerifier func(caller principal.Ref, payload, sig []byte) error

// VerifyCall verifies a call, in order: the wire version is spoken, the
// signature is checked against the caller's PINNED key (never the carried one,
// ADR 0042 decision 2), the caller's carried key is bound by that signature,
// and the timestamp and expiry checks are applied. It returns the caller's
// verified reference and its agreement-independent public key.
//
// A nil verifier is refused rather than defaulting open: a key that arrives in
// the call proves nothing (the fail-closed direction, ADR 0021).
func VerifyCall(c *Call, now time.Time, verify CallerVerifier, skew time.Duration) (principal.Ref, error) {
	if c == nil {
		return principal.Ref{}, fmt.Errorf("%w: nil call", ErrMalformedFrame)
	}
	if verify == nil {
		return principal.Ref{}, fmt.Errorf("%w: a key that arrives in the call proves nothing", ErrCallerUnverified)
	}
	if c.Version != WireVersion {
		return principal.Ref{}, fmt.Errorf("%w: call version %d (want %d)", ErrVersionUnsupported, c.Version, WireVersion)
	}
	if len(c.Sig) != ed25519.SignatureSize || len(c.CallerKey) != ed25519.PublicKeySize {
		return principal.Ref{}, fmt.Errorf("%w: call is not signed", ErrCallerUnverified)
	}
	caller, err := principal.Parse(c.Caller)
	if err != nil {
		return principal.Ref{}, fmt.Errorf("%w: caller reference: %v", ErrCallerUnverified, err)
	}
	payload, err := SigningPayload(c)
	if err != nil {
		return principal.Ref{}, fmt.Errorf("%w: %v", ErrMalformedFrame, err)
	}
	if err := verify(caller, payload, c.Sig); err != nil {
		return principal.Ref{}, fmt.Errorf("%w: caller %s: %v", ErrCallerUnverified, caller, err)
	}
	if skew <= 0 {
		skew = DefaultClockSkew
	}
	if !now.IsZero() {
		if c.SentAt.After(now.Add(skew)) {
			return principal.Ref{}, fmt.Errorf("%w: timestamp %s is more than %s in the future", ErrCallExpired, c.SentAt, skew)
		}
		if !c.ExpiresAt.IsZero() && c.ExpiresAt.Before(now) {
			return principal.Ref{}, fmt.Errorf("%w: expired %s", ErrCallExpired, c.ExpiresAt)
		}
	}
	return caller, nil
}
