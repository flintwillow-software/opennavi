// Package framing is the length-prefixed frame codec the navi's libp2p
// protocols share: a u32 big-endian length header followed by the body. It
// was copied into each protocol (navi/peerlink.go, internal/relay) and this
// package is the ONE implementation, so a new protocol — the p2p portal
// binding (portal/p2p) — speaks the same discipline rather than a fourth
// near-copy (ADR 0072).
//
// It is deliberately io.Reader/io.Writer based and libp2p-free: a libp2p
// stream satisfies io.ReadWriter, and an in-process pipe does too, so the
// codec is exercised without a host.
package framing

import (
	"encoding/binary"
	"fmt"
	"io"
)

// Write writes one frame: a u32 big-endian length, then the body. An empty
// body writes a zero-length header (a frame that carries nothing, distinct
// from an end of stream).
func Write(w io.Writer, body []byte) error {
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(body)))
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	if len(body) == 0 {
		return nil
	}
	_, err := w.Write(body)
	return err
}

// Read reads one frame. max bounds the body: a header naming more than max is
// refused before any allocation, so a hostile or corrupt peer cannot make the
// reader allocate arbitrarily. A zero-length frame returns (nil, nil).
func Read(r io.Reader, max int) ([]byte, error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if max > 0 && int64(n) > int64(max) {
		return nil, fmt.Errorf("framing: frame too large (%d bytes, max %d)", n, max)
	}
	if n == 0 {
		return nil, nil
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return body, nil
}
