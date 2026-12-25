// Webhook ingress (ADR 0024 decisions 3, 4, 6, 7). This file is the RUNTIME
// side of the webhook half: the HTTP listener that resolves an inbound request
// to a declared route and forwards it to the owning navi as a dumb pipe.
//
// The contract the record fixes:
//
//   - decision 3: routing is by provider + destination (a path or a host),
//     resolved against the declared table (route.go). Adding a provider or a
//     navi is a table entry, not a deployment.
//
//   - decision 4: the relay is a dumb pipe. It forwards the RAW body bytes and
//     the request headers verbatim; it does NOT verify, decrypt, or authorize
//     anything, and no webhook secret ever lives in the relay. It is
//     provider-agnostic: it does not know which header is "the signature
//     header", so it forwards the whole header set rather than an allowlist —
//     which carries X-Hub-Signature-256 / X-GitHub-Delivery for GitHub and
//     X-Signature-Ed25519 / X-Signature-Timestamp for Discord without teaching
//     the relay any provider vocabulary.
//
//   - decision 6: the routes are the declared table, loaded at startup. Nothing
//     is registered at runtime.
//
//   - decision 7: the webhook address space is provider + navi, separate from
//     the peer address space; the peer protocols are untouched by this file.
//
// One rewrite is deliberate and is routing metadata, not payload inspection:
// the forwarded request PATH is rewritten from the external form
// (/webhooks/<provider>/<navi>) to the navi's declared internal route (e.g.
// /github). ADR 0029 decision 11 makes a relay-forwarded post indistinguishable
// from a direct one, so the navi's router — which dispatches on the connector's
// own declared route — must see that route. The body is still forwarded
// verbatim.
package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// hopByHopHeaders are removed before forwarding, per RFC 7230 §6.1, plus the
// headers an upstream proxy/ingress sets about the ORIGINAL connection. They
// describe the relay's own hop, not the provider's request, so forwarding them
// would corrupt the navi's view. Every other header — the signature and
// delivery headers included — is forwarded verbatim.
var hopByHopHeaders = []string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
	// X-Forwarded-* / X-Real-Ip: added by whatever sits in front of the relay
	// (the nginx ingress). The relay is the fleet edge; it does not pass an
	// outer proxy's view of the source through, so the navi's own rate limiting
	// and logs see the relay as the peer, not a spoofable header.
	"X-Forwarded-For",
	"X-Forwarded-Host",
	"X-Forwarded-Proto",
	"X-Forwarded-Port",
	"X-Real-Ip",
}

// WebhookIngress is the relay's HTTP webhook ingress: a listener serving the
// declared routing table. It is safe to construct and to Stop; it is built by
// NewWebhookIngress and started with Start.
type WebhookIngress struct {
	cfg     WebhookConfig
	client  *http.Client
	now     func() time.Time
	limiter *routeLimiter

	srv *http.Server

	mu        sync.Mutex
	boundAddr string
}

// WebhookOption adjusts a WebhookIngress.
type WebhookOption func(*WebhookIngress)

// WithWebhookClient supplies the HTTP client used to forward to navis. It
// exists for tests (an httptest server) and for an operator who wants a
// non-default timeout. The default client has a bounded timeout so a hung navi
// cannot pin the relay's connection.
func WithWebhookClient(c *http.Client) WebhookOption {
	return func(w *WebhookIngress) {
		if c != nil {
			w.client = c
		}
	}
}

// WithWebhookNow overrides the clock (tests inject time for the rate limiter).
func WithWebhookNow(now func() time.Time) WebhookOption {
	return func(w *WebhookIngress) {
		if now != nil {
			w.now = now
		}
	}
}

// NewWebhookIngress builds the ingress for a validated configuration. An empty
// Listen address builds an ingress that serves nothing; Start then refuses, so
// the command can decide whether to build one at all from whether the table
// declared an address.
func NewWebhookIngress(cfg WebhookConfig, opts ...WebhookOption) *WebhookIngress {
	w := &WebhookIngress{
		cfg: cfg,
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
		now:     time.Now,
		limiter: newRouteLimiter(),
	}
	for _, o := range opts {
		o(w)
	}
	return w
}

// Addr reports the configured listen address.
func (w *WebhookIngress) Addr() string { return w.cfg.Listen }

// BoundAddr reports the address actually bound after Start, or "" when not
// serving. It is how a test that declared ":0" learns its port.
func (w *WebhookIngress) BoundAddr() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.boundAddr
}

// Start binds the listener and serves the ingress in a background goroutine. A
// bind failure is returned (not swallowed), so the command can fail fast.
func (w *WebhookIngress) Start() error {
	if strings.TrimSpace(w.cfg.Listen) == "" {
		return errors.New("relay: webhook ingress declared no listen address")
	}
	if err := w.cfg.Validate(); err != nil {
		return fmt.Errorf("relay: webhook ingress: %w", err)
	}
	ln, err := net.Listen("tcp", w.cfg.Listen)
	if err != nil {
		return fmt.Errorf("relay: webhook ingress listen %s: %w", w.cfg.Listen, err)
	}
	w.mu.Lock()
	w.boundAddr = ln.Addr().String()
	w.mu.Unlock()

	srv := &http.Server{
		Handler:           w,
		ReadHeaderTimeout: 5 * time.Second,
		// A webhook body is bounded below (MaxWebhookBody); the server timeouts
		// keep a request that never finishes from pinning a connection.
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
	}
	w.srv = srv
	go func() {
		// A serve error after Start kills the listener but not the process: the
		// relay.s peer half keeps running, which is the disposable-relay
		// posture (ADR 0042). The command owns logging; the ingress reports
		// what it can and returns.
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "navi-relay: webhook ingress serve: %v\n", serr)
		}
	}()
	return nil
}

