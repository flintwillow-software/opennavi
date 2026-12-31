package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the TRANSPORT-NEUTRAL serving core of the unified portal
// stream (ADR 0072, ADR 0019). The HTTP gateway (gateway.go, stream.go) and
// the libp2p binding (portal/p2p) are two bindings of ONE implementation:
// each turns its transport's bytes into a portal.Actor and a portal.Frame,
// and this core decides — dispatch, the opening snapshot, the version
// preamble, the credential wire form and the canonical signed message — so
// the two bindings can never drift into two dialects.
//
// It stays stdlib-only and libp2p-free on purpose: portal/ (and so this
// package) must never import libp2p (ADR 0004, ADR 0032 decision 3). The
// libp2p side lives in portal/p2p and speaks to this core through Core, which
// names bytes and nothing else.

// Core serves the unified portal stream to any binding. It holds the same
// handles the gateway does — the control portal, the observation
// subscription, the object surface, and the authenticator — so a binding
// builds one and drives it.
type Core struct {
	control portal.Portal
	objects object.Surface
	obs     portal.Observer
	auth    portal.Authenticator
	log     Logger

	// mu guards sub. Close may run while a binding's serving goroutine is
	// inside Notify or Flush (the p2p adapter stops the core from another
	// goroutine), so every read and the one write go through the lock
	// rather than racing on the field.
	mu  sync.RWMutex
	sub portal.Subscription
}

// subscription returns the current observation subscription, or nil when the
// core has none (no observer wired, or Close has released it).
func (c *Core) subscription() portal.Subscription {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.sub
}

// Logger is the minimal logging seam a Core reports a refusal through. It is
// satisfied by *slog.Logger, so the core carries no logging dependency of its
// own.
type Logger interface {
	Error(msg string, kv ...any)
}

// NewCore builds a serving core over the given handles. obs may be nil (no
// observation feed); auth may be nil (every attachment refused — fail
// closed). One observation mailbox is subscribed here, with
// DefaultSubscriptionCap, and released by Close.
func NewCore(control portal.Portal, objects object.Surface, obs portal.Observer, auth portal.Authenticator, log Logger) *Core {
	c := &Core{control: control, objects: objects, obs: obs, auth: auth, log: log}
	if obs != nil {
		c.sub = obs.Subscribe(DefaultSubscriptionCap)
	}
	return c
}

// Close releases the core's observation subscription. Safe to call more than
// once, and safe to call while another goroutine is inside Notify or Flush:
// the subscription is taken under the lock and cleared before it is closed,
// so a concurrent reader sees either the subscription or nil, never a torn
// value. A reader that captured the subscription before the clear may still
// use it — Subscription.Close leaves already-queued events readable.
func (c *Core) Close() {
	c.mu.Lock()
	sub := c.sub
	c.sub = nil
	c.mu.Unlock()
	if sub != nil {
		sub.Close()
	}
}

func (c *Core) logf(msg string, kv ...any) {
	if c.log != nil {
		c.log.Error(msg, kv...)
	}
}

// ── attachment ──────────────────────────────────────────────────────────

// Actor builds the actor a verified principal and a binding's request facts
// name (ADR 0021 decision 9). A binding supplies its own transport label and
// channel; the core adds nothing, because the labels are load-bearing and one
// label must name one path.
func Actor(who principal.Ref, transport, channel, remoteAddr string, at time.Time) portal.Actor {
	return portal.Actor{
		Who: who,
		Info: portal.RequestInfo{
			Transport:  transport,
			Channel:    channel,
			RemoteAddr: remoteAddr,
			At:         at,
		},
	}
}

// Attach authenticates a credential and authorizes the attachment, returning
// the verified actor. It is the ONE place a connection's identity is decided
// (ADR 0022 decision 8): a core with no authenticator authenticates nobody
// (fail closed).
func (c *Core) Attach(ctx context.Context, cred portal.Credential, transport, channel, remoteAddr string, at time.Time) (portal.Actor, error) {
	if c.auth == nil {
		return portal.Actor{}, fmt.Errorf("%w: no authenticator wired (fail closed)", portal.ErrUnauthenticated)
	}
	cred.Now = at
	who, err := c.auth.Authenticate(ctx, cred)
	if err != nil {
		return portal.Actor{}, err
	}
	actor := Actor(who, transport, channel, remoteAddr, at)
	if err := c.attach(actor); err != nil {
		return portal.Actor{}, err
	}
	return actor, nil
}

