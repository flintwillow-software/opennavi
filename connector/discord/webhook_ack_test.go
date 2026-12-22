package discord

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/connector"
)

// ackCase is one row of the interaction ack table: a delivery as Discord would
// send it, and the answer the table hands back.
type ackCase struct {
	name string
	// refused/noKey force the binding's key state. A hand-built binding has no
	// resolved key, so every case that must get past verification sets one.
	noKey   bool
	refused bool
	window  time.Duration
	burst   int
	ts      string
	sig     string
	body    []byte
	// warm spends the source's burst with one unasserted request first, so a
	// burst of 1 yields the 429 without exhausting and retrying in a loop.
	warm bool

	want           int
	wantAllow      string
	wantRetryAfter string
	outcome        string
}

// TestDiscordWebhookAckTable pins every answer the interactions endpoint gives,
// in one table, over the handler itself. The endpoint is public and
// unauthenticated apart from the signature, so its answers are the contract:
// Discord (and anything watching) must see exactly these statuses and, for the
// refusals, the reason.
//
// The stale-timestamp limb pins both window edges, because the comparison is
// `skew > window`: skew == window PASSES and window+1s FAILS. Clock and
// timestamp are both truncated to whole seconds so the edge is exact rather
// than off by the test's own nanoseconds.
func TestDiscordWebhookAckTable(t *testing.T) {
	pub, priv, pubB64 := testKey(t)
	now := time.Unix(time.Now().Unix(), 0)
	win := 5 * time.Minute

	ping := []byte(`{"type":1}`)
	malformed := []byte(`{"type":`) // truncated: not a JSON object
	oversize := bytes.Repeat([]byte("a"), maxWebhookBody+1)

	tsNow := formatTS(now)
	tsEdge := formatTS(now.Add(-win))               // skew == window: passes
	tsPast := formatTS(now.Add(-win - time.Second)) // skew > window: refused

	sigNow := signInteraction(priv, tsNow, ping)
	// Well-formed hex of the right length, but not a signature over anything.
	wrongHex := hex.EncodeToString(make([]byte, ed25519.SignatureSize))

	cases := []ackCase{
		{
			name: "405 method not allowed names the allowed method",
			ts:   "", sig: "", body: nil,
			want: http.StatusMethodNotAllowed, wantAllow: "POST", outcome: "method_not_allowed",
		},
		{
			name:  "429 rate limited sheds with Retry-After",
			burst: 1, warm: true,
			ts: tsNow, sig: sigNow, body: ping,
			want: http.StatusTooManyRequests, wantRetryAfter: "1", outcome: "rate_limited",
		},
		{
			name: "413 body over the bound",
			body: oversize,
			want: http.StatusRequestEntityTooLarge, outcome: "body_too_large",
		},
		{
			name:  "401 no usable public key fails closed",
			noKey: true,
			ts:    tsNow, sig: sigNow, body: ping,
			want: http.StatusUnauthorized, outcome: "key_unresolved",
		},
		{
			name: "401 missing timestamp",
			ts:   "", sig: sigNow, body: ping,
			want: http.StatusUnauthorized, outcome: "missing_timestamp",
		},
		{
			name: "401 timestamp that is not Unix seconds",
			ts:   "not-unix-seconds", sig: sigNow, body: ping,
			want: http.StatusUnauthorized, outcome: "bad_timestamp",
		},
		{
			name:   "200 at the replay-window edge (skew == window passes)",
			window: win,
			ts:     tsEdge, sig: signInteraction(priv, tsEdge, ping), body: ping,
			want: http.StatusOK, outcome: "pong",
		},
		{
			name:   "401 one second past the replay-window edge",
			window: win,
			ts:     tsPast, sig: signInteraction(priv, tsPast, ping), body: ping,
			want: http.StatusUnauthorized, outcome: "stale_timestamp",
		},
		{
			name: "401 signature header that is not hex",
			ts:   tsNow, sig: "not-hex-at-all", body: ping,
			want: http.StatusUnauthorized, outcome: "bad_signature",
		},
		{
			name: "401 well-formed hex that is not a signature over this delivery",
			ts:   tsNow, sig: wrongHex, body: ping,
			want: http.StatusUnauthorized, outcome: "bad_signature",
		},
		{
			name: "400 seen but unparseable body",
			ts:   tsNow, sig: signInteraction(priv, tsNow, malformed), body: malformed,
			want: http.StatusBadRequest, outcome: "malformed_body",
		},
		{
			// The ordering that matters: a body that is BOTH badly signed and
			// malformed must be refused as a signature, not reported as a parse
			// error. Verification happens before the JSON is read, so a bad
			// signature can never be used to probe the parser and a malformed
			// body can never be accepted on the strength of a good one.
			name: "401 badly signed AND malformed proves verify-before-parse",
			ts:   tsNow, sig: wrongHex, body: malformed,
			want: http.StatusUnauthorized, outcome: "bad_signature",
		},
		{
			name: "200 pong answers a type 1 ping",
			ts:   tsNow, sig: sigNow, body: ping,
			want: http.StatusOK, outcome: "pong",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Clock: fixedClock(now)}
			b, err := newWebhookBinding(WebhookBinding{
				Name:         "app",
				PublicKey:    pubB64,
				ReplayWindow: tc.window,
				Burst:        tc.burst,
			}, cfg)
			if err != nil {
				t.Fatalf("newWebhookBinding: %v", err)
			}
			if !tc.noKey {
				b.key = pub
			}
			b.refused = tc.refused

			var logs bytes.Buffer
			deps := connector.Deps{Log: slog.New(slog.NewTextHandler(&logs, nil))}
			handler := New(cfg).webhookHandler(deps, b)

			// A fresh request per issue: the recorder and the body reader are
			// both consumed by the first ServeHTTP.
			deliver := func() *httptest.ResponseRecorder {
				var body *bytes.Reader
				if tc.body != nil {
					body = bytes.NewReader(tc.body)
				}
				var req *http.Request
				if body == nil {
					// A nil body would panic the recorder's read, so an empty
					// delivery still carries a reader.
					req = httptest.NewRequest(http.MethodPost, DefaultWebhookRoute, bytes.NewReader(nil))
				} else {
					req = httptest.NewRequest(http.MethodPost, DefaultWebhookRoute, body)
				}
				if tc.want == http.StatusMethodNotAllowed {
					req = httptest.NewRequest(http.MethodGet, DefaultWebhookRoute, nil)
				}
				req.RemoteAddr = "203.0.113.7:54321"
				if tc.ts != "" {
					req.Header.Set(headerTimestamp, tc.ts)
				}
				if tc.sig != "" {
					req.Header.Set(headerSignature, tc.sig)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, req)
				return w
			}

			if tc.warm {
				// Spend the burst; the outcome of this request is not asserted.
				deliver()
			}
			w := deliver()

			if w.Code != tc.want {
				t.Fatalf("status = %d, want %d (body %q)", w.Code, tc.want, w.Body.String())
			}
			if tc.wantAllow != "" {
				if got := w.Header().Get("Allow"); got != tc.wantAllow {
					t.Errorf("Allow = %q, want %q", got, tc.wantAllow)
				}
			}
			if tc.wantRetryAfter != "" {
				if got := w.Header().Get("Retry-After"); got != tc.wantRetryAfter {
					t.Errorf("Retry-After = %q, want %q", got, tc.wantRetryAfter)
				}
			}
			if tc.want == http.StatusOK {
				if got := w.Header().Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", got)
				}
				if got := w.Body.String(); got != `{"type":1}` {
					t.Errorf("body = %q, want {\"type\":1}", got)
				}
			}
			// The logged outcome is the reason a human reads off the endpoint;
			// a status alone cannot tell a stale delivery from a bad one.
			if !strings.Contains(logs.String(), tc.outcome) {
				t.Errorf("log does not name the outcome %q; log:\n%s", tc.outcome, logs.String())
			}
		})
	}
}
