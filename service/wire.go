package service

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// This file is the wire (ADR 0032 decision 1, open question 2): the frame
// codec and the version negotiation.
//
// A frame is length-prefixed JSON — a 4-byte big-endian length, then the
// encoded frame. The shape mirrors the peer transport's own framing discipline
// (navi/peerlink.go, internal/relay/relay.go): a peer protocol a fleet can
// interoperate on and a relay can debug beats a compact binary. The length is
// checked against a bound BEFORE the payload is allocated, so an announced
// oversize frame is refused rather than made the service's memory problem.
//
// Version negotiation is EXPLICIT and happens once per connection. The client
// opens with a hello naming the wire version it speaks; the server answers a
// welcome carrying its own version and its Declaration, or refuses with a
// named error when it does not speak the client's version. Nothing is guessed:
// a version the service does not speak is REFUSED, not ignored (ADR 0032 open
// question 2). A call that arrives before the handshake is refused too.

// FrameType discriminates a frame.
type FrameType string

const (
	// FrameHello opens a connection: the client proposes a wire version.
	FrameHello FrameType = "hello"
	// FrameWelcome answers a hello: the server's version and declaration.
	FrameWelcome FrameType = "welcome"
	// FrameCall carries one Call.
	FrameCall FrameType = "call"
	// FrameResult carries one operation result.
	FrameResult FrameType = "result"
	// FrameError carries a refusal. Either side may send it.
	FrameError FrameType = "error"
	// FrameChunk carries one chunk of a declared stream operation's answer
	// (ADR 0063 decision 1). It reuses Re as the call/stream correlation field
	// (the call id the chunk belongs to, exactly as a result frame does) and
	// Result as the chunk payload — no new frame fields, so a chunk is bounded
	// by the same frame bound as any other frame.
	FrameChunk FrameType = "chunk"
	// FrameEnd terminates a declared stream operation's answer (ADR 0063
	// decision 3). A clean end is this EXPLICIT frame, so a consumer can tell
	// "the provider finished the subscription" from "the transport dropped":
	// the frame that never arrives is the signal, not an ambiguous EOF.
	FrameEnd FrameType = "end"
)

// Errors reported by this package. Callers test with errors.Is.
var (
	// ErrVersionUnsupported is a peer that does not speak this wire version.
	// The negotiation refuses it rather than guessing (ADR 0032 open Q2).
	ErrVersionUnsupported = errors.New("service: wire version not spoken")
	// ErrFrameTooLarge is a frame whose announced length exceeds the bound.
	ErrFrameTooLarge = errors.New("service: frame exceeds the maximum size")
	// ErrMalformedFrame is a frame that is not decodable.
	ErrMalformedFrame = errors.New("service: malformed frame")
	// ErrNotNegotiated is a call received before the hello handshake.
	ErrNotNegotiated = errors.New("service: call before the version handshake")
	// ErrUnknownOperation is a call naming an operation the service did not
	// declare. It is refused, never handed to a backend.
	ErrUnknownOperation = errors.New("service: unknown operation")
	// ErrCallerUnverified is a call whose caller signature did not verify
	// against the pinned key. The carried key proves nothing (ADR 0042 d2).
	ErrCallerUnverified = errors.New("service: caller could not be verified")
	// ErrCallExpired is a call whose signed timestamp sits outside the clock
	// skew, or whose expiry has passed (ADR 0032 decision 4).
	ErrCallExpired = errors.New("service: call is outside the clock skew")
	// ErrCallerRefused is a call whose caller the service declined. The SDK
	// supplies no policy (ADR 0032 decision 5); this is how a service's own
	// gate reports its own refusal.
	ErrCallerRefused = errors.New("service: caller refused by the service")
	// ErrNotStreaming is a stream frame where none may appear, or a call for a
	// declared stream operation the backend cannot stream (ADR 0063 decision
	// 1). It makes "a non-streaming operation cannot emit chunks" a refusal a
	// caller can test with errors.Is rather than a convention.
	ErrNotStreaming = errors.New("service: operation is not a stream")
)

