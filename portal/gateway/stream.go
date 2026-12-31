package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/flintwillow-software/opennavi/portal"
)

// This file is the HTTP binding of the unified portal stream (ADR 0019
// decision 4): GET /portal/stream is the SSE downstream (the bounded opening
// snapshot, observation events, object deltas), and POST /portal/stream is
// the upstream Surface call channel. The object routes and /portal/control
// remain for non-portal clients (curl, navi enqueue); the portal path is this
// stream.
//
// The FRAMING is not here: dispatch, the opening snapshot, the push discipline
// and the credential wire form live in the transport-neutral Core (core.go),
// which the libp2p binding (portal/p2p) shares (ADR 0072). This file is the
// SSE/POST transport around that core.
//
// The stream pushes: the loop is woken by the surface's delta window and the
// observation mailbox, so an idle host still wakes a connected portal the
// moment a thought is enqueued externally (ADR 0019 decision 5).
//
// A timer wakes the loop for one reason only - to write an SSE comment as a
// keepalive (see writeKeepAlive below). An idle stream otherwise sends
// nothing at all, and an intermediary that drops a connection silent for
// ~60s would break the attachment; the comment carries no frame, so a client
// that ignores it loses nothing, and the change stream itself stays
// push-driven.

// streamVersionHeader carries the frame dialect out of band, so a client can
// refuse a stream it does not understand (ADR 0019 decision 9). It is the
// HTTP binding's carriage; a header-less binding writes a FrameVersion
// preamble frame instead.
const streamVersionHeader = "X-Navi-Stream-Version"

// streamKeepAliveInterval is how often an idle stream emits an SSE comment.
// An intermediary commonly closes a connection that has been silent for 60s
// (nginx proxy_read_timeout, an AWS ALB idle timeout), and the stream is
// silent exactly when nothing is happening - the case it must survive. 15s is
// comfortably under every default seen in practice and costs one short line
// on the wire.
//
// It is a variable so a test can shorten it rather than sleep through the
// real interval.
var streamKeepAliveInterval = 15 * time.Second

// keepAliveLine is the SSE comment written as a keepalive. A comment (a line
// beginning with a colon) is ignored by every SSE parser, so it is invisible
// to a conforming client: it exists only to put bytes on the wire.
const keepAliveLine = ": keepalive\n\n"

// serveStream answers GET /portal/stream with an SSE stream. It authorizes
// the attachment first (fail closed), then writes the opening snapshot unless
// the client is resuming from a cursor, then pushes events and deltas.
func (g *Gateway) serveStream(w http.ResponseWriter, r *http.Request) {
	if !methodIs(w, r, http.MethodGet) {
		return
	}
	if g.core == nil || (!g.core.HasObjects() && !g.core.HasFeed()) {
		http.Error(w, "gateway: not started", http.StatusServiceUnavailable)
		return
	}
	actor, aerr := g.authenticate(r)
	if aerr != nil {
		g.refusal(w, aerr)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "gateway: streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set(streamVersionHeader, strconv.Itoa(portal.StreamVersion))
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	from := queryInt(r, "from")
	obsCursor := queryInt(r, "events")
	deltaCursor := from

	// A fresh connection opens with the bounded snapshot; a resumed one
	// (from > 0) picks up where it left off (ADR 0019 decision 6). The delta
	// cursor is captured BEFORE the snapshot pages are read, so a change
	// during the snapshot is replayed as a delta afterwards rather than lost.
	if from == 0 && g.core.HasObjects() {
		if _, next, _, err := g.core.SurfaceFor(actor).Watch(0); err == nil {
			deltaCursor = next
		}
		for _, f := range g.core.Snapshot(actor) {
			if !writeSSE(w, flusher, f) {
				return
			}
		}
	}

	ctx := r.Context()
	ticker := time.NewTicker(streamKeepAliveInterval)
	defer ticker.Stop()
	for {
		// Capture the wake channels BEFORE reading, so a change that lands
		// between the read and the select closes the captured channel and is
		// never missed.
		surfaceCh, obsCh := g.core.Notify()
		if !g.core.Flush(&deltaCursor, &obsCursor, func(f portal.Frame) bool {
			return writeSSE(w, flusher, f)
		}) {
			return
		}
		flusher.Flush()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Nothing new to send: put a comment on the wire so an
			// intermediary's idle timeout does not close the connection.
			if !writeKeepAlive(w, flusher) {
				return
			}
		case <-surfaceCh:
		case <-obsCh:
		}
	}
}

// writeKeepAlive writes the SSE comment that keeps an idle stream open. It
// carries no frame, so it never advances a cursor and never reaches a client
// that parses SSE properly. It returns false when the client is gone.
func writeKeepAlive(w http.ResponseWriter, flusher http.Flusher) bool {
	if _, err := io.WriteString(w, keepAliveLine); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

// writeSSE writes one frame as an SSE data event.
func writeSSE(w http.ResponseWriter, flusher http.Flusher, f portal.Frame) bool {
	blob, err := json.Marshal(f)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", blob); err != nil {
		return false
	}
	flusher.Flush()
	return true
}

// ── upstream: POST /portal/stream ───────────────────────────────────────

// serveStreamCall answers POST /portal/stream with a call frame and returns
// the matching result frame. The HTTP status mirrors the result's error class
// (403 refusal, 404 missing, ...), so a client keeps its typed errors.
func (g *Gateway) serveStreamCall(w http.ResponseWriter, r *http.Request) {
	if !methodIs(w, r, http.MethodPost) {
		return
	}
	if g.core == nil || !g.core.HasObjects() {
		http.Error(w, "gateway: no object surface bound", http.StatusServiceUnavailable)
		return
	}
	actor, aerr := g.authenticate(r)
	if aerr != nil {
		g.refusal(w, aerr)
		return
	}
	blob, rerr := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if rerr != nil {
		http.Error(w, "gateway: read body: "+rerr.Error(), http.StatusBadRequest)
		return
	}
	var f portal.Frame
	if err := json.Unmarshal(blob, &f); err != nil || f.Kind != portal.FrameCall || f.Call == nil {
		http.Error(w, "gateway: body is not a call frame", http.StatusBadRequest)
		return
	}
	res, status := g.core.DispatchStatus(actor, f.Call)
	writeResultFrame(w, res, status)
}

// writeResultFrame writes a result frame with the given status.
func writeResultFrame(w http.ResponseWriter, res portal.Result, status int) {
	blob, err := json.Marshal(portal.Frame{Kind: portal.FrameResult, Result: &res})
	if err != nil {
		http.Error(w, "gateway: encode: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(blob)
}

// queryInt reads a non-negative integer query parameter (0 when absent or
// malformed).
func queryInt(r *http.Request, name string) int {
	v := r.URL.Query().Get(name)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
