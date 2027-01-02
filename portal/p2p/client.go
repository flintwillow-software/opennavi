package p2p

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/framing"
	"github.com/flintwillow-software/opennavi/portal/gateway"
)

// This file is the CLIENT half of the libp2p portal binding (ADR 0072): it
// dials a navi's /navi/portal/1 stream, presents the SAME credential the HTTP
// client presents, and speaks the SAME frame dialect — so a hub can drive a
// navi it learned about from a relay assertion (which carries
// multiaddresses, not a gateway URL) exactly as it drives a hand-listed navi
// over HTTP (NAVI-753).
//
// It is the TRANSPORT half only. Every WIRE decision is the shared one: the
// version preamble and its refusal (gateway.VersionFrame /
// gateway.CheckVersionFrame), the credential's stream form
// (gateway.CredentialBytes) and its canonical signed message
// (gateway.CanonicalStreamAuth, via gateway.SignStream), and the frame codec
// (gateway.EncodeFrame / gateway.DecodeFrame) are the very functions the HTTP
// binding and the serving adapter use, so the two bindings cannot drift into
// two dialects. What is local to this client is only its own bookkeeping: the
// descriptor cache, the delta window, the observation mailbox, and the
// pending-call map that matches a Result to its Call by Re — the one thing a
// stream needs that a POST transaction does not (ADR 0072 decision 5).
//
// The client does NOT reconnect on its own. The HTTP client reconnects and
// resumes from a cursor because an SSE connection drops routinely; a p2p
// stream's lifecycle is the dialer's, and the hub re-dials on every refresh,
// so a dropped stream is reported (streamErr, surfaced by Watch) rather than
// silently re-opened under the caller. Opening again is a new OpenStream on a
// NEW stream, which is also what re-snapshots the surface.

// DefaultCallTimeout bounds ONE call end to end: how long a caller waits for
// the result frame that answers its call. It mirrors the HTTP binding's
// http.Client timeout (10s), so the two transports fail a slow navi on the
// same order; the adapter's idle deadline (DefaultIdleTimeout) is the
// separate backstop that bounds the STREAM rather than one call.
const DefaultCallTimeout = 10 * time.Second

// CredentialFunc presents the credential for one stream attachment. It is the
// stream-shaped counterpart of portal.CredentialSource: a stream has no method
// or path, so a signed credential covers the attachment's own canonical
// message (gateway.CanonicalStreamAuth) rather than an HTTP request. A hub
// builds one from its credential REFERENCE, so the identity it presents over
// p2p is the SAME principal it presents over HTTP — one identity, two
// transports (ADR 0072 decision 6). A nil CredentialFunc presents nothing,
// which a fail-closed navi refuses.
type CredentialFunc func(now time.Time) (portal.Credential, error)

// Client is a remote portal reached over libp2p. It implements
// object.Surface and portal.Stream, so the model above it is the same one an
// HTTP client drives — a peer's transport is a choice, never a second
// contract.
type Client struct {
	host        host.Host
	target      peer.AddrInfo
	creds       CredentialFunc
	idle        time.Duration
	maxFrame    int
	callTimeout time.Duration
	now         func() time.Time

	mu          sync.Mutex
	stream      network.Stream
	types       []object.Type
	streamErr   error
	opened      bool
	closed      bool
	deltaCursor int
	obsCursor   int

	// wmu serializes frame writes (concurrent calls write onto one stream);
	// the reader is a single goroutine, so reads need no lock.
	wmu sync.Mutex
	// pmu guards the pending-call map a result is matched through.
	pmu     sync.Mutex
	nextReq int
	pending map[string]chan portal.Frame

	done     chan struct{}
	doneOnce sync.Once

	deltas *object.DeltaWindow
	feed   *portal.Mailbox
}

// NewClient builds a p2p portal client that dials target over h, presenting
// the credential creds produces. It performs no I/O: the stream is opened
// with OpenStream. h is the caller's OWN host — for the hub that is the one
// host its discovery speaks on, so the hub presents one PeerID on every
// transport (ADR 0042 decision 10).
func NewClient(h host.Host, target peer.AddrInfo, creds CredentialFunc) (*Client, error) {
	if h == nil {
		return nil, fmt.Errorf("portal/p2p: a libp2p host is required")
	}
	if target.ID == "" {
		return nil, fmt.Errorf("portal/p2p: a target PeerID is required")
	}
	return &Client{
		host:        h,
		target:      target,
		creds:       creds,
		idle:        DefaultIdleTimeout,
		maxFrame:    DefaultMaxFrame,
		callTimeout: DefaultCallTimeout,
		now:         time.Now,
		pending:     map[string]chan portal.Frame{},
		done:        make(chan struct{}),
		deltas:      object.NewDeltaWindow(gateway.DefaultSubscriptionCap),
		feed:        portal.NewMailbox(gateway.DefaultSubscriptionCap),
	}, nil
}

