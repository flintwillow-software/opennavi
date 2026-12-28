package rendezvous

import (
	"crypto/ed25519"
	"fmt"
)

// This file is the identity binding of ADR 0031 decision 2, expressed without
// libp2p: a peer's PeerID is a pure function of its Ed25519 principal key, so a
// record whose claimed PeerID does not derive from the PINNED key is a forgery
// attempt (ADR 0061 decision 4).
//
// The derivation is stdlib-only on purpose, and it is the same one
// navi/identity.go performs for the navi's own PeerID (and navi/presence.go for
// the check): a libp2p Ed25519 PeerID is base58btc of an identity multihash over
// the protobuf-encoded public key —
//
//	0x00            identity multihash code
//	0x24            length (36 = 4-byte protobuf prefix + 32-byte key)
//	0x08 0x01 0x12 0x20   protobuf: field 1 (type) = 1 (Ed25519), field 2
//	                      (data) = 32-byte bytes
//	<32-byte key>
//
// — a fixed 36-byte layout, so no protobuf, multihash, or libp2p dependency is
// needed. That keeps this contract package's closure at stdlib + service +
// principal (ADR 0004), which is what lets a non-navi provider build and verify
// a record without pulling in a host (ADR 0032 decision 3). service/p2p's test
// cross-checks this port against libp2p's own derivation.

// PeerIDFor derives the libp2p PeerID an Ed25519 public key yields, as its
// string form. A key of the wrong length is refused rather than encoded.
func PeerIDFor(pub ed25519.PublicKey) (string, error) {
	if len(pub) != ed25519.PublicKeySize {
		return "", fmt.Errorf("rendezvous: key is not an Ed25519 public key")
	}
	buf := make([]byte, 0, 38)
	buf = append(buf, 0x00, 0x24)             // identity multihash, length 36
	buf = append(buf, 0x08, 0x01, 0x12, 0x20) // protobuf: Ed25519, 32 bytes
	buf = append(buf, pub...)
	return base58Encode(buf), nil
}

// base58Alphabet is the Bitcoin base58 alphabet libp2p uses for PeerIDs.
const base58Alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

// base58Encode encodes bytes in base58btc. It is a few lines of long division
// rather than a dependency, because this is the only base58 use in the package.
func base58Encode(input []byte) string {
	if len(input) == 0 {
		return ""
	}
	// Leading zero bytes are encoded as leading '1' characters.
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	digits := []byte{0}
	for _, b := range input[zeros:] {
		carry := int(b)
		for i := 0; i < len(digits); i++ {
			carry += int(digits[i]) << 8
			digits[i] = byte(carry % 58)
			carry /= 58
		}
		for carry > 0 {
			digits = append(digits, byte(carry%58))
			carry /= 58
		}
	}
	out := make([]byte, 0, zeros+len(digits))
	for i := 0; i < zeros; i++ {
		out = append(out, '1')
	}
	for i := len(digits) - 1; i >= 0; i-- {
		out = append(out, base58Alphabet[digits[i]])
	}
	return string(out)
}