// attach authorizes an already-verified actor through the wrapped control
// portal, exactly as the HTTP binding does.
func (c *Core) attach(actor portal.Actor) error {
	if c.control == nil {
		return fmt.Errorf("gateway: no control portal bound")
	}
	return c.control.Attach(actor)
}

// SurfaceFor returns the object surface as actor sees it (ADR 0022 decision
// 1): a scoping surface is asked for a per-connection view, so reads and
// actions authorize as the verified principal.
func (c *Core) SurfaceFor(actor portal.Actor) object.Surface {
	if c.objects == nil {
		return nil
	}
	if s, ok := c.objects.(portal.Scoper); ok {
		return s.Scope(actor)
	}
	return c.objects
}

// HasObjects reports whether an object surface is bound.
func (c *Core) HasObjects() bool { return c.objects != nil }

// HasFeed reports whether an observation feed is bound.
func (c *Core) HasFeed() bool { return c.subscription() != nil }

// ── stream frames ───────────────────────────────────────────────────────

// VersionFrame is the preamble frame a header-less binding writes first: it
// carries the frame dialect so a client refuses a stream it does not
// understand (ADR 0019 decision 9, ADR 0072).
func VersionFrame() portal.Frame {
	return portal.Frame{Kind: portal.FrameVersion, Version: portal.StreamVersion}
}

// EncodeFrame marshals one frame, so every binding writes the same bytes for
// the same frame.
func EncodeFrame(f portal.Frame) ([]byte, error) {
	blob, err := json.Marshal(f)
	if err != nil {
		return nil, fmt.Errorf("gateway: encode frame: %w", err)
	}
	return blob, nil
}

// DecodeFrame parses one frame's bytes. A binding uses it on both directions.
func DecodeFrame(blob []byte) (portal.Frame, error) {
	var f portal.Frame
	if err := json.Unmarshal(blob, &f); err != nil {
		return portal.Frame{}, fmt.Errorf("gateway: decode frame: %w", err)
	}
	return f, nil
}

// ErrVersion is the refusal a client or server makes when a stream carries a
// frame dialect it does not speak.
var ErrVersion = errors.New("gateway: stream version mismatch")

// CheckVersionFrame returns nil when the preamble frame carries the version
// this binding speaks, and ErrVersion otherwise. A binding calls it on the
// first frame of a stream it did not write.
func CheckVersionFrame(f portal.Frame) error {
	if f.Kind != portal.FrameVersion {
		return fmt.Errorf("%w: first frame is %q, not a version preamble", ErrVersion, f.Kind)
	}
	if f.Version != portal.StreamVersion {
		return fmt.Errorf("%w: stream is version %d, want %d", ErrVersion, f.Version, portal.StreamVersion)
	}
	return nil
}

// ── dispatch ────────────────────────────────────────────────────────────

// Dispatch performs one Surface call (or creation) and maps the outcome onto
// a result. It echoes the call's Req as Result.Re, so a binding that
// interleaves calls and pushes can match each result to its call; a call with
// no Req yields a result with no Re, exactly as the HTTP binding produces.
func (c *Core) Dispatch(actor portal.Actor, call *portal.Call) portal.Result {
	res, _ := c.dispatch(actor, call)
	res.Re = call.Req
	return res
}

// DispatchStatus is Dispatch plus the status class of the outcome, so a
// binding that answers with a transport status (the HTTP POST channel) keeps
// its typed errors (403 refusal, 404 missing, ...). It echoes the call's Req
// as Result.Re like Dispatch.
func (c *Core) DispatchStatus(actor portal.Actor, call *portal.Call) (portal.Result, int) {
	res, status := c.dispatch(actor, call)
	res.Re = call.Req
	return res, status

}