var (
	_ object.Surface = (*Client)(nil)
	_ portal.Stream  = (*Client)(nil)
)

// OpenStream dials the target, reads the version preamble (refusing a stream
// in a dialect this client does not speak), presents the credential in an
// auth preamble frame, reads the opening snapshot, and then keeps folding the
// live frames in the background. It returns once the snapshot is complete, so
// a caller knows the descriptors and the first pages have arrived; a connect,
// protocol, version, or credential failure is returned rather than retried.
func (c *Client) OpenStream(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return fmt.Errorf("portal/p2p: client is closed")
	}
	if c.opened {
		c.mu.Unlock()
		return nil // already open
	}
	c.mu.Unlock()

	if err := c.host.Connect(ctx, c.target); err != nil {
		return fmt.Errorf("portal/p2p: dial %s: %w", c.target.ID, err)
	}
	s, err := c.host.NewStream(ctx, c.target.ID, ProtocolPortal)
	if err != nil {
		return fmt.Errorf("portal/p2p: open stream: %w", err)
	}
	ws := &idleStream{Stream: s, idle: c.idle}

	// 1. The version preamble, written by the navi first. A stream carrying a
	// dialect we do not speak is refused here, before anything else is read —
	// the stream's stand-in for the X-Navi-Stream-Version header.
	vf, err := readPortalFrame(ws, c.maxFrame)
	if err != nil {
		_ = s.Close()
		return fmt.Errorf("portal/p2p: read version preamble: %w", err)
	}
	if err := gateway.CheckVersionFrame(vf); err != nil {
		_ = s.Close()
		return err
	}

	// 2. The auth preamble: the SAME credential fields the Authorization
	// header carries, so no new credential type is invented for the stream.
	blob, err := c.credentialBytes()
	if err != nil {
		_ = s.Close()
		return err
	}
	if err := writeFrame(ws, c.maxFrame, portal.Frame{Kind: portal.FrameAuth, Auth: blob}); err != nil {
		_ = s.Close()
		return fmt.Errorf("portal/p2p: send credential: %w", err)
	}

	// 3. The opening snapshot. A refusal (an unauthenticated or unauthorized
	// attachment, a relay the navi has not allowed) arrives as an error result
	// frame before the stream ends, so the caller sees WHY.
	for {
		f, err := readPortalFrame(ws, c.maxFrame)
		if err != nil {
			_ = s.Close()
			return fmt.Errorf("portal/p2p: read snapshot: %w", err)
		}
		if f.Result != nil && f.Result.Error != "" {
			_ = s.Close()
			return fmt.Errorf("portal/p2p: refused: %s", f.Result.Error)
		}
		if err := c.apply(f); err != nil {
			_ = s.Close()
			return err
		}
		if f.Result != nil && f.Result.SnapshotDone {
			break
		}
	}

	c.mu.Lock()
	c.stream = s
	c.opened = true
	c.mu.Unlock()
	go c.read(s)
	return nil
}

// credentialBytes encodes the credential for the attachment's auth preamble.
// The canonical message a signed credential covers is the attachment's own
// (verb "attach" and the timestamp), which is what the signer was built with —
// this client never signs anything itself, so the signing rule lives in one
// place (gateway.SignStream).
func (c *Client) credentialBytes() ([]byte, error) {
	if c.creds == nil {
		return gateway.CredentialBytes(portal.Credential{})
	}
	cred, err := c.creds(c.now())
	if err != nil {
		return nil, fmt.Errorf("portal/p2p: credential: %w", err)
	}
	return gateway.CredentialBytes(cred)
}

// read folds the live stream into the client's caches until it ends. A read
// or decode failure is recorded and wakes every waiting call, so a broken
// stream is reported rather than mistaken for "nothing changed" (ADR 0019
// decision 8).
func (c *Client) read(s network.Stream) {
	defer s.Close()
	for {
		body, err := framing.Read(s, c.maxFrame)
		if err != nil {
			c.setErr(fmt.Errorf("portal/p2p: stream ended: %w", err))
			c.signalDone()
			return
		}
		if body == nil {
			continue
		}
		f, err := gateway.DecodeFrame(body)
		if err != nil {
			c.setErr(err)
			c.signalDone()
			return
		}
		if err := c.apply(f); err != nil {
			c.setErr(err)
			c.signalDone()
			return
		}
	}
}

