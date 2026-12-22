// Discord interactions webhook: the inbound half of the connector.
//
// Discord delivers an interaction (a slash command, a component click, a modal
// submit) to a public HTTPS endpoint as a POST whose body is JSON and whose
// authenticity is proven by two headers: X-Signature-Ed25519 (hex) and
// X-Signature-Timestamp. The signed material is the TRIMMED timestamp header value
// concatenated with the RAW body bytes, with no separator — so a tampered body
// and a tampered timestamp both fail, and verification happens BEFORE anything
// is parsed (ADR 0029 decision 4, ADR 0054 decision 2).
//
// The public key is NOT a secret (ADR 0054 decision 2): it is pinned inline as
// a base64 string, or named as an ADR 0008 reference and resolved from the
// environment. That is why there is no SecretRefs rotation list here — that
// shape belongs to a shared HMAC secret, not to a public key. An unresolvable
// key does not fail Start: it makes every delivery refuse with 401 (fail
// closed, ADR 0020 decision 7) and warns once, naming the REFERENCE and never
// a value.
//
// The timestamp is additionally bounded by a replay window (ADR 0054 decision
// 3, settling ADR 0029 open question 1): |now - ts| > window refuses. This is a
// bound ON TOP OF the delivery dedupe (ADR 0029 decision 6), not a replacement
// for it — the dedupe lives with the downstream wiring. It fails closed, so a
// navi whose clock has drifted refuses legitimate deliveries; the window is
// runtime-configurable for that reason.
package discord

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
)

// DefaultWebhookRoute is where the Discord interactions endpoint is mounted
// when a binding does not name its own path.
const DefaultWebhookRoute = "/discord"

// maxWebhookBody bounds an interaction body. A signature is verified over the
// whole body, so it has to be read into memory; the bound is what keeps that
// from being an amplification path.
const maxWebhookBody = 1 << 20

// DefaultWebhookRate and DefaultWebhookBurst are the per-source token bucket
// applied before anything is verified: Discord retries a delivery it believes
// failed, and a flood should be shed cheaply, before any signature work.
const (
	DefaultWebhookRate  = 5.0
	DefaultWebhookBurst = 20
)

// DefaultInteractionReplayWindow is how far a delivery's X-Signature-Timestamp
// may sit from the navi clock (either direction). Discord signs with the
// timestamp, so a stale one is a replay of a captured request; bounding it here
// bounds how long a captured delivery stays usable. It is a stated default with
// clock-skew consequences: a skewed navi clock refuses legitimate deliveries
// (fail closed), and the window is overridable per binding and per Config.
const DefaultInteractionReplayWindow = 5 * time.Minute

// The header names Discord signs with, and the interaction type that is the
// one stage 2 answers itself. Type 1 is both "the PING Discord sends when the
// endpoint is configured" and the PONG that answers it.
const (
	headerSignature = "X-Signature-Ed25519"
	headerTimestamp = "X-Signature-Timestamp"

	interactionTypePing = 1
)

// WebhookBinding declares one Discord interactions endpoint. It is build-time
// configuration (ADR 0029 decision 1), not runtime state: the public key is
// pinned here as a value or as an ADR 0008 reference.
type WebhookBinding struct {
	// Name identifies the binding in logs. Required.
	Name string
	// Route is the path the handler is mounted on. Empty = DefaultWebhookRoute.
	Route string
	// PublicKey is the base64 (standard encoding) Ed25519 public key Discord
	// shows on the application's General Information page. It is NOT a secret
	// (ADR 0054 decision 2), so pinning it inline is fine. If empty, KeyRef is
	// resolved instead.
	PublicKey string
	// KeyRef is the ADR 0008 reference (an environment variable name) the
	// public key is resolved from, used when PublicKey is empty.
	KeyRef string
	// Env resolves KeyRef. Nil = os.Getenv.
	Env func(string) string
	// ReplayWindow overrides DefaultInteractionReplayWindow. Zero = the
	// Config's window, and then the default.
	ReplayWindow time.Duration
	// Rate and Burst tune the per-source limiter. Zero = the defaults.
	Rate  float64
	Burst int
}

// webhookBinding is the runtime state of one declared binding.
type webhookBinding struct {
	decl    WebhookBinding
	route   string
	key     ed25519.PublicKey
	window  time.Duration
	mu      sync.Mutex
	limiter *sourceLimiter
	refused bool
}

