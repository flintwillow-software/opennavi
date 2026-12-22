package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ── NAVI-728: provider requests are bounded, not unbounded hangs ────────────
//
// The provider clients used to be bare &http.Client{}: a half-dead TCP socket
// held the worker slot until the OS timed out. On 2026-12-22 two stalled
// sockets wedged Bastilli's queue. These tests pin the two bounds: the
// response-header timeout (fails before any stream event, so the fallback
// chain takes over) and the stream idle timeout (a stalled stream is
// reported as a stream error, not a clean truncated end).

// timeoutStubProvider is a minimal Provider for the fallback test.
type timeoutStubProvider struct {
	name    string
	streams []StreamEvent
	called  int
}

func (s *timeoutStubProvider) Stream(context.Context, []Message, []Tool, Config) (<-chan StreamEvent, error) {
	s.called++
	ch := make(chan StreamEvent, len(s.streams)+1)
	for _, ev := range s.streams {
		ch <- ev
	}
	close(ch)
	return ch, nil
}
func (s *timeoutStubProvider) Complete(context.Context, []Message, []Tool, Config) (*Response, error) {
	return &Response{}, nil
}
func (s *timeoutStubProvider) Ping(context.Context) error  { return nil }
func (s *timeoutStubProvider) Name() string                { return s.name }
func (s *timeoutStubProvider) TokenCount([]Message) int    { return 0 }
func (s *timeoutStubProvider) MaxContextWindow(Config) int { return 0 }

// TestOpenRouterProviderInstallsBothBoundedClients: the constructor the
// provider registry uses (nil client) must install BOTH the streaming client
// and the non-streaming Complete client — otherwise Complete is left on the
// streaming first-byte bound.
func TestOpenRouterProviderInstallsBothBoundedClients(t *testing.T) {
	p := NewOpenRouterProviderWithClient("http://example.invalid", "k", nil)
	if p.client == nil || p.completeClient == nil {
		t.Fatalf("default clients not installed: stream=%v complete=%v", p.client, p.completeClient)
	}
	if p.nonStreamClient() != p.completeClient {
		t.Error("Complete must use the non-streaming client")
	}
	if q := NewOpenRouterProviderWithClient("http://example.invalid", "k", &http.Client{}); q.completeClient != nil {
		t.Error("an injected client must be used as-is for both paths")
	}
	p2 := NewOllamaProviderAt("http://example.invalid")
	if p2.client == nil || p2.completeClient == nil {
		t.Fatal("ollama provider does not install both bounded clients")
	}
}

