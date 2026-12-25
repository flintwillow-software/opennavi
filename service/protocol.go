// Package service is the service protocol contract (ADR 0032 decision 1): ONE
// versioned protocol carrying an operation name plus arguments, and a service
// that declares its operations as data.
//
// It is a CONTRACT package (ADR 0004): public, dependency-light, and free of
// any navi import — a provider runs the SDK as its own process and must never
// pull in the composition root (ADR 0032 decision 3). This package carries the
// wire vocabulary only; the serving core is service/server.
//
// Operations reuse tool.Def (ADR 0032 decision 1), so an operation's argument
// schema IS the schema a consumer's tool carries: a consumer maps an operation
// 1:1 to a tool, and there is ONE schema, not two. Adding a service or an
// operation is a declaration, never a new wire contract.
//
// What this package deliberately does NOT decide: authorization. The SDK
// provides identity and transport security, not policy — what a call may do
// against a backend is the backend's own decision (ADR 0032 decision 5).
package service

import "time"

const (
	// ProtocolID is the single versioned libp2p protocol a service serves.
	// Adding a service or an operation is a DECLARATION, never a new wire
	// contract (ADR 0032 decision 1).
	ProtocolID = "/opennavi/service/1.0.0"

	// WireVersion is the frame codec's version (ADR 0032 open question 2,
	// framing). It is negotiated EXPLICITLY: a peer that does not speak it is
	// refused with a named error, never guessed at.
	WireVersion = 1
)

// DefaultMaxFrame bounds one frame's payload. A frame that announces more than
// the bound is refused before it is allocated, so a hostile peer cannot make
// the service allocate arbitrarily.
const DefaultMaxFrame = 1 << 20 // 1 MiB

// DefaultClockSkew is how far into the future a signed call's timestamp may
// sit before the call is refused. A signed timestamp is load-bearing, so the
// bound forgives ordinary drift and nothing more — the same discipline the
// peer envelope applies (ADR 0032 decision 4; ADR 0059 decision 6).
const DefaultClockSkew = 2 * time.Minute
