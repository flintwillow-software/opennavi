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
	// DefaultCompleteHeaderTimeout bounds the wait for a NON-streaming
	// completion's response headers. A non-streamed response's headers can
	// arrive only after the model has generated the whole answer (Ollama's
	// /api/chat stream:false does exactly that), so the streaming first-byte
	// bound would be a whole-request deadline. Ten minutes still turns a
	// dead socket into a failure, without cutting a slow generation off.
	DefaultCompleteHeaderTimeout = 10 * time.Minute
)

// ResponseHeaderTimeout, StreamIdleTimeout and CompleteHeaderTimeout are the
// effective values the adapters use. They are variables so tests can shrink
// them and a host can tune them through NAVI_LLM_HEADER_TIMEOUT /
// NAVI_LLM_STREAM_IDLE_TIMEOUT / NAVI_LLM_COMPLETE_HEADER_TIMEOUT.
var (
	ResponseHeaderTimeout = envDuration("NAVI_LLM_HEADER_TIMEOUT", DefaultResponseHeaderTimeout)
	StreamIdleTimeout     = envDuration("NAVI_LLM_STREAM_IDLE_TIMEOUT", DefaultStreamIdleTimeout)
	CompleteHeaderTimeout = envDuration("NAVI_LLM_COMPLETE_HEADER_TIMEOUT", DefaultCompleteHeaderTimeout)
)

// envDuration reads a Go duration from the environment, falling back to def
// when unset or unparsable. "0" is honoured and means "no bound" for the
// timeout it configures.
func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return def
	}
	return d
}

// newHTTPClient builds a client with the given response-header bound
// (0 = unbounded): a clone of the default transport with dial and TLS
// handshake timeouts. There is deliberately no whole-request Client.Timeout:
// a long completion is not a stall, and response bodies are bounded
// separately by StreamIdleTimeout.
func newHTTPClient(headerTimeout time.Duration) *http.Client {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		tr = &http.Transport{}
	}
	clone := tr.Clone()
	clone.DialContext = (&net.Dialer{Timeout: DefaultDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	clone.TLSHandshakeTimeout = DefaultTLSHandshakeTimeout
	clone.ResponseHeaderTimeout = headerTimeout
	return &http.Client{Transport: clone}
}

// NewHTTPClient builds the client the provider adapters use for streaming
// requests: the header timeout bounds a stalled connection before any stream
// event exists, so the fallback chain can take over.
func NewHTTPClient() *http.Client { return newHTTPClient(ResponseHeaderTimeout) }

// NewCompleteHTTPClient builds the client for non-streaming completions: the
// header bound is the larger CompleteHeaderTimeout because the headers of a
// non-streamed response can arrive only after the generation has finished.
func NewCompleteHTTPClient() *http.Client { return newHTTPClient(CompleteHeaderTimeout) }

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

	mu       sync.Mutex
	lastRead time.Time
	tripped  bool
	stopped  bool
}

// newIdleTimeoutReader wraps body; timeout <= 0 returns body unchanged.
func newIdleTimeoutReader(body io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if timeout <= 0 {
		return body
	}
	r := &idleTimeoutReader{body: body, timeout: timeout, lastRead: time.Now()}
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
	// A timer that has already fired cannot be cancelled by Reset: this
	// callback may be queued on r.mu while a Read just returned bytes and
	// reset the watchdog. Re-check the last activity before closing a live
	// body — only a body that has really been silent for the whole timeout
	// is a stall.
	if idle := time.Since(r.lastRead); idle < r.timeout {
		r.timer.Reset(r.timeout - idle)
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
		r.lastRead = time.Now()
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
