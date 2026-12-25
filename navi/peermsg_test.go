package navi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
)

// peerTestIdentity builds an in-memory Identity for envelope tests.
func peerTestIdentity(t *testing.T, name string) *Identity {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	id, err := NewIdentity(name, priv)
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	return id
}

func TestPeerEnvelopeRoundTrip(t *testing.T) {
	now := time.Now().UTC()
	sender := peerTestIdentity(t, "bastilli")
	recipient := peerTestIdentity(t, "tutore")
	recipientX, err := recipient.x25519Public()
	if err != nil {
		t.Fatalf("recipient agreement key: %v", err)
	}

	env, err := NewPeerEnvelope(sender.Ref(), recipient.Ref(), "", 1, []byte("ship the thing"), now)
	if err != nil {
		t.Fatalf("NewPeerEnvelope: %v", err)
	}
	signed, err := SignPeerEnvelope(env, sender)
	if err != nil {
		t.Fatalf("SignPeerEnvelope: %v", err)
	}
	sealed, err := SealPeerEnvelope(signed, sender, recipientX)
	if err != nil {
		t.Fatalf("SealPeerEnvelope: %v", err)
	}

	// A third party's key learns nothing from the wire form.
	eavesdropper := peerTestIdentity(t, "eavesdropper")
	if _, _, err := OpenPeerEnvelope(sealed, eavesdropper, now, nil); err == nil {
		t.Fatal("a third identity opened a box sealed to another recipient")
	}

	verify := func(from principal.Ref, payload, sig []byte) error {
		if from != sender.Ref() {
			t.Fatalf("verify called for %s, want %s", from, sender.Ref())
		}
		if !ed25519.Verify(sender.PublicKey(), payload, sig) {
			return ErrUnauthenticated
		}
		return nil
	}
	got, _, err := OpenPeerEnvelope(sealed, recipient, now, verify)
	if err != nil {
		t.Fatalf("OpenPeerEnvelope: %v", err)
	}
	if got.ID != env.ID || got.From != env.From || got.To != env.To || got.Seq != env.Seq {
		t.Fatalf("round-trip lost fields: got %+v", got)
	}
	if !bytes.Equal(got.Body, env.Body) {
		t.Fatalf("body = %q, want %q", got.Body, env.Body)
	}
}

func TestPeerEnvelopeRefusesTampering(t *testing.T) {
	now := time.Now().UTC()
	sender := peerTestIdentity(t, "bastilli")
	recipient := peerTestIdentity(t, "tutore")
	recipientX, _ := recipient.x25519Public()

	env, _ := NewPeerEnvelope(sender.Ref(), recipient.Ref(), "", 1, []byte("clean"), now)
	signed, err := SignPeerEnvelope(env, sender)
	if err != nil {
		t.Fatalf("SignPeerEnvelope: %v", err)
	}
	sealed, err := SealPeerEnvelope(signed, sender, recipientX)
	if err != nil {
		t.Fatalf("SealPeerEnvelope: %v", err)
	}

	// Tampering with the sealed bytes breaks the box.
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-3] ^= 0xff
	if _, _, err := OpenPeerEnvelope(tampered, recipient, now, func(principal.Ref, []byte, []byte) error { return nil }); err == nil {
		t.Fatal("a tampered sealed envelope opened")
	}

	// A swapped outer agreement key fails the signed-copy check.
	var wire sealedEnvelope
	if err := json.Unmarshal(sealed, &wire); err != nil {
		t.Fatalf("unmarshal sealed: %v", err)
	}
	impostor := peerTestIdentity(t, "impostor")
	impostorX, _ := impostor.x25519Public()
	wire.XKey = impostorX
	swapped, _ := json.Marshal(wire)
	if _, _, err := OpenPeerEnvelope(swapped, recipient, now, func(principal.Ref, []byte, []byte) error { return nil }); err == nil {
		t.Fatal("an envelope with a swapped agreement key opened")
	}
}