// validateWebhookBinding checks a declaration at composition time. It requires
// the key to be NAMED, not to resolve: resolution happens at Start, and an
// unresolvable key is a refusal rather than a Startup failure.
func validateWebhookBinding(b WebhookBinding) error {
	if strings.TrimSpace(b.Name) == "" {
		return fmt.Errorf("webhook binding: a Name is required")
	}
	route := webhookRoute(b)
	if err := connector.Route(route); err != nil {
		return fmt.Errorf("webhook binding %q: %w", b.Name, err)
	}
	if strings.TrimSpace(b.PublicKey) == "" && strings.TrimSpace(b.KeyRef) == "" {
		return fmt.Errorf("webhook binding %q: a PublicKey (inline base64) or a KeyRef (ADR 0008) is required", b.Name)
	}
	if b.Rate < 0 {
		return fmt.Errorf("webhook binding %q: Rate must not be negative", b.Name)
	}
	if b.Burst < 0 {
		return fmt.Errorf("webhook binding %q: Burst must not be negative", b.Name)
	}
	return nil
}

// webhookRoute is the declared path, defaulted.
func webhookRoute(b WebhookBinding) string {
	return routeOrDefault(b.Route)
}

// routeOrDefault applies the one default route the connector answers on.
func routeOrDefault(route string) string {
	if r := strings.TrimSpace(route); r != "" {
		return r
	}
	return DefaultWebhookRoute
}

func newWebhookBinding(decl WebhookBinding, cfg Config) (*webhookBinding, error) {
	if err := validateWebhookBinding(decl); err != nil {
		return nil, err
	}
	window := decl.ReplayWindow
	if window <= 0 {
		window = cfg.InteractionReplayWindow
	}
	if window <= 0 {
		window = DefaultInteractionReplayWindow
	}
	return &webhookBinding{
		decl:    decl,
		route:   webhookRoute(decl),
		window:  window,
		limiter: newSourceLimiter(rateOrDefault(decl.Rate, DefaultWebhookRate), burstOrDefault(decl.Burst, DefaultWebhookBurst)),
	}, nil
}

// startWebhooks registers every declared endpoint on the navi's shared webhook
// router and returns the stop function that unregisters them.
//
// A missing router while bindings are declared is a composition error (ADR 0029
// decision 2): the navi was told to serve an endpoint it composed no listener
// for. Everything else fails soft — an unresolvable or undecodable public key
// refuses deliveries and warns, and Start still succeeds, exactly as a missing
// egress credential does.
func (c *Connector) startWebhooks(ctx context.Context, deps connector.Deps) (func(), error) {
	if len(c.cfg.Webhooks) == 0 {
		return func() {}, nil
	}
	if deps.Webhooks == nil {
		return nil, fmt.Errorf("discord: %w", connector.ErrNoWebhookRouter)
	}
	registered := make([]string, 0, len(c.cfg.Webhooks))
	for _, decl := range c.cfg.Webhooks {
		b, err := newWebhookBinding(decl, c.cfg)
		if err != nil {
			c.unregisterWebhooks(deps, registered)
			return nil, fmt.Errorf("discord: %w", err)
		}
		key, keyErr := resolvePublicKey(decl)
		switch {
		case key == nil, keyErr != nil:
			// No usable key: absent, unset, or present but undecodable. All
			// three are the same fail-closed outcome — refuse every delivery,
			// warn once naming the reference and never a value, and let Start
			// succeed, exactly as a missing egress credential does
			// (ADR 0020 decision 7, ADR 0054 decision 2).
			b.refused = true
			if deps.Log != nil {
				deps.Log.Warn("discord webhook binding has no usable public key; every delivery will be refused",
					"binding", decl.Name, "route", b.route, "key_ref", strings.TrimSpace(decl.KeyRef))
			}
		default:
			b.key = key
		}
		if err := deps.Webhooks.Handle(b.route, c.webhookHandler(deps, b)); err != nil {
			c.unregisterWebhooks(deps, registered)
			return nil, fmt.Errorf("discord: %w", err)
		}
		registered = append(registered, b.route)
	}
	return func() { c.unregisterWebhooks(deps, registered) }, nil
}

// unregisterWebhooks is the single unwind path: every partial failure during
// Start releases the routes it had already taken.
func (c *Connector) unregisterWebhooks(deps connector.Deps, routes []string) {
	if deps.Webhooks == nil {
		return
	}
	for _, route := range routes {
		deps.Webhooks.Remove(route)
	}
}