// dispatch is the body of Dispatch, kept separate so a binding can keep its
// own status mapping beside the result. It returns the result and the status
// class of a failure.
func (c *Core) dispatch(actor portal.Actor, call *portal.Call) (portal.Result, int) {
	switch call.Method {
	case portal.MethodTypes:
		types, err := c.SurfaceFor(actor).Types()
		if err != nil {
			return errResult(err)
		}
		return portal.Result{Types: types}, statusOK

	case portal.MethodList:
		objs, next, err := c.SurfaceFor(actor).List(call.Type, call.Query)
		if err != nil {
			return errResult(err)
		}
		return portal.Result{Objects: objs, Next: next}, statusOK

	case portal.MethodGet:
		obj, err := c.SurfaceFor(actor).Get(call.Type, call.ID)
		if err != nil {
			return errResult(err)
		}
		return portal.Result{Object: &obj}, statusOK

	case portal.MethodDetail:
		objs, next, err := c.SurfaceFor(actor).Detail(call.Type, call.ID, call.Detail, call.Query)
		if err != nil {
			return errResult(err)
		}
		return portal.Result{Objects: objs, Next: next}, statusOK

	case portal.MethodAct:
		if err := c.SurfaceFor(actor).Act(call.Type, call.ID, call.Action, call.Args); err != nil {
			return errResult(err)
		}
		return portal.Result{OK: true}, statusOK

	case portal.MethodWatch:
		if c.objects == nil {
			return portal.Result{Error: "gateway: no object surface bound"}, statusUnavailable
		}
		deltas, next, lost, err := c.objects.Watch(call.After)
		if err != nil {
			return errResult(err)
		}
		return portal.Result{Deltas: deltas, Cursor: next, Lost: lost}, statusOK

	case portal.MethodEnqueue:
		if c.control == nil {
			return portal.Result{Error: "gateway: no control portal bound"}, statusUnavailable
		}
		now := time.Now().UTC()
		t := &thought.Thought{
			ID:        fmt.Sprintf("portal-%d", now.UnixNano()),
			Prompt:    call.Prompt,
			Priority:  4,
			Status:    thought.ThoughtPending,
			CreatedAt: now,
			UpdatedAt: now,
		}
		if call.Priority >= 1 && call.Priority <= 10 {
			t.Priority = call.Priority
		}
		if call.DeferUntil != nil {
			t.DeferUntil = call.DeferUntil.UTC()
		}
		if err := c.control.Enqueue(actor, t); err != nil {
			return errResult(err)
		}
		return portal.Result{OK: true}, statusOK

	default:
		return portal.Result{Error: "gateway: unknown method " + call.Method}, statusBadRequest
	}
}

// Status classes a binding maps a dispatch outcome onto. They are plain ints
// rather than net/http constants so this core carries no net/http import; the
// HTTP binding turns them into http.Status* (the values are the same).
const (
	statusOK          = 200
	statusBadRequest  = 400
	statusForbidden   = 403
	statusNotFound    = 404
	statusUnavailable = 503
	statusInternal    = 500
	statusNotImpl     = 501
)

// errResult frames a failure with its status class.
func errResult(err error) (portal.Result, int) {
	return portal.Result{Error: err.Error()}, statusForError(err)
}

// StatusForError maps an error onto its status class, so a binding answers
// with the transport's refusal.
func StatusForError(err error) int { return statusForError(err) }

// statusForError classifies an error the way every binding should.
func statusForError(err error) int {
	if err == nil {
		return statusOK
	}
	switch {
	case errors.Is(err, portal.ErrUnauthorized):
		return statusForbidden
	case errors.Is(err, object.ErrUnknownType),
		errors.Is(err, object.ErrNotFound),
		errors.Is(err, object.ErrUnknownDetail):
		return statusNotFound
	case errors.Is(err, object.ErrUnknownAction),
		errors.Is(err, object.ErrInvalidArgs):
		return statusBadRequest
	case errors.Is(err, object.ErrUnsupported):
		return statusNotImpl
	default:
		return statusInternal
	}
}

// ── opening snapshot ────────────────────────────────────────────────────

// Snapshot is the bounded opening snapshot a fresh stream begins with: the
// descriptor set, then one bounded first page per declared type, then a done
// marker (ADR 0019 decision 2). The delta cursor is captured by the caller
// BEFORE it reads the snapshot, so a change during the snapshot is replayed
// as a delta afterwards rather than lost.
func (c *Core) Snapshot(actor portal.Actor) []portal.Frame {
	if c.objects == nil {
		return nil
	}
	surface := c.SurfaceFor(actor)
	types, err := surface.Types()
	if err != nil {
		return []portal.Frame{{Kind: portal.FrameResult, Result: &portal.Result{Error: err.Error()}}}
	}
	frames := make([]portal.Frame, 0, len(types)+2)
	frames = append(frames, portal.Frame{
		Kind:   portal.FrameResult,
		Result: &portal.Result{Types: types, Snapshot: true},
	})
	for _, t := range types {
		objs, next, lerr := surface.List(t.Name, object.Query{})
		if lerr != nil {
			continue
		}
		frames = append(frames, portal.Frame{
			Kind: portal.FrameResult,
			Result: &portal.Result{
				Type: t.Name, Objects: objs, Next: next, Snapshot: true,
			},
		})
	}
	frames = append(frames, portal.Frame{
		Kind:   portal.FrameResult,
		Result: &portal.Result{Snapshot: true, SnapshotDone: true},
	})
	return frames
}