func TestPeerEnvelopeVerifiesAgainstThePinnedKey(t *testing.T) {
	now := time.Now().UTC()
	sender := peerTestIdentity(t, "bastilli")
	recipient := peerTestIdentity(t, "tutore")
	recipientX, _ := recipient.x25519Public()

	env, _ := NewPeerEnvelope(sender.Ref(), recipient.Ref(), "", 1, []byte("hi"), now)
	signed, _ := SignPeerEnvelope(env, sender)
	sealed, err := SealPeerEnvelope(signed, sender, recipientX)
	if err != nil {
		t.Fatalf("SealPeerEnvelope: %v", err)
	}

	// The trust check refuses an envelope whose signature does not verify
	// against the PINNED key — here, the pinned key belongs to someone else
	// than the claimed sender, so the carried key proves nothing.
	pinned := peerTestIdentity(t, "impostor")
	refuse := func(from principal.Ref, payload, sig []byte) error {
		if !ed25519.Verify(pinned.PublicKey(), payload, sig) {
			return ErrUnauthenticated
		}
		return nil
	}
	if _, _, err := OpenPeerEnvelope(sealed, recipient, now, refuse); err == nil {
		t.Fatal("an envelope from an untrusted key verified against a different pin")
	}
}

func TestPeerEnvelopeClockAndExpiry(t *testing.T) {
	now := time.Now().UTC()
	sender := peerTestIdentity(t, "bastilli")
	recipient := peerTestIdentity(t, "tutore")
	recipientX, _ := recipient.x25519Public()

	verifyOK := func(principal.Ref, []byte, []byte) error { return nil }

	// Far-future timestamps are refused: a signed timestamp is load-bearing.
	env, _ := NewPeerEnvelope(sender.Ref(), recipient.Ref(), "", 1, []byte("hi"), now.Add(time.Hour))
	signed, _ := SignPeerEnvelope(env, sender)
	sealed, _ := SealPeerEnvelope(signed, sender, recipientX)
	if _, _, err := OpenPeerEnvelope(sealed, recipient, now, verifyOK); err == nil {
		t.Fatal("an envelope from an hour in the future was accepted")
	}

	// An expired envelope is refused.
	expired, _ := NewPeerEnvelope(sender.Ref(), recipient.Ref(), "", 2, []byte("hi"), now)
	expired.ExpiresAt = now.Add(-time.Second)
	signed, _ = SignPeerEnvelope(expired, sender)
	sealed, _ = SealPeerEnvelope(signed, sender, recipientX)
	if _, _, err := OpenPeerEnvelope(sealed, recipient, now, verifyOK); err == nil {
		t.Fatal("an expired envelope was accepted")
	}

	// But one inside the skew window is fine.
	slightly, _ := NewPeerEnvelope(sender.Ref(), recipient.Ref(), "", 3, []byte("hi"), now)
	slightly.SentAt = now.Add(ClockSkew / 2)
	signed, _ = SignPeerEnvelope(slightly, sender)
	sealed, _ = SealPeerEnvelope(signed, sender, recipientX)
	if _, _, err := OpenPeerEnvelope(sealed, recipient, now, verifyOK); err != nil {
		t.Fatalf("an envelope inside the skew window was refused: %v", err)
	}
}

func TestPeerEnvelopeSealNeedsAnAgreementKey(t *testing.T) {
	now := time.Now().UTC()
	sender := peerTestIdentity(t, "bastilli")
	recipient := peerTestIdentity(t, "tutore")

	env, _ := NewPeerEnvelope(sender.Ref(), recipient.Ref(), "", 1, []byte("hi"), now)
	signed, _ := SignPeerEnvelope(env, sender)
	if _, err := SealPeerEnvelope(signed, sender, []byte("too short")); err == nil {
		t.Fatal("sealing to a malformed agreement key succeeded")
	}
	// And the signed payload carries the sender's agreement key, so a peer
	// that received a verified message can seal a reply without a relay.
	xPub, err := sender.x25519Public()
	if err != nil {
		t.Fatalf("sender agreement key: %v", err)
	}
	if len(signed.XKey) != 32 || !bytes.Equal(signed.XKey, xPub) {
		t.Fatalf("signed form does not carry the sender's agreement key")
	}
}