// Stop shuts the ingress down.
func (w *WebhookIngress) Stop() error {
	if w.srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := w.srv.Shutdown(ctx)
	w.srv = nil
	w.mu.Lock()
	w.boundAddr = ""
	w.mu.Unlock()
	return err
}

// ServeHTTP implements the ingress: resolve, rate-limit, forward, pass the
// navi's answer back.
func (w *WebhookIngress) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	// POST only, mirroring the navi-side acknowledgement table (ADR 0029
	// decision 9): a provider delivers with POST, so anything else is refused
	// with Allow: POST.
	if req.Method != http.MethodPost {
		rw.Header().Set("Allow", http.MethodPost)
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	route, ok := w.cfg.LookupWebhook(req.Host, req.URL.Path)
	if !ok {
		http.NotFound(rw, req)
		return
	}

	// The fleet-edge rate limiter (ADR 0029 decision 12): shed with 429 and
	// Retry-After before reading a body or dialing the navi.
	if !w.limiter.allow(route.matchKey(), route.routeRate(), route.routeBurst(), w.now()) {
		rw.Header().Set("Retry-After", "1")
		http.Error(rw, "rate limited", http.StatusTooManyRequests)
		return
	}

	// Read the raw body whole and bounded (decision 4). A body over the bound
	// is refused 413 rather than forwarded.
	body, err := readBounded(req.Body, MaxWebhookBody)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			http.Error(rw, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(rw, "cannot read body", http.StatusBadRequest)
		return
	}

	upstream, err := route.routeUpstreamURL()
	if err != nil {
		http.Error(rw, "bad upstream", http.StatusBadGateway)
		return
	}

	resp, err := w.forward(req, upstream, route, body)
	if err != nil {
		// The navi is unreachable: 502, and the provider retries. The relay
		// does not synthesize a 2xx (decision 4: the provider-correct ack comes
		// from the navi).
		http.Error(rw, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// Pass the navi's status and body back unchanged. The relay must NOT
	// invent a success: the provider-correct acknowledgement is the navi's
	// (ADR 0029 decision 9).
	copyHeaders(rw.Header(), resp.Header)
	rw.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(rw, resp.Body)
}

// forward builds and sends the upstream request: the RAW body verbatim, the
// request headers verbatim (minus hop-by-hop), and the path rewritten to the
// navi's declared internal route.
func (w *WebhookIngress) forward(req *http.Request, upstream *url.URL, route WebhookRoute, body []byte) (*http.Response, error) {
	target := *upstream
	// Join the upstream base path with the navi's internal route. The route is
	// rooted and carries no query/fragment (validated), so a plain join is
	// exact.
	target.Path = joinURLPath(upstream.Path, strings.TrimSpace(route.Route))
	target.RawQuery = ""
	target.Fragment = ""

	out, err := http.NewRequestWithContext(req.Context(), http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Forward headers verbatim, dropping only the hop-by-hop set.
	copyForwardHeaders(out.Header, req.Header)
	// Content-Length is set by the body reader; a stale one would be wrong.
	out.Header.Del("Content-Length")
	// The forwarded request is a plain post from the relay to the navi; the
	// relay presents no principal (decision 5's webhook-path ambiguity is
	// flagged, not guessed: ADR 0029 decision 11 makes this a direct post).
	return w.client.Do(out)
}

// readBounded reads up to max bytes. A body over max is an error, not a
// truncation: a truncated body would fail the navi's signature check with a
// misleading reason, so the relay refuses it 413 instead.
func readBounded(r io.Reader, max int64) ([]byte, error) {
	buf, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(buf)) > max {
		return nil, errBodyTooLarge
	}
	return buf, nil
}

var errBodyTooLarge = errors.New("relay: webhook body over the bound")

// copyForwardHeaders copies src to dst, dropping hop-by-hop headers.
func copyForwardHeaders(dst, src http.Header) {
	for k, vv := range src {
		if isHopByHop(k) {
			continue
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

// copyHeaders copies all headers from src to dst (the response direction: the
// navi's own headers go back to the provider unchanged).
func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func isHopByHop(header string) bool {
	for _, h := range hopByHopHeaders {
		if strings.EqualFold(h, header) {
			return true
		}
	}
	return false
}

// joinURLPath joins a base path and a rooted route into one rooted path,
// collapsing a trailing/leading slash at the seam.
func joinURLPath(base, route string) string {
	base = strings.TrimRight(base, "/")
	if base == "" {
		return route
	}
	return base + route
}

// routeLimiter holds a token bucket per route, keyed by the route's external
// match. Route counts are single digits, so a map guarded by a mutex is the
// right shape.
type routeLimiter struct {
	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

func newRouteLimiter() *routeLimiter {
	return &routeLimiter{buckets: map[string]*tokenBucket{}}
}

// allow reports whether a delivery for key is admitted now, refilling at rate
// per second up to burst.
func (l *routeLimiter) allow(key string, rate float64, burst int, now time.Time) bool {
	if rate <= 0 || burst <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: float64(burst), last: now, rate: rate, burst: float64(burst)}
		l.buckets[key] = b
	}
	return b.allow(now)
}

// tokenBucket is a standard token bucket: tokens refill continuously at rate,
// capped at burst, and a request consumes one.
type tokenBucket struct {
	tokens float64
	last   time.Time
	rate   float64
	burst  float64
}

func (b *tokenBucket) allow(now time.Time) bool {
	if b.rate > 0 && now.After(b.last) {
		b.tokens += now.Sub(b.last).Seconds() * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
