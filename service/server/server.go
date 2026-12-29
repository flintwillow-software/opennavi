// Package server is the standalone provider SDK (ADR 0032 decision 3): the
// half a provider runs to expose a service over the service protocol. It
// declares operations, serves them over a transport, verifies the caller, and
// hands the call to the backend.
//
// It does NOT require a navi — a service like GitHub, or one of ours, runs it
// as its own process (ADR 0032 decision 3). It provides identity and transport
// security and NOT policy (ADR 0032 decision 5): whether a call may do what it
// asks against a backend is the backend's own decision, expressed through the
// Backend's CallerAllowed hook and the SDK's signature verification.
//
// The serving core here is TRANSPORT-NEUTRAL. The protocol ID
// (service.ProtocolID) is a libp2p protocol, and the libp2p adapter is a later
// slice; this core speaks the frame codec over any byte stream, so the
// handshake, the version negotiation, the caller verification and the dispatch
// are all exercised by an in-process client with no libp2p in the loop — and
// the adapter, when it lands, is a thin net.Conn-to-Serve mapping.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/service"
	"github.com/flintwillow-software/opennavi/tool/registry"
)

// Backend is a service's own implementation: what a call actually does. The
// SDK hands it the verified caller and the validated arguments and returns the
// rendered result — or an error, which travels back to the caller as a refusal
// (ADR 0032 decision 5: authorization is the service's own, so a backend's
// error is the service's decision).
type Backend interface {
	// Call runs one operation against the backend and returns its rendered
	// result. The caller is already verified and the arguments already
	// validated against the declared schema.
	Call(ctx context.Context, caller principal.Ref, operation string, args map[string]any) (string, error)
}

// StreamSink receives one chunk of a declared stream operation's answer. It is
// the ONLY path to a chunk frame: a backend calls it once per chunk, and the
// call blocks on the transport's own flow control when the consumer is not
// reading (ADR 0063 decision 2 — no credit or window frames exist). A sink
// error (the stream is broken, or the chunk exceeds the frame bound) is
// returned to the backend, which is expected to stop.
type StreamSink func(chunk string) error

// StreamBackend is a backend that can serve a declared STREAM operation (ADR
// 0063 decision 1). It is OPTIONAL and SEPARATE from Backend rather than a
// widening of it: an ordinary request/response backend keeps implementing
// Backend alone, and a service that declares a stream operation but whose
// backend does not implement StreamBackend is refused at dispatch with
// ErrNotStreaming rather than silently answering nothing.
//
// Stream yields the subscription's chunks through sink and returns when the
// subscription ends. An error means the stream was CUT — the server writes an
// error frame and then an end frame (ADR 0063 decision 3: error-then-end), so
// the consumer always sees a terminal frame and never mistakes a fault for a
// clean finish. There is no resumption and no server-side subscription state:
// a dropped stream ends the subscription, and a re-subscription is a new call.
//
// An error the backend has ALREADY classified keeps its class on the wire: a
// backend that cannot serve a declared stream operation returns
// service.ErrNotStreaming, and the consumer sees the `not_streaming` refusal
// rather than a generic cut. An unclassified backend error is reported as the
// service's own refusal (ErrCallerRefused), which is what a cut is.
type StreamBackend interface {
	Stream(ctx context.Context, caller principal.Ref, operation string, args map[string]any, sink StreamSink) error
}

// BackendFunc adapts a function to a Backend.
type BackendFunc func(ctx context.Context, caller principal.Ref, operation string, args map[string]any) (string, error)

// Call implements Backend.
func (f BackendFunc) Call(ctx context.Context, caller principal.Ref, operation string, args map[string]any) (string, error) {
	return f(ctx, caller, operation, args)
}