// Frame is one wire frame. The zero fields of a frame's type are unused; the
// union keeps the codec to ONE length-prefixed JSON shape rather than a
// message type per frame.
type Frame struct {
	// Version is the frame's wire version. On a hello it is the version the
	// client proposes; on every other frame it must equal the negotiated one.
	Version int `json:"v"`
	// Type discriminates the frame.
	Type FrameType `json:"t"`
	// Declaration is set on a welcome: what the service publishes about
	// itself (ADR 0032 decision 1).
	Declaration *Declaration `json:"declaration,omitempty"`
	// Call is set on a call frame.
	Call *Call `json:"call,omitempty"`
	// Re names the call id a result or error frame answers, so a client can
	// match an answer to its call. Empty when the frame answers no call.
	Re string `json:"re,omitempty"`
	// Result is set on a result frame: the operation's rendered result. On a
	// chunk frame it carries the chunk payload (ADR 0063 decision 1).
	Result string `json:"result,omitempty"`
	// Error is set on an error frame: a human-readable refusal.
	Error string `json:"error,omitempty"`
	// Code is the machine-readable refusal class on an error frame
	// ("version", "unknown_operation", "unverified", "expired", "refused",
	// "malformed", "too_large", "not_streaming", "internal").
	Code string `json:"code,omitempty"`
}

// Error codes carried on an error frame.
const (
	CodeVersion          = "version"
	CodeUnknownOperation = "unknown_operation"
	CodeUnverified       = "unverified"
	CodeExpired          = "expired"
	CodeRefused          = "refused"
	CodeMalformed        = "malformed"
	CodeTooLarge         = "too_large"
	CodeNotStreaming     = "not_streaming"
	CodeInternal         = "internal"
)

// CodeFor maps a refusal to its wire code. An unrecognized error is "internal".
func CodeFor(err error) string {
	switch {
	case errors.Is(err, ErrVersionUnsupported):
		return CodeVersion
	case errors.Is(err, ErrUnknownOperation):
		return CodeUnknownOperation
	case errors.Is(err, ErrCallerUnverified):
		return CodeUnverified
	case errors.Is(err, ErrCallExpired):
		return CodeExpired
	case errors.Is(err, ErrCallerRefused):
		return CodeRefused
	case errors.Is(err, ErrMalformedFrame):
		return CodeMalformed
	case errors.Is(err, ErrFrameTooLarge):
		return CodeTooLarge
	case errors.Is(err, ErrNotStreaming):
		return CodeNotStreaming
	default:
		return CodeInternal
	}
}

// WriteFrame encodes f with a 4-byte big-endian length prefix and writes it.
// An encoded frame larger than max is refused before any byte is written, so a
// service cannot be made to emit an oversize frame either.
func WriteFrame(w io.Writer, f *Frame, max int) error {
	if f == nil {
		return fmt.Errorf("%w: nil frame", ErrMalformedFrame)
	}
	if max <= 0 {
		max = DefaultMaxFrame
	}
	body, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("service: encode frame: %w", err)
	}
	if len(body) > max {
		return fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, len(body), max)
	}
	var head [4]byte
	binary.BigEndian.PutUint32(head[:], uint32(len(body)))
	if _, err := w.Write(head[:]); err != nil {
		return fmt.Errorf("service: write frame header: %w", err)
	}
	if _, err := w.Write(body); err != nil {
		return fmt.Errorf("service: write frame body: %w", err)
	}
	return nil
}

// ReadFrame reads one length-prefixed frame. An io.EOF at the frame boundary
// is returned as io.EOF (a clean end of stream); an EOF inside a frame is
// io.ErrUnexpectedEOF.
func ReadFrame(r io.Reader, max int) (*Frame, error) {
	if max <= 0 {
		max = DefaultMaxFrame
	}
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("service: read frame header: %w", err)
	}
	n := binary.BigEndian.Uint32(head[:])
	if int(n) > max {
		return nil, fmt.Errorf("%w: %d > %d", ErrFrameTooLarge, n, max)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, fmt.Errorf("service: read frame body: %w", err)
	}
	var f Frame
	if err := json.Unmarshal(body, &f); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedFrame, err)
	}
	return &f, nil
}
