package discord

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
)

// ── helpers ─────────────────────────────────────────────────────────────

// testKey generates an in-test Ed25519 keypair, base64-encoding the public key
// the way Discord hands it to the application.
func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, priv, base64.StdEncoding.EncodeToString(pub)
}

// signInteraction signs the raw timestamp bytes followed by the raw body bytes,
// which is the material Discord signs.
func signInteraction(priv ed25519.PrivateKey, ts string, body []byte) string {
	return hex.EncodeToString(ed25519.Sign(priv, append([]byte(ts), body...)))
}

// formatTS renders a Unix timestamp the way Discord's header carries it.
func formatTS(at time.Time) string {
	return strconv.FormatInt(at.Unix(), 10)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// capturingLogger is discardLogger's sibling for tests that must READ what the
// connector logged: the records land in buf instead of io.Discard.
func capturingLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

// syncBuffer is a goroutine-safe log sink: the connector logs from the gateway
// loop while the test reads the buffer, so a plain bytes.Buffer is a data race
// under -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns everything written so far, under the same lock.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// capturingSyncLogger is capturingLogger over a goroutine-safe sink, for tests
// whose reader runs concurrently with the connector's background goroutines.
func capturingSyncLogger(buf *syncBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, nil))
}

// interactionRequest builds a delivery as Discord would send it.
func interactionRequest(ts, sig string, body []byte) *http.Request {
	r := httptest.NewRequest(http.MethodPost, DefaultWebhookRoute, bytes.NewReader(body))
	r.RemoteAddr = "203.0.113.7:54321"
	if ts != "" {
		r.Header.Set(headerTimestamp, ts)
	}
	if sig != "" {
		r.Header.Set(headerSignature, sig)
	}
	return r
}

// webhookConnector builds a connector over a declared binding, with a router
// the test owns, and starts it.
func webhookConnector(t *testing.T, cfg Config, decl WebhookBinding) (*Connector, *connector.Router) {
	t.Helper()
	cfg.Webhooks = []WebhookBinding{decl}
	router := connector.NewRouter()
	c := New(cfg)
	deps := connector.Deps{Log: discardLogger(), Webhooks: router}
	if err := c.Start(context.Background(), deps); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return c, router
}

// fixedClock pins the navi clock so a timestamp's staleness is deterministic.
func fixedClock(at time.Time) func() time.Time {
	return func() time.Time { return at }
}

// ── signature and replay window ─────────────────────────────────────────

func TestDiscordWebhookAcceptsValidSignature(t *testing.T) {
	_, priv, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	body := []byte(`{"type":1}`)
	ts := formatTS(now)
	req := interactionRequest(ts, signInteraction(priv, ts, body), body)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
}