// CallerAllowed is the service's own gate on a caller (ADR 0032 decision 5):
// the SDK verified the caller's identity, and this decides whether that
// verified caller may call the service at all. A nil gate allows any verified
// caller — the SDK's fail-closed default is on IDENTITY (an unverifiable call
// is refused), and admission is the service's to set, not the SDK's to guess.
//
// It receives the OPERATION the call names, because a service's own admission
// is per-operation: a navi provider's gate is its compiled policy consulted
// for `call:<service>.<op>` (ADR 0064 decision 3), which asks "may this
// verified principal call this operation of this service?" and cannot be
// answered from the caller alone. The operation is the one the call CLAIMS —
// the gate runs before the declaration is consulted — so a gate is asked
// about an operation the service does not declare too, and a policy with no
// capability for it refuses, which is the fail-closed direction.
type CallerAllowed func(caller principal.Ref, operation string) error

// Config is a service's configuration. Declaration and Backend are required.
type Config struct {
	// Declaration is what the service publishes: its name, version and
	// operations (ADR 0032 decision 1).
	Declaration service.Declaration
	// Backend is the service's implementation (ADR 0032 decision 5).
	Backend Backend
	// Verify verifies a call's signature against the key this service pins
	// for the named caller (ADR 0042 decision 2). Required: a key that
	// arrives in the call proves nothing, so a nil verifier is refused at
	// construction rather than defaulting open.
	Verify service.CallerVerifier
	// Allow is the service's own admission gate (ADR 0032 decision 5). Nil
	// admits any caller whose signature verified.
	Allow CallerAllowed
	// ClockSkew is how far into the future a signed call's timestamp may sit.
	// Zero uses service.DefaultClockSkew.
	ClockSkew time.Duration
	// MaxFrame bounds one frame's payload. Zero uses service.DefaultMaxFrame.
	MaxFrame int
	// Now is the clock, injected so tests control it. Nil uses time.Now.
	Now func() time.Time
}

// Server serves a declared service over any byte stream. Build with New.
type Server struct {
	decl     service.Declaration
	backend  Backend
	verify   service.CallerVerifier
	allow    CallerAllowed
	skew     time.Duration
	maxFrame int
	now      func() time.Time
}

// New builds a server from cfg, validating the declaration and the required
// configuration. It fails rather than serving a malformed declaration or an
// open door (no verifier).
func New(cfg Config) (*Server, error) {
	if err := cfg.Declaration.Validate(); err != nil {
		return nil, err
	}
	if cfg.Backend == nil {
		return nil, fmt.Errorf("service/server: %s: a backend is required", cfg.Declaration.ServiceName())
	}
	if cfg.Verify == nil {
		return nil, fmt.Errorf("service/server: %s: a caller verifier is required (a key that arrives in the call proves nothing)", cfg.Declaration.ServiceName())
	}
	s := &Server{
		decl:     cfg.Declaration,
		backend:  cfg.Backend,
		verify:   cfg.Verify,
		allow:    cfg.Allow,
		skew:     cfg.ClockSkew,
		maxFrame: cfg.MaxFrame,
		now:      cfg.Now,
	}
	if s.skew <= 0 {
		s.skew = service.DefaultClockSkew
	}
	if s.maxFrame <= 0 {
		s.maxFrame = service.DefaultMaxFrame
	}
	if s.now == nil {
		s.now = time.Now
	}
	return s, nil
}

// Declaration returns the served declaration.
func (s *Server) Declaration() service.Declaration { return s.decl }

// Serve handles one connection on rw until it ends. It performs the version
// handshake, then reads and answers calls one at a time in order. A refusal is
// written as an error frame and the connection continues, so one bad call does
// not take the connection down; a framing error ends it.
//
// A stream carries one service's calls, so Serve is per-connection and safe to
// run concurrently on many streams.
func (s *Server) Serve(ctx context.Context, rw io.ReadWriter) error {
	if rw == nil {
		return fmt.Errorf("service/server: nil stream")
	}
	negotiated, err := s.handshake(rw)
	if err != nil {
		return err
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		frame, err := service.ReadFrame(rw, s.maxFrame)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil // clean end of stream
			}
			// A framing error cannot be answered reliably (the stream is out
			// of sync), so report it as an error frame when we can and end.
			_ = s.writeError(rw, "", err)
			return err
		}
		if frame.Type != service.FrameCall || frame.Call == nil {
			if err := s.writeError(rw, "", fmt.Errorf("%w: expected a call frame", service.ErrMalformedFrame)); err != nil {
				return err
			}
			continue
		}
		if err := s.handleCall(ctx, rw, negotiated, frame.Call); err != nil {
			return err
		}
	}
}