// TestOpenRouterResponseHeaderTimeoutFailsFast: a server that accepts the
// connection and never sends headers fails at the response-header timeout
// rather than holding the worker slot forever.
func TestOpenRouterResponseHeaderTimeoutFailsFast(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // never writes headers
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	old := ResponseHeaderTimeout
	ResponseHeaderTimeout = 120 * time.Millisecond
	defer func() { ResponseHeaderTimeout = old }()

	p := &OpenRouterProvider{BaseURL: srv.URL, APIKey: "k", client: NewHTTPClient()}
	start := time.Now()
	_, err := p.Stream(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, nil,
		Config{Model: "m", APIKey: "k"})
	if err == nil {
		t.Fatal("a never-answered request must fail at the header timeout, got no error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("header timeout took %s, want a fast failure at ~120ms", elapsed)
	}
	if !IsNetworkTimeout(err) {
		t.Fatalf("error is not classified as a network timeout (so the fallback would not retry/switch): %v", err)
	}
}

// TestFallbackAfterStalledPrimary: a primary whose request stalls past the
// header timeout falls through to the fallback provider instead of holding
// the run.
func TestFallbackAfterStalledPrimary(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	old := ResponseHeaderTimeout
	ResponseHeaderTimeout = 100 * time.Millisecond
	defer func() { ResponseHeaderTimeout = old }()

	primary := &OpenRouterProvider{BaseURL: srv.URL, APIKey: "k", client: NewHTTPClient()}
	fallback := &timeoutStubProvider{name: "fallback", streams: []StreamEvent{{Type: StreamEventStop}}}
	chain, err := NewProviderFallback(primary, fallback, &RetryConfig{MaxRetries: 0})
	if err != nil {
		t.Fatal(err)
	}

	ch, err := chain.Stream(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, nil,
		Config{Model: "m", APIKey: "k"})
	if err != nil {
		t.Fatalf("the stalled primary should fall through to the fallback: %v", err)
	}
	var sawStop bool
	for ev := range ch {
		if ev.Type == StreamEventStop {
			sawStop = true
		}
	}
	if !sawStop {
		t.Fatal("the fallback stream produced no stop event")
	}
	if fallback.called != 1 {
		t.Fatalf("fallback called %d times, want 1", fallback.called)
	}
}

// TestOpenRouterStreamIdleTimeoutSurfacesAsError: a stream that sends one
// chunk and then goes silent fails with a stream error (not a clean end) at
// the idle timeout, so the run is marked failed and the journal names it.
func TestOpenRouterStreamIdleTimeoutSurfacesAsError(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		w.Write([]byte("data: " + `{"choices":[{"delta":{"content":"Hi"}}]}` + "\n\n"))
		if fl != nil {
			fl.Flush()
		}
		<-release // stall: no more data, no close
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	old := StreamIdleTimeout
	StreamIdleTimeout = 150 * time.Millisecond
	defer func() { StreamIdleTimeout = old }()

	p := &OpenRouterProvider{BaseURL: srv.URL, APIKey: "k", client: NewHTTPClient()}
	ch, err := p.Stream(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, nil,
		Config{Model: "m", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}

	var content strings.Builder
	var streamErr error
	done := make(chan struct{})
	go func() {
		for ev := range ch {
			switch ev.Type {
			case StreamEventContentDelta:
				content.WriteString(ev.Content)
			case StreamEventError:
				streamErr = ev.Error
			}
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled stream did not end at the idle timeout")
	}
	if content.String() != "Hi" {
		t.Errorf("content before the stall = %q, want %q", content.String(), "Hi")
	}
	if streamErr == nil {
		t.Fatal("a stalled stream must surface a StreamEventError, not end cleanly as a truncated success")
	}
	if !strings.Contains(streamErr.Error(), "idle timeout") {
		t.Errorf("stream error should name the idle timeout: %v", streamErr)
	}
	var netErr net_error
	if !errors.As(streamErr, &netErr) || !netErr.Timeout() {
		t.Errorf("stream error should carry a timeout net.Error: %v", streamErr)
	}
}

// TestIdleTimeoutReaderIgnoresAStaleExpiry: a timer that has already fired
// cannot be cancelled by Reset, so the expire callback can run after a Read
// just returned bytes and reset the watchdog. The callback must re-check the
// last activity rather than close a live body.
func TestIdleTimeoutReaderIgnoresAStaleExpiry(t *testing.T) {
	body := &countingReadCloser{data: []byte("abc")}
	r := newIdleTimeoutReader(body, time.Second)
	defer r.Close()

	if _, err := r.Read(make([]byte, 3)); err != nil {
		t.Fatal(err)
	}
	wrapped := r.(*idleTimeoutReader)
	// Simulate the queued callback of an already-fired timer.
	wrapped.expire()
	if wrapped.tripped {
		t.Fatal("a stale expiry tripped the watchdog on a body that just delivered bytes")
	}
	if body.closed {
		t.Fatal("a stale expiry closed a live body")
	}
}

type countingReadCloser struct {
	data   []byte
	off    int
	closed bool
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	if c.off >= len(c.data) {
		return 0, io.EOF
	}
	n := copy(p, c.data[c.off:])
	c.off += n
	return n, nil
}

func (c *countingReadCloser) Close() error {
	c.closed = true
	return nil
}

// net_error is a tiny local alias so the test can assert errors.As against
// net.Error without shadowing the net package's name.
type net_error interface {
	error
	Timeout() bool
}

// TestOllamaStreamIdleTimeoutSurfacesAsError: the same bound on the Ollama
// NDJSON stream — a stalled body ends the stream with a StreamEventError.
func TestOllamaStreamIdleTimeoutSurfacesAsError(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		fl, _ := w.(http.Flusher)
		w.Write([]byte(`{"message":{"role":"assistant","content":"Hi"},"done":false}` + "\n"))
		if fl != nil {
			fl.Flush()
		}
		<-release
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	old := StreamIdleTimeout
	StreamIdleTimeout = 150 * time.Millisecond
	defer func() { StreamIdleTimeout = old }()

	p := NewOllamaProviderAt(srv.URL)
	ch, err := p.Stream(context.Background(), []Message{{Role: RoleUser, Content: "hi"}}, nil,
		Config{Model: "qwen4:35b-a3b"})
	if err != nil {
		t.Fatal(err)
	}

	var streamErr error
	done := make(chan struct{})
	go func() {
		for ev := range ch {
			if ev.Type == StreamEventError {
				streamErr = ev.Error
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a stalled ollama stream did not end at the idle timeout")
	}
	if streamErr == nil {
		t.Fatal("a stalled ollama stream must surface a StreamEventError")
	}
}