// resolvePublicKey parses the binding's key. It returns (nil, nil) when the key
// is named but does not resolve, and an error when the value is present but is
// not a valid Ed25519 public key. The caller treats that error as the very same
// refusal as (nil, nil): a bad key never fails Start (ADR 0020 decision 7).
func resolvePublicKey(b WebhookBinding) (ed25519.PublicKey, error) {
	if inline := strings.TrimSpace(b.PublicKey); inline != "" {
		return decodePublicKey(inline)
	}
	ref := strings.TrimSpace(b.KeyRef)
	if ref == "" {
		return nil, nil
	}
	env := b.Env
	if env == nil {
		env = os.Getenv
	}
	value := strings.TrimSpace(env(ref))
	if value == "" {
		return nil, nil
	}
	return decodePublicKey(value)
}

// decodePublicKey decodes a base64 (standard encoding) Ed25519 public key.
func decodePublicKey(value string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		return nil, err
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("expected %d bytes, got %d", ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

// webhookHandler verifies one delivery and answers it. The order matters:
// cheap refusals first, then the key, then the replay window, then the
// signature — and only a verified body is ever parsed.
//
// The outcomes follow the acknowledgement table of ADR 0029 decision 9: an
// accepted delivery (including a duplicate) is 2xx, a missing or bad signature
// is 401, a non-POST is 405 with Allow: POST, an oversized body is 413, a
// rate-limited source is 429 with Retry-After: 1, a malformed body is 400, and
// an undeclared interaction kind is 2xx acknowledged-and-ignored. A PING is
// answered 200 with {"type":1} after verification and before any dedupe — it is
// the endpoint handshake, not a delivery to enqueue. Discord expects an
// interaction ack within 3 seconds; answering within that budget is a
// concern of the stages that do work here, not of this one.
func (c *Connector) webhookHandler(deps connector.Deps, b *webhookBinding) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := c.clock()

		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			logDelivery(deps, b, r, "refused", "method_not_allowed", "only POST is accepted", now)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		source := clientSource(r)
		if !b.limiter.allow(source, now) {
			logDelivery(deps, b, r, "refused", "rate_limited", "source exceeded its burst", now)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}

		body, err := readBounded(r.Body, maxWebhookBody)
		if err != nil {
			logDelivery(deps, b, r, "refused", "body_too_large", "body over the bound", now)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}

		b.mu.Lock()
		refused := b.refused
		b.mu.Unlock()
		if refused || b.key == nil {
			logDelivery(deps, b, r, "refused", "key_unresolved", "no public key for this binding", now)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		ts := strings.TrimSpace(r.Header.Get(headerTimestamp))
		if ts == "" {
			logDelivery(deps, b, r, "refused", "missing_timestamp", "X-Signature-Timestamp absent", now)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		secs, perr := strconv.ParseInt(ts, 10, 64)
		if perr != nil {
			logDelivery(deps, b, r, "refused", "bad_timestamp", "timestamp is not Unix seconds", now)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// Discord signs WITH the timestamp, so a stale one is a replay of a
		// captured request rather than a fresh delivery. Bounded on top of the
		// dedupe (ADR 0029 decision 6), not instead of it.
		at := time.Unix(secs, 0)
		skew := now.Sub(at)
		if skew < 0 {
			skew = -skew
		}
		if skew > b.window {
			logDelivery(deps, b, r, "refused", "stale_timestamp", "timestamp outside the replay window", now)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		sig, derr := hex.DecodeString(strings.TrimSpace(r.Header.Get(headerSignature)))
		if derr != nil || len(sig) != ed25519.SignatureSize {
			logDelivery(deps, b, r, "refused", "bad_signature", "signature does not cover this timestamp and body", now)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// The signed material is the TRIMMED timestamp value followed by the RAW
		// body bytes, with no separator and no re-serialization.
		if !ed25519.Verify(b.key, append([]byte(ts), body...), sig) {
			logDelivery(deps, b, r, "refused", "bad_signature", "signature does not cover this timestamp and body", now)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var it struct {
			Type  int    `json:"type"`
			Token string `json:"token"`
		}
		if err := json.Unmarshal(body, &it); err != nil {
			logDelivery(deps, b, r, "refused", "malformed_body", "body is not a JSON interaction", now)
			http.Error(w, "malformed interaction body", http.StatusBadRequest)
			return
		}

		if it.Type == interactionTypePing {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"type":1}`))
			logDelivery(deps, b, r, "accepted", "pong", "type 1 answered with type 1", now)
			return
		}

		// SEAM (stage 3/4): every other interaction kind is acknowledged and
		// ignored here. Mapping an interaction to a subscription, the dedupe
		// and the enqueue belong to the gateway and conversation stages of
		// NAVI-560; this stage deliberately stops at verified-and-acknowledged.
		logDelivery(deps, b, r, "ignored", "undeclared_interaction", "interaction kind handled by a later stage", now)
		w.WriteHeader(http.StatusAccepted)
	})
}

// readBounded reads at most limit bytes, reporting an error if the body is
// larger rather than truncating it: a truncated body would be verified against
// a signature it cannot match, and the refusal would lie about the reason.
func readBounded(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("discord: webhook body exceeds %d bytes", limit)
	}
	return body, nil
}

// logDelivery records one delivery's outcome. It never logs the public key and
// never the body: the delivery's identity is enough to correlate with Discord's
// own delivery log, and the body can carry a user's text.
func logDelivery(deps connector.Deps, b *webhookBinding, r *http.Request, delivery, outcome, detail string, now time.Time) {
	if deps.Log == nil {
		return
	}
	deps.Log.Info("webhook delivery",
		"provider", "discord",
		"route", b.route,
		"binding", b.decl.Name,
		"source", clientSource(r),
		"delivery", delivery,
		"outcome", outcome,
		"detail", detail,
		"at", now.UTC().Format(time.RFC3339Nano))
}

// clientSource is the rate-limit key for a request: the peer address as the
// listener saw it. Proxy headers are deliberately not consulted — they are
// attacker-controlled unless a trusted proxy is configured, and that is a
// listener concern, not this handler's.
func clientSource(r *http.Request) string {
	host, _ := splitHostPort(r.RemoteAddr)
	if host == "" {
		return r.RemoteAddr
	}
	return host
}

// splitHostPort splits a `host:port` or `[v6]:port` address, tolerating a bare
// host and an unparseable one by returning it as the host.
func splitHostPort(addr string) (string, string) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", ""
	}
	if strings.HasPrefix(addr, "[") {
		if i := strings.Index(addr, "]"); i >= 0 {
			return addr[1:i], strings.TrimPrefix(addr[i+1:], ":")
		}
	}
	if i := strings.LastIndex(addr, ":"); i >= 0 && !strings.Contains(addr[:i], ":") {
		return addr[:i], addr[i+1:]
	}
	return addr, ""
}

// sourceLimiter is a per-source token bucket. It sheds a flood before any
// signature work is done, which is the point: verifying a signature over a
// megabyte of body is exactly what a flood would want to make the navi do.
type sourceLimiter struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	buckets map[string]*bucket
}

// maxLimiterSources bounds how many sources the limiter remembers. The buckets
// are keyed by a peer address, which a flood can vary freely (spoofed or simply
// many real peers), so an eviction-free map is unbounded memory growth driven by
// the very traffic the limiter exists to shed. At the bound the limiter first
// drops every bucket that has fully refilled (such a bucket is indistinguishable
// from a fresh one, so dropping it changes no decision), and only then the
// least-recently-seen bucket.
const maxLimiterSources = 4096

// refilled reports whether the bucket has refilled completely by now, so it
// carries no state a fresh bucket would not.
func (b *bucket) refilled(rate, burst float64, now time.Time) bool {
	if rate <= 0 {
		return true
	}
	return b.tokens+now.Sub(b.last).Seconds()*rate >= burst
}

// evictLocked makes room for one new source. The caller holds l.mu.
func (l *sourceLimiter) evictLocked(now time.Time) {
	for source, b := range l.buckets {
		if b.refilled(l.rate, l.burst, now) {
			delete(l.buckets, source)
		}
	}
	if len(l.buckets) < maxLimiterSources {
		return
	}
	var oldest string
	var oldestAt time.Time
	for source, b := range l.buckets {
		if oldest == "" || b.last.Before(oldestAt) {
			oldest, oldestAt = source, b.last
		}
	}
	delete(l.buckets, oldest)
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newSourceLimiter(rate float64, burst int) *sourceLimiter {
	return &sourceLimiter{
		rate:    rate,
		burst:   float64(burst),
		buckets: make(map[string]*bucket),
	}
}

// allow reports whether a source may make one more request at now.
func (l *sourceLimiter) allow(source string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[source]
	if b == nil {
		if len(l.buckets) >= maxLimiterSources {
			l.evictLocked(now)
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[source] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// rateOrDefault and burstOrDefault apply the connector's defaults, so a
// binding that names neither still gets the shed-before-verify behaviour.
func rateOrDefault(rate, def float64) float64 {
	if rate > 0 {
		return rate
	}
	return def
}

func burstOrDefault(burst, def int) int {
	if burst > 0 {
		return burst
	}
	return def
}
