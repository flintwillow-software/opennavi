package llm

import (
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// Provider timeouts (NAVI-728).
//
// The provider HTTP clients used to be bare &http.Client{} with no timeout at
// all: a half-dead TCP connection (the peer stops ACKing, no RST) held the
// worker slot until the OS TCP timeout. On 2026-12-22 two such sockets — one
// to OpenRouter, one to Forgejo from a tool call — wedged Bastilli's whole
// queue for ~15 minutes: both worker slots were occupied and 10 claimable
// pending thoughts sat untouched.
//
// The bounds are deliberately generous: a reasoning model can think for a
// long time before its first token, and a streamed response can pause
// between chunks. They exist to turn "hangs forever" into "fails, is named in
// the journal, and the slot is released" — not to cut a slow-but-working
// model off.
const (
	// DefaultResponseHeaderTimeout bounds the wait for a provider response's
	// headers — for a streamed request, the first byte of the stream. A
	// stalled connection fails here, before any stream event is produced, so
	// it is retryable and falls through the fallback chain.
	DefaultResponseHeaderTimeout = 120 * time.Second
	// DefaultStreamIdleTimeout bounds the gap between two chunks of a
	// response body once it has started streaming. A stalled stream is
	// reported as a stream error rather than read as a clean end.
	DefaultStreamIdleTimeout = 180 * time.Second
	// DefaultDialTimeout bounds connection establishment.
	DefaultDialTimeout = 15 * time.Second
	// DefaultTLSHandshakeTimeout bounds the TLS handshake.
	DefaultTLSHandshakeTimeout = 10 * time.Second
)

// ResponseHeaderTimeout and StreamIdleTimeout are the effective values the
// adapters use. They are variables so tests can shrink them and a host can
// tune them through NAVI_LLM_HEADER_TIMEOUT / NAVI_LLM_STREAM_IDLE_TIMEOUT.
var (
	ResponseHeaderTimeout = envDuration("NAVI_LLM_HEADER_TIMEOUT", DefaultResponseHeaderTimeout)
	StreamIdleTimeout     = envDuration("NAVI_LLM_STREAM_IDLE_TIMEOUT", DefaultStreamIdleTimeout)
)

// envDuration reads a Go duration from the environment, falling back to def
// when unset or unparsable.
func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

// NewHTTPClient builds the HTTP client the provider adapters share: a clone
// of the default transport with dial, TLS handshake and response-header
// timeouts (the header timeout is what bounds a stalled connection before any
// stream event exists, so the fallback chain can take over). There is
// deliberately no whole-request Client.Timeout: a long completion is not a
// stall, and the stream body is bounded separately by StreamIdleTimeout.
func NewHTTPClient() *http.Client {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		tr = &http.Transport{}
	}
	clone := tr.Clone()
	clone.DialContext = (&net.Dialer{Timeout: DefaultDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	clone.TLSHandshakeTimeout = DefaultTLSHandshakeTimeout
	clone.ResponseHeaderTimeout = ResponseHeaderTimeout
	return &http.Client{Transport: clone}
}

// idleTimeoutError is returned by an idleTimeoutReader whose watchdog fired:
// the response body was silent for the whole timeout and the reader closed it
// to unblock the pending read. It implements net.Error with Timeout() true so
// the retry classifier recognises it as a network timeout.
type idleTimeoutError struct {
	timeout time.Duration
}

func (e *idleTimeoutError) Error() string {
	return "stream idle timeout: no bytes for " + e.timeout.String()
}
func (e *idleTimeoutError) Timeout() bool   { return true }
func (e *idleTimeoutError) Temporary() bool { return true }

// idleTimeoutReader wraps a response body and enforces a maximum gap between
// reads: if the body is silent for timeout, the underlying body is closed,
// which unblocks the pending Read with an error — reported as
// idleTimeoutError by Read — so a stalled stream cannot hold a worker slot
// forever. A non-positive timeout disables the watchdog (read-through).
type idleTimeoutReader struct {
	body    io.ReadCloser
	timeout time.Duration
	timer   *time.Timer

	mu      sync.Mutex
	tripped bool
	stopped bool
}

// newIdleTimeoutReader wraps body; timeout <= 0 returns body unchanged.
func newIdleTimeoutReader(body io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if timeout <= 0 {
		return body
	}
	r := &idleTimeoutReader{body: body, timeout: timeout}
	r.timer = time.AfterFunc(timeout, r.expire)
	return r
}

// expire is the watchdog: it closes the body so the blocked Read returns.
func (r *idleTimeoutReader) expire() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped || r.tripped {
		return
	}
	r.tripped = true
	_ = r.body.Close()
}

// Read reads from the body, resetting the watchdog whenever bytes arrive.
func (r *idleTimeoutReader) Read(p []byte) (int, error) {
	n, err := r.body.Read(p)

	r.mu.Lock()
	tripped := r.tripped
	switch {
	case tripped:
		r.stopped = true
	case err != nil:
		// EOF or a transport error ends the read loop; stop the watchdog.
		r.stopped = true
		r.timer.Stop()
	case n > 0:
		r.timer.Reset(r.timeout)
	}
	r.mu.Unlock()

	if tripped {
		return n, &idleTimeoutError{timeout: r.timeout}
	}
	return n, err
}

// Close closes the body and stops the watchdog.
func (r *idleTimeoutReader) Close() error {
	r.mu.Lock()
	r.stopped = true
	if r.timer != nil {
		r.timer.Stop()
	}
	r.mu.Unlock()
	return r.body.Close()
}