// Flush writes everything new since the cursors through emit, advancing them.
// It returns false when emit reports the binding is gone (a write failed).
// Both bindings push through here, so the delta/event/lost discipline is one
// implementation (ADR 0019 decisions 5-6).
func (c *Core) Flush(deltaCursor, obsCursor *int, emit func(portal.Frame) bool) bool {
	if c.objects != nil && deltaCursor != nil {
		deltas, next, lost, err := c.objects.Watch(*deltaCursor)
		if err != nil {
			return emit(portal.Frame{Kind: portal.FrameResult, Result: &portal.Result{Error: err.Error()}})
		}
		if lost {
			// The bounded window dropped deltas: tell the client so it
			// re-snapshots instead of silently missing changes.
			if !emit(portal.Frame{Kind: portal.FrameResult, Result: &portal.Result{Lost: true}}) {
				return false
			}
		}
		for _, d := range deltas {
			if !emit(portal.Frame{Kind: portal.FrameDelta, Delta: &d, Cursor: next}) {
				return false
			}
		}
		*deltaCursor = next
	}
	if sub := c.subscription(); sub != nil && obsCursor != nil {
		events, next, lost := sub.ReadAfter(*obsCursor)
		if lost {
			if !emit(portal.Frame{Kind: portal.FrameResult, Result: &portal.Result{Lost: true}}) {
				return false
			}
		}
		for i := range events {
			if !emit(portal.Frame{Kind: portal.FrameEvent, Event: &events[i]}) {
				return false
			}
		}
		*obsCursor = next
	}
	return true
}

// Notify returns the surface's and the observation feed's push signals, so a
// binding wakes its loop when either side changes rather than polling (ADR
// 0019 decision 5). Capture them BEFORE Flush, so a change that lands between
// the read and the select is never missed. A nil channel means that side
// cannot wake a consumer.
func (c *Core) Notify() (surface, observation <-chan struct{}) {
	if n, ok := c.objects.(object.Notifier); ok {
		surface = n.Notify()
	}
	if wk, ok := c.subscription().(portal.Waker); ok {
		observation = wk.Notify()
	}
	return surface, observation
}

// ── credential wire form (shared by HTTP and the stream) ─────────────────

// CredentialJSON is the stream form of a portal credential: the SAME fields
// the Authorization header carries (scheme, principal, key-id, signed-at,
// signature), JSON-encoded, so no new credential type is invented for the p2p
// binding (ADR 0072). A binding writes it in an auth preamble frame.
type CredentialJSON struct {
	Scheme    string `json:"scheme"`
	Token     string `json:"token,omitempty"`
	Principal string `json:"principal,omitempty"`
	KeyID     string `json:"keyID,omitempty"`
	SignedAt  int64  `json:"signedAt,omitempty"`
	Proof     string `json:"proof,omitempty"`
}

// CredentialBytes encodes a credential as its stream wire form.
func CredentialBytes(cred portal.Credential) ([]byte, error) {
	wire := CredentialJSON{Scheme: strings.ToLower(strings.TrimSpace(cred.Scheme))}
	switch wire.Scheme {
	case "":
		// No credential presented: encode an empty object so a reader sees a
		// credential with no scheme, exactly as an absent header does.
	case portal.SchemeBearer:
		wire.Token = cred.Token
	case portal.SchemeEd25519:
		if cred.Principal.IsZero() || cred.KeyID == "" || len(cred.Proof) == 0 {
			return nil, fmt.Errorf("gateway: ed25519 credential is incomplete")
		}
		wire.Principal = cred.Principal.String()
		wire.KeyID = cred.KeyID
		wire.SignedAt = cred.SignedAt
		wire.Proof = base64.RawURLEncoding.EncodeToString(cred.Proof)
	default:
		return nil, fmt.Errorf("gateway: unknown credential scheme %q", cred.Scheme)
	}
	return json.Marshal(wire)
}