// handshake performs the explicit version negotiation: read the client's
// hello, and answer a welcome carrying this service's version and declaration,
// or refuse a version this service does not speak (ADR 0032 open Q2). It
// returns the negotiated wire version.
func (s *Server) handshake(rw io.ReadWriter) (int, error) {
	frame, err := service.ReadFrame(rw, s.maxFrame)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		_ = s.writeError(rw, "", err)
		return 0, err
	}
	if frame.Type != service.FrameHello {
		err := fmt.Errorf("%w: connection must open with a hello", service.ErrMalformedFrame)
		_ = s.writeError(rw, "", err)
		return 0, err
	}
	if frame.Version != service.WireVersion {
		err := fmt.Errorf("%w: client speaks %d, this service speaks %d", service.ErrVersionUnsupported, frame.Version, service.WireVersion)
		_ = s.writeError(rw, "", err)
		return 0, err
	}
	decl := s.decl
	if err := service.WriteFrame(rw, &service.Frame{
		Version:     service.WireVersion,
		Type:        service.FrameWelcome,
		Declaration: &decl,
	}, s.maxFrame); err != nil {
		return 0, err
	}
	return frame.Version, nil
}

// handleCall verifies and dispatches one call, writing a result or an error
// frame. It returns an error only when writing the answer fails (the stream is
// broken); a refusal is a successful handling.
func (s *Server) handleCall(ctx context.Context, rw io.ReadWriter, negotiated int, call *service.Call) error {
	// The call's own version must match the negotiated one; a call that
	// names another version is a negotiation bypass attempt.
	if call.Version != negotiated {
		return s.writeError(rw, call.ID, fmt.Errorf("%w: call version %d is not the negotiated %d", service.ErrVersionUnsupported, call.Version, negotiated))
	}
	if call.Service != s.decl.ServiceName() {
		return s.writeError(rw, call.ID, fmt.Errorf("%w: call is for service %q, this is %q", service.ErrUnknownOperation, call.Service, s.decl.ServiceName()))
	}

	// Identity first: the signature is verified against the PINNED key
	// (ADR 0042 decision 2) before anything about the operation is consulted.
	caller, err := service.VerifyCall(call, s.now(), s.verify, s.skew)
	if err != nil {
		return s.writeError(rw, call.ID, err)
	}

	// The service's own admission gate (ADR 0032 decision 5). It is asked
	// about the operation the call CLAIMS (see CallerAllowed), before the
	// declaration is consulted, so a gate that IS a compiled policy answers
	// "may this verified caller call this operation of this service?".
	if s.allow != nil {
		if err := s.allow(caller, call.Operation); err != nil {
			return s.writeError(rw, call.ID, fmt.Errorf("%w: %v", service.ErrCallerRefused, err))
		}
	}

	// The operation must be declared, and its arguments must validate against
	// the declared schema before the backend sees them (ADR 0032 decision 1).
	op, ok := s.decl.Operation(call.Operation)
	if !ok {
		return s.writeError(rw, call.ID, fmt.Errorf("%w: %q", service.ErrUnknownOperation, call.Operation))
	}
	if err := registry.ValidateArgs(op.Def.InputSchema.Raw(), call.Args); err != nil {
		return s.writeError(rw, call.ID, fmt.Errorf("%w: %q arguments: %v", service.ErrMalformedFrame, call.Operation, err))
	}

	// Dispatch on the DECLARED kind (ADR 0063 decision 1): the declaration is
	// what decides whether a call is answered by one result frame or by a
	// sequence of chunks. A non-streaming operation has no chunk path at all —
	// handleStream is the only place a chunk frame is written, and it is
	// reached only through a declared stream — so "a non-streaming operation
	// cannot emit chunks" is structural, not a convention.
	if op.Streams() {
		return s.handleStream(ctx, rw, negotiated, call, caller)
	}

	result, err := s.backend.Call(ctx, caller, call.Operation, call.Args)
	if err != nil {
		// The backend's error is the service's decision (ADR 0032 d5): pass
		// it back as a refusal, not as an internal fault.
		return s.writeError(rw, call.ID, fmt.Errorf("%w: %v", service.ErrCallerRefused, err))
	}
	return service.WriteFrame(rw, &service.Frame{
		Version: negotiated,
		Type:    service.FrameResult,
		Re:      call.ID,
		Result:  result,
	}, s.maxFrame)
}