// apply folds one downstream frame into the caches. A result carrying a Re is
// the answer to a call and is handed to that call's waiter; everything else
// is the same opening-snapshot / delta / event discipline the HTTP client
// applies, so a caller above this file cannot tell the transports apart.
func (c *Client) apply(f portal.Frame) error {
	switch f.Kind {
	case portal.FrameResult:
		if f.Result == nil {
			return nil
		}
		if f.Result.Re != "" {
			c.deliver(f)
			return nil
		}
		if f.Result.Error != "" {
			return fmt.Errorf("portal/p2p: stream error: %s", f.Result.Error)
		}
		if f.Result.Lost {
			// A bounded window dropped changes. Tell the consumer with the
			// same "stream_lost" vocabulary the polled binding used — silence
			// would make a gap look like "nothing changed".
			c.feed.Push(portal.Event{
				Category: portal.CategoryQueue,
				Kind:     "stream_lost",
				Detail:   "portal stream dropped changes (resync)",
				At:       c.now().UTC(),
			})
			return nil
		}
		if f.Result.Types != nil {
			c.setTypes(f.Result.Types)
		}
	case portal.FrameDelta:
		if f.Delta != nil {
			c.deltas.Push(*f.Delta)
			c.mu.Lock()
			if f.Cursor > c.deltaCursor {
				c.deltaCursor = f.Cursor
			}
			c.mu.Unlock()
		}
	case portal.FrameEvent:
		if f.Event != nil {
			c.feed.Push(*f.Event)
			c.mu.Lock()
			if f.Event.Seq >= c.obsCursor {
				c.obsCursor = f.Event.Seq + 1
			}
			c.mu.Unlock()
		}
	}
	return nil
}

// deliver hands a result frame to the call waiting for its Re. A result with
// no waiter is dropped: the call was abandoned (its context ended) and
// reviving it would be a surprise.
func (c *Client) deliver(f portal.Frame) {
	c.pmu.Lock()
	ch := c.pending[f.Result.Re]
	c.pmu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- f:
	default:
	}
}

// call sends one call frame and waits for the result frame that echoes its
// Req. It is the stream's replacement for the HTTP POST transaction: on one
// stream, calls and pushes interleave, so the correlation is what makes a
// result attributable to its call (ADR 0072 decision 5).
//
// A call is bounded by callTimeout rather than by a caller-supplied context,
// because object.Surface takes none — the HTTP binding bounds the same way,
// with its http.Client timeout. The stream's own idle deadline is the backstop
// for a navi that answers nothing at all.
func (c *Client) call(call portal.Call) (portal.Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.callTimeout)
	defer cancel()
	return c.callContext(ctx, call)
}

// callContext is call with an explicit context, for a caller that has one.
func (c *Client) callContext(ctx context.Context, call portal.Call) (portal.Result, error) {
	c.mu.Lock()
	s, opened, closed, serr := c.stream, c.opened, c.closed, c.streamErr
	c.mu.Unlock()
	if closed {
		return portal.Result{}, fmt.Errorf("portal/p2p: client is closed")
	}
	if !opened || s == nil {
		return portal.Result{}, fmt.Errorf("portal/p2p: stream is not open")
	}
	if serr != nil {
		return portal.Result{}, serr
	}

	c.pmu.Lock()
	c.nextReq++
	req := strconv.Itoa(c.nextReq)
	ch := make(chan portal.Frame, 1)
	c.pending[req] = ch
	c.pmu.Unlock()
	defer func() {
		c.pmu.Lock()
		delete(c.pending, req)
		c.pmu.Unlock()
	}()

	call.Req = req
	blob, err := gateway.EncodeFrame(portal.Frame{Kind: portal.FrameCall, Call: &call})
	if err != nil {
		return portal.Result{}, fmt.Errorf("portal/p2p: encode call: %w", err)
	}
	c.wmu.Lock()
	err = framing.Write(s, blob)
	c.wmu.Unlock()
	if err != nil {
		return portal.Result{}, fmt.Errorf("portal/p2p: %s: %w", call.Method, err)
	}

	select {
	case <-ctx.Done():
		return portal.Result{}, fmt.Errorf("portal/p2p: %s: %w", call.Method, ctx.Err())
	case <-c.done:
		return portal.Result{}, fmt.Errorf("portal/p2p: %s: stream closed", call.Method)
	case f := <-ch:
		if f.Result == nil {
			return portal.Result{}, fmt.Errorf("portal/p2p: %s: response is not a result frame", call.Method)
		}
		if f.Result.Error != "" {
			return *f.Result, fmt.Errorf("portal/p2p: %s: %s", call.Method, f.Result.Error)
		}
		return *f.Result, nil
	}
}

// Close ends the stream and releases the feed. Safe more than once.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	s := c.stream
	c.stream = nil
	c.mu.Unlock()
	c.signalDone()
	if s != nil {
		_ = s.Close()
	}
	c.feed.Close()
	return nil
}