func TestDiscordWebhookRefusesTamperedBody(t *testing.T) {
	_, priv, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	body := []byte(`{"type":1}`)
	ts := formatTS(now)
	sig := signInteraction(priv, ts, body)
	req := interactionRequest(ts, sig, []byte(`{"type":1,"extra":true}`))

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestDiscordWebhookRefusesTamperedTimestamp(t *testing.T) {
	_, priv, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	body := []byte(`{"type":1}`)
	signed := formatTS(now)
	sent := formatTS(now.Add(-time.Minute))
	req := interactionRequest(sent, signInteraction(priv, signed, body), body)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestDiscordWebhookRefusesMissingTimestamp(t *testing.T) {
	_, priv, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	body := []byte(`{"type":1}`)
	req := interactionRequest("", signInteraction(priv, formatTS(now), body), body)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestDiscordWebhookRefusesStaleTimestamp(t *testing.T) {
	_, priv, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	body := []byte(`{"type":1}`)
	old := formatTS(now.Add(-30 * time.Minute))
	req := interactionRequest(old, signInteraction(priv, old, body), body)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

// ── key resolution ──────────────────────────────────────────────────────

func TestDiscordWebhookRefusesEveryDeliveryWithoutAKey(t *testing.T) {
	_, priv, _ := testKey(t)
	now := time.Now()
	// The reference names an environment variable the test's Env does not set.
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{
		Name:   "app",
		KeyRef: "DISCORD_PUBLIC_KEY_MISSING",
		Env:    func(string) string { return "" },
	})

	body := []byte(`{"type":1}`)
	ts := formatTS(now)
	req := interactionRequest(ts, signInteraction(priv, ts, body), body)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestDiscordWebhookStartSucceedsWithAnUnresolvableKey(t *testing.T) {
	cfg := Config{Webhooks: []WebhookBinding{{
		Name:   "app",
		KeyRef: "DISCORD_PUBLIC_KEY_MISSING",
		Env:    func(string) string { return "" },
	}}}
	c := New(cfg)
	deps := connector.Deps{Log: discardLogger(), Webhooks: connector.NewRouter()}
	if err := c.Start(context.Background(), deps); err != nil {
		t.Fatalf("Start: %v, want nil — an unresolvable key refuses deliveries, it does not fail the navi", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestDiscordWebhookRefusesAMalformedKeyAtStart(t *testing.T) {
	const warnText = "discord webhook binding has no usable public key; every delivery will be refused"

	// An undecodable key — inline or behind a reference — is the same
	// fail-closed outcome as an absent one: the navi starts, the route is
	// mounted, every delivery is refused, and the warning names the binding
	// and the reference but never a value (ADR 0020 d7, ADR 0054 d2).
	for _, tc := range []struct {
		name    string
		decl    WebhookBinding
		wantRef string
	}{
		{
			name: "inline public key",
			decl: WebhookBinding{Name: "app", PublicKey: "not base64!!"},
		},
		{
			name: "key reference",
			decl: WebhookBinding{
				Name:   "app",
				KeyRef: "DISCORD_PUBLIC_KEY_BAD",
				Env:    func(string) string { return "not base64!!" },
			},
			wantRef: "DISCORD_PUBLIC_KEY_BAD",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The log is captured here rather than through webhookConnector,
			// which discards it: this test is about the warning.
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, nil))
			c := New(Config{Webhooks: []WebhookBinding{tc.decl}})
			router := connector.NewRouter()
			deps := connector.Deps{Log: log, Webhooks: router}
			if err := c.Start(context.Background(), deps); err != nil {
				t.Fatalf("Start: %v, want nil — an undecodable key refuses deliveries, it does not fail the navi", err)
			}
			t.Cleanup(func() {
				if err := c.Stop(); err != nil {
					t.Errorf("Stop: %v", err)
				}
			})

			// The route IS registered: the delivery is refused 401, not the 404
			// an unregistered route answers.
			req := httptest.NewRequest(http.MethodPost, DefaultWebhookRoute, bytes.NewReader([]byte(`{"type":1}`)))
			req.RemoteAddr = "203.0.113.7:54321"
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (the route is mounted and refuses the delivery)", w.Code)
			}

			out := buf.String()
			if got := strings.Count(out, warnText); got != 1 {
				t.Fatalf("warning occurrences = %d, want exactly 1; log:\n%s", got, out)
			}
			if !strings.Contains(out, tc.decl.Name) {
				t.Errorf("warning does not name the binding %q; log:\n%s", tc.decl.Name, out)
			}
			if tc.wantRef != "" && !strings.Contains(out, tc.wantRef) {
				t.Errorf("warning does not name the key reference %q; log:\n%s", tc.wantRef, out)
			}
			if strings.Contains(out, "not base64!!") {
				t.Errorf("warning carries key material; log:\n%s", out)
			}
		})
	}
}

// ── the interaction ack table ───────────────────────────────────────────

func TestDiscordWebhookPingIsPonged(t *testing.T) {
	_, priv, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	body := []byte(`{"type":1,"token":"tok"}`)
	ts := formatTS(now)
	req := interactionRequest(ts, signInteraction(priv, ts, body), body)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got, want := w.Header().Get("Content-Type"), "application/json"; got != want {
		t.Fatalf("Content-Type = %q, want %q", got, want)
	}
	if got, want := w.Body.String(), `{"type":1}`; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

func TestDiscordWebhookAcknowledgesAndIgnoresAnUndeclaredInteraction(t *testing.T) {
	_, priv, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	body := []byte(`{"type":2,"token":"tok"}`)
	ts := formatTS(now)
	req := interactionRequest(ts, signInteraction(priv, ts, body), body)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", w.Code)
	}
}

func TestDiscordWebhookRefusesNonPost(t *testing.T) {
	_, _, pub := testKey(t)
	now := time.Now()
	_, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})

	req := httptest.NewRequest(http.MethodGet, DefaultWebhookRoute, nil)
	req.RemoteAddr = "203.0.113.7:54321"

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", w.Code)
	}
	if got := w.Header().Get("Allow"); got != "POST" {
		t.Fatalf("Allow = %q, want POST", got)
	}
}

// ── composition ─────────────────────────────────────────────────────────

func TestDiscordWebhookNeedsARouter(t *testing.T) {
	_, _, pub := testKey(t)
	c := New(Config{Webhooks: []WebhookBinding{{Name: "app", PublicKey: pub}}})
	deps := connector.Deps{Log: discardLogger()}
	err := c.Start(context.Background(), deps)
	if !errors.Is(err, connector.ErrNoWebhookRouter) {
		t.Fatalf("Start error = %v, want ErrNoWebhookRouter", err)
	}
}

func TestDiscordWebhookRoutesAreRemovedOnStop(t *testing.T) {
	_, _, pub := testKey(t)
	now := time.Now()
	c, router := webhookConnector(t, Config{Clock: fixedClock(now)}, WebhookBinding{Name: "app", PublicKey: pub})
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, DefaultWebhookRoute, bytes.NewReader(nil))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status after Stop = %d, want 404 (the route is unregistered)", w.Code)
	}
}

// ── rate limiter bound ──────────────────────────────────────────────────

// TestDiscordSourceLimiterBoundsItsBucketMap pins the bound on the per-source
// map: the key is a peer address, which a flood can vary freely, so a limiter
// that remembers every source forever turns the shedding mechanism itself into
// an unbounded memory growth vector. The map must stay at or below
// maxLimiterSources however many distinct sources arrive.
func TestDiscordSourceLimiterBoundsItsBucketMap(t *testing.T) {
	l := newSourceLimiter(1, 2)
	now := fixedClock(time.Now())()
	for i := 0; i < maxLimiterSources*3; i++ {
		l.allow("192.0.2."+strconv.Itoa(i), now)
	}
	l.mu.Lock()
	got := len(l.buckets)
	l.mu.Unlock()
	if got > maxLimiterSources {
		t.Fatalf("limiter remembered %d buckets, want at most %d", got, maxLimiterSources)
	}
	// A bound that evicted everything (rather than the oldest) would let a
	// flood reset its own budget, so the map must still be holding buckets.
	if got == 0 {
		t.Fatal("limiter evicted every bucket; the bound must not disable rate limiting")
	}
	// The limiter must still shed: a source that spends its burst is refused.
	src := "198.51.100.7"
	for i := 0; i < 2; i++ {
		if !l.allow(src, now) {
			t.Fatalf("allow #%d = false, want true within the burst", i+1)
		}
	}
	if l.allow(src, now) {
		t.Fatal("allow after the burst = true, want false (the limiter still sheds)")
	}
}