// handleStream serves one call for a DECLARED stream operation (ADR 0063
// decisions 1 and 3). It requires a StreamBackend; a backend that cannot
// stream is refused with ErrNotStreaming rather than answered with a result
// frame, and it writes one chunk frame per sink call followed by an end frame.
// A backend error after chunks is written as an error frame and THEN an end
// frame, so the consumer always sees a terminal frame and can tell a cut from
// a clean end.
//
// The server keeps NO per-subscription state: nothing here survives the call,
// so a dropped stream ends the subscription and a re-subscription is a new
// call. Backpressure is the transport's own flow control — the sink writes
// synchronously and blocks when the consumer is not reading (decision 2).
func (s *Server) handleStream(ctx context.Context, rw io.ReadWriter, negotiated int, call *service.Call, caller principal.Ref) error {
	streamer, ok := s.backend.(StreamBackend)
	if !ok {
		return s.writeError(rw, call.ID, fmt.Errorf("%w: %q", service.ErrNotStreaming, call.Operation))
	}
	sink := func(chunk string) error {
		return service.WriteFrame(rw, &service.Frame{
			Version: negotiated,
			Type:    service.FrameChunk,
			Re:      call.ID,
			Result:  chunk,
		}, s.maxFrame)
	}
	if err := streamer.Stream(ctx, caller, call.Operation, call.Args, sink); err != nil {
		// A cut stream is SIGNALLED (decision 3): an error frame, then a
		// terminal end frame. The end frame is written even when the error
		// frame's own write failed, so the consumer is never left without a
		// terminal frame when the stream is still writable.
		//
		// A backend's OWN classified refusal keeps its class: a stream
		// operation the backend cannot serve is ErrNotStreaming (the declared
		// kind and the backend disagree), and reporting that as a generic cut
		// would lose the one thing the caller can act on. An unclassified
		// backend error IS a cut, and is reported as the service's own refusal.
		refusal := err
		if service.CodeFor(err) == service.CodeInternal {
			refusal = fmt.Errorf("%w: %v", service.ErrCallerRefused, err)
		}
		_ = s.writeError(rw, call.ID, refusal)
	}
	return service.WriteFrame(rw, &service.Frame{
		Version: negotiated,
		Type:    service.FrameEnd,
		Re:      call.ID,
	}, s.maxFrame)
}

// writeError writes an error frame naming the call it answers (when known) and
// the refusal's wire code.
func (s *Server) writeError(rw io.ReadWriter, re string, err error) error {
	code := service.CodeFor(err)
	msg := err.Error()
	if msg == "" {
		msg = strings.TrimSpace(code)
	}
	return service.WriteFrame(rw, &service.Frame{
		Version: service.WireVersion,
		Type:    service.FrameError,
		Re:      re,
		Error:   msg,
		Code:    code,
	}, s.maxFrame)
}