// Feed implements portal.Stream: the observation events the stream delivers.
func (c *Client) Feed() portal.Subscription { return c.feed }

// Objects implements portal.Stream: the client itself is the Surface.
func (c *Client) Objects() object.Surface { return c }

// Enqueue implements portal.Stream: creation is a call on the stream.
func (c *Client) Enqueue(prompt string, prio int, deferUntil time.Time) error {
	call := portal.Call{Method: portal.MethodEnqueue, Prompt: prompt, Priority: prio}
	if !deferUntil.IsZero() {
		u := deferUntil.UTC()
		call.DeferUntil = &u
	}
	_, err := c.call(call)
	return err
}

// ── object.Surface ──────────────────────────────────────────────────────

// Types returns the cached descriptors, filled by the opening snapshot. A
// stream that failed before any descriptor arrived reports the failure rather
// than an empty type set.
func (c *Client) Types() ([]object.Type, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]object.Type(nil), c.types...)
	if c.streamErr != nil {
		return out, c.streamErr
	}
	if c.types == nil {
		return nil, fmt.Errorf("portal/p2p: descriptors not loaded (stream not open)")
	}
	return out, nil
}

// List returns a bounded page of one type's objects.
func (c *Client) List(typeName string, q object.Query) ([]object.Object, string, error) {
	res, err := c.call(portal.Call{Method: portal.MethodList, Type: typeName, Query: q})
	if err != nil {
		return nil, "", err
	}
	return res.Objects, res.Next, nil
}

// Get returns one object of one type.
func (c *Client) Get(typeName, id string) (object.Object, error) {
	res, err := c.call(portal.Call{Method: portal.MethodGet, Type: typeName, ID: id})
	if err != nil {
		return object.Object{}, err
	}
	if res.Object == nil {
		return object.Object{}, fmt.Errorf("portal/p2p: get returned no object")
	}
	return *res.Object, nil
}

// Detail returns a bounded page of a named detail collection.
func (c *Client) Detail(typeName, id, detail string, q object.Query) ([]object.Object, string, error) {
	res, err := c.call(portal.Call{Method: portal.MethodDetail, Type: typeName, ID: id, Detail: detail, Query: q})
	if err != nil {
		return nil, "", err
	}
	return res.Objects, res.Next, nil
}

// Act performs a declared action on one object.
func (c *Client) Act(typeName, id, action string, args map[string]any) error {
	_, err := c.call(portal.Call{Method: portal.MethodAct, Type: typeName, ID: id, Action: action, Args: args})
	return err
}

// StreamErr reports why the live stream stopped, or nil when it is still
// flowing — the p2p counterpart of gateway.Client.StreamErr (ADR 0077).
func (c *Client) StreamErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return fmt.Errorf("portal/p2p: client is closed")
	}
	if c.streamErr != nil {
		return c.streamErr
	}
	if !c.opened {
		return fmt.Errorf("portal/p2p: stream is not open")
	}
	return nil
}

// Watch returns the deltas after a cursor from the local bounded window fed by
// the stream. It fails when the stream has failed or was never opened, so a
// caller is never told "no changes" by a broken stream.
func (c *Client) Watch(after int) ([]object.Delta, int, bool, error) {
	deltas, next, lost := c.deltas.ReadAfter(after)
	c.mu.Lock()
	err := c.streamErr
	closed := c.closed
	open := c.opened
	c.mu.Unlock()
	if err != nil {
		return deltas, next, lost, err
	}
	if closed {
		return deltas, next, lost, fmt.Errorf("portal/p2p: client is closed")
	}
	if !open {
		return deltas, next, lost, fmt.Errorf("portal/p2p: stream is not open")
	}
	return deltas, next, lost, nil
}

// ── internals ───────────────────────────────────────────────────────────

func (c *Client) setTypes(types []object.Type) {
	c.mu.Lock()
	c.types = append([]object.Type(nil), types...)
	c.mu.Unlock()
}

func (c *Client) setErr(err error) {
	c.mu.Lock()
	if c.streamErr == nil {
		c.streamErr = err
	}
	c.mu.Unlock()
}

// signalDone wakes every call waiting on the stream, once.
func (c *Client) signalDone() { c.doneOnce.Do(func() { close(c.done) }) }

// readPortalFrame reads one framed portal frame. A zero-length body yields
// the zero frame, which no decoder produces and no caller acts on.
func readPortalFrame(r io.Reader, max int) (portal.Frame, error) {
	body, err := framing.Read(r, max)
	if err != nil {
		return portal.Frame{}, err
	}
	if body == nil {
		return portal.Frame{}, nil
	}
	return gateway.DecodeFrame(body)
}