// CredentialFromBytes parses a credential's stream wire form. message is the
// canonical message the signature must cover — the stream's equivalent of the
// HTTP binding's method+path+body digest — and now is the verifier's clock,
// checked against the claimed timestamp with the same replay window HTTP
// uses. A blob carrying no scheme yields the zero credential (no credential
// presented), which a real authenticator refuses.
func CredentialFromBytes(blob []byte, message func(signedAt int64) []byte, now time.Time) (portal.Credential, error) {
	var wire CredentialJSON
	if err := json.Unmarshal(blob, &wire); err != nil {
		return portal.Credential{}, fmt.Errorf("%w: credential is not an object: %v", portal.ErrUnauthenticated, err)
	}
	switch strings.ToLower(strings.TrimSpace(wire.Scheme)) {
	case "":
		return portal.Credential{Now: now}, nil
	case portal.SchemeBearer:
		if wire.Token == "" {
			return portal.Credential{}, fmt.Errorf("%w: empty bearer token", portal.ErrUnauthenticated)
		}
		return portal.Credential{Scheme: portal.SchemeBearer, Token: wire.Token, Now: now}, nil
	case portal.SchemeEd25519:
		ref, err := principal.Parse(wire.Principal)
		if err != nil {
			return portal.Credential{}, fmt.Errorf("%w: %w", portal.ErrUnauthenticated, err)
		}
		if wire.KeyID == "" {
			return portal.Credential{}, fmt.Errorf("%w: ed25519 credential has no key id", portal.ErrUnauthenticated)
		}
		signedAt := time.Unix(wire.SignedAt, 0)
		if d := now.Sub(signedAt); d > DefaultSignatureWindow || d < -DefaultSignatureWindow {
			return portal.Credential{}, fmt.Errorf("%w: signed request is outside the %s window", portal.ErrUnauthenticated, DefaultSignatureWindow)
		}
		proof, err := base64.RawURLEncoding.DecodeString(wire.Proof)
		if err != nil {
			return portal.Credential{}, fmt.Errorf("%w: signed request signature: %w", portal.ErrUnauthenticated, err)
		}
		return portal.Credential{
			Scheme:    portal.SchemeEd25519,
			Principal: ref,
			KeyID:     wire.KeyID,
			Message:   message(wire.SignedAt),
			Proof:     proof,
			SignedAt:  wire.SignedAt,
			Now:       now,
		}, nil
	default:
		return portal.Credential{}, fmt.Errorf("%w: unsupported credential scheme %q", portal.ErrUnauthenticated, wire.Scheme)
	}
}

// CanonicalRequest is the exact message a signed HTTP request covers: the
// method, the path, the client's timestamp, and a digest of the body.
func CanonicalRequest(method, path string, unixSeconds int64, body []byte) []byte {
	digest := sha256.Sum256(body)
	return []byte(fmt.Sprintf("%s\n%s\n%d\n%x", method, path, unixSeconds, digest))
}

// CanonicalStreamRequest is the exact message a signed STREAM request covers:
// the verb (the frame's method name), the client's timestamp, and a digest of
// the frame bytes. It is the stream's equivalent of CanonicalRequest — a
// stream has no method or path — so the signature binds the exact frame the
// client sends and a captured signature cannot be replayed with different
// content (ADR 0072).
func CanonicalStreamRequest(verb string, unixSeconds int64, frame []byte) []byte {
	digest := sha256.Sum256(frame)
	return []byte(fmt.Sprintf("%s\n%d\n%x", verb, unixSeconds, digest))
}

// CanonicalStreamAuth is the exact message a signed AUTH preamble covers: the
// verb "attach" and the client's timestamp. It is NOT a digest of the auth
// frame, because the credential rides INSIDE that frame — a signature over the
// bytes that contain it would be circular and could never verify (ADR 0073).
// The shape is still CanonicalStreamRequest's; the payload a stream has to
// bind beyond the credential itself is empty, so the digest is over nothing.
// The protection is the same one an HTTP Authorization header has: replay is
// bounded by the signature window, and a captured preamble is useless past it.
func CanonicalStreamAuth(unixSeconds int64) []byte {
	return CanonicalStreamRequest("attach", unixSeconds, nil)
}

// SignStream signs a stream frame's canonical message with key, so a client
// presents the same Ed25519 proof shape the HTTP signer presents.
func SignStream(ref principal.Ref, keyID string, key ed25519.PrivateKey, verb string, unixSeconds int64, frame []byte) portal.Credential {
	message := CanonicalStreamRequest(verb, unixSeconds, frame)
	return portal.Credential{
		Scheme:    portal.SchemeEd25519,
		Principal: ref,
		KeyID:     keyID,
		SignedAt:  unixSeconds,
		Message:   message,
		Proof:     ed25519.Sign(key, message),
	}
}
