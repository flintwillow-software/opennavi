package discord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// ── the egress REST request ────────────────────────────────────────────
//
// These tests assert on the REQUEST THE SERVER RECEIVED, not on the client's
// return value: a return value says the call succeeded, not that the call said
// what Discord requires (the right method, the right path with the right
// escaping, the right Authorization prefix, and an allowed_mentions that
// cannot ping anyone).

// restCall is one request the fake REST server received, captured whole.
type restCall struct {
	method string
	uri    string // the raw request target, escaping intact
	header http.Header
	body   string
}

// restServer is a scripted stand-in for the Discord REST API. It records every
// request and answers all of them with one scripted status and body.
type restServer struct {
	mu     sync.Mutex
	calls  []restCall
	status int    // 0 = 200
	body   string // "" and status != 204 = a created-message object
}

func (s *restServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	var body string
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
	}
	s.mu.Lock()
	s.calls = append(s.calls, restCall{method: req.Method, uri: req.RequestURI, header: req.Header.Clone(), body: body})
	status, respBody := s.status, s.body
	s.mu.Unlock()

	if status == 0 {
		status = http.StatusOK
	}
	if respBody == "" && status != http.StatusNoContent {
		respBody = `{"id":"m-created-1"}`
	}
	w.WriteHeader(status)
	// A 204 must have no body; net/http drops one and logs, so do not write it.
	if status != http.StatusNoContent {
		_, _ = io.WriteString(w, respBody)
	}
}

func (s *restServer) only(t *testing.T) restCall {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.calls) != 1 {
		t.Fatalf("the server received %d requests, want exactly 1", len(s.calls))
	}
	return s.calls[0]
}

// newTestClient builds the connector's request-time client over a test server,
// through the same seam production uses: newClient, not a literal.
func newTestClient(t *testing.T, h http.Handler) *client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	// srv.Client() replaces the default 20s-timeout transport; srv.URL works
	// because newClient trims the trailing "/" off BaseURL.
	return newClient(Config{
		BaseURL:    srv.URL,
		HTTPClient: srv.Client(),
		Token:      StaticToken{Ref: "DISCORD_BOT_TOKEN", Env: func(string) string { return "tok" }},
	})
}

func decodeBody(t *testing.T, s string) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("the request body %q is not a JSON object: %v", s, err)
	}
	return v
}

// wantEmptyParseList asserts allowed_mentions is present with an EMPTY parse
// array — not absent, and not null: null means "use Discord's defaults", which
// re-enables the @everyone and role pings the model could paste into content.
func wantEmptyParseList(t *testing.T, body map[string]any, raw string) {
	t.Helper()
	am, ok := body["allowed_mentions"].(map[string]any)
	if !ok {
		t.Fatalf("allowed_mentions = %#v, want an object", body["allowed_mentions"])
	}
	parse, ok := am["parse"].([]any)
	if !ok {
		t.Fatalf("allowed_mentions.parse = %#v, want an empty array (null would restore the default pings)", am["parse"])
	}
	if len(parse) != 0 {
		t.Errorf("allowed_mentions.parse = %v, want empty", parse)
	}
	if !strings.Contains(raw, `"parse":[]`) {
		t.Errorf("the marshalled body %q does not carry an empty parse array", raw)
	}
}

func resultField(t *testing.T, got, name string) any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("the tool result %q is not JSON: %v", got, err)
	}
	return out[name]
}

func TestDiscordClientSendPostsTheExpectedRequest(t *testing.T) {
	srv := &restServer{}
	c := newTestClient(t, srv)

	got, err := c.send(context.Background(), map[string]any{"channel": "c/1", "content": "hello"})
	if err != nil {
		t.Fatalf("send: %v", err)
	}

	call := srv.only(t)
	if call.method != http.MethodPost {
		t.Errorf("method = %s, want POST", call.method)
	}
	// client.go builds the path with url.PathEscape, so the RAW target is the
	// only place the escaping survives: r.URL.Path would come back unescaped.
	if want := "/channels/c%2F1/messages"; call.uri != want {
		t.Errorf("request target = %q, want %q (the channel id must be path-escaped)", call.uri, want)
	}
	if got := call.header.Get("Authorization"); got != "Bot tok" {
		t.Errorf("Authorization = %q, want %q", got, "Bot tok")
	}
	if got := call.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := call.header.Get("Accept"); got != "application/json" {
		t.Errorf("Accept = %q, want application/json", got)
	}
	if got := call.header.Get("User-Agent"); got != "opennavi" {
		t.Errorf("User-Agent = %q, want opennavi", got)
	}

	body := decodeBody(t, call.body)
	if body["content"] != "hello" {
		t.Errorf("content = %v, want hello", body["content"])
	}
	if len(body) != 2 {
		t.Errorf("the payload carries %d keys (%v), want exactly content and allowed_mentions", len(body), body)
	}
	wantEmptyParseList(t, body, call.body)

	if id := resultField(t, got, "message_id"); id != "m-created-1" {
		t.Errorf("message_id = %v, want the created id read from the response", id)
	}
	if sent := resultField(t, got, "sent"); sent != true {
		t.Errorf("sent = %v, want true", sent)
	}
	if ch := resultField(t, got, "channel"); ch != "c/1" {
		t.Errorf("channel = %v, want c/1", ch)
	}
}

func TestDiscordClientReplyPostsAReferenceToTheMessage(t *testing.T) {
	srv := &restServer{}
	c := newTestClient(t, srv)

	got, err := c.reply(context.Background(), map[string]any{"channel": "c1", "content": "hi", "message_id": "m/2"})
	if err != nil {
		t.Fatalf("reply: %v", err)
	}

	call := srv.only(t)
	if call.method != http.MethodPost {
		t.Errorf("method = %s, want POST", call.method)
	}
	if want := "/channels/c1/messages"; call.uri != want {
		t.Errorf("request target = %q, want %q", call.uri, want)
	}
	body := decodeBody(t, call.body)
	ref, ok := body["message_reference"].(map[string]any)
	if !ok {
		t.Fatalf("message_reference = %#v, want an object", body["message_reference"])
	}
	if ref["message_id"] != "m/2" {
		t.Errorf("message_reference.message_id = %v, want m/2", ref["message_id"])
	}
	wantEmptyParseList(t, body, call.body)

	if got := resultField(t, got, "replied_to"); got != "m/2" {
		t.Errorf("replied_to = %v, want m/2", got)
	}
	if got := resultField(t, got, "message_id"); got != "m-created-1" {
		t.Errorf("message_id = %v, want the created id", got)
	}
}

func TestDiscordClientReactUsesPutAndTreatsAnEmpty204AsSuccess(t *testing.T) {
	// Discord answers a reaction with 204 and NO body; a client that required a
	// body, or a 200 specifically, would fail every successful reaction.
	srv := &restServer{status: http.StatusNoContent}
	c := newTestClient(t, srv)

	got, err := c.react(context.Background(), map[string]any{"channel": "c/1", "message_id": "m/2", "emoji": "🎉"})
	if err != nil {
		t.Fatalf("react: %v", err)
	}

	call := srv.only(t)
	if call.method != http.MethodPut {
		t.Errorf("method = %s, want PUT", call.method)
	}
	want := "/channels/c%2F1/messages/m%2F2/reactions/%F0%9F%8E%89/@me"
	if call.uri != want {
		t.Errorf("request target = %q, want %q (channel, message id and emoji all path-escaped)", call.uri, want)
	}
	if call.body != "" {
		t.Errorf("body = %q, want empty: a reaction has no payload", call.body)
	}
	if got := call.header.Get("Content-Type"); got != "" {
		t.Errorf("Content-Type = %q, want none when there is no payload", got)
	}
	if got := call.header.Get("Authorization"); got != "Bot tok" {
		t.Errorf("Authorization = %q, want %q", got, "Bot tok")
	}
	if got := resultField(t, got, "reacted"); got != "🎉" {
		t.Errorf("reacted = %v, want the emoji", got)
	}
}

func TestDiscordClientNon2xxIsAnErrorNamingTheStatusAndBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   []string
	}{
		{"403 forbidden", http.StatusForbidden, `{"message":"Missing Permissions","code":50013}`,
			[]string{"http 403", "Missing Permissions"}},
		{"429 rate limited", http.StatusTooManyRequests, `{"message":"You are being rate limited.","retry_after":1.5}`,
			[]string{"http 429", "You are being rate limited."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &restServer{status: tc.status, body: tc.body}
			c := newTestClient(t, srv)

			got, err := c.send(context.Background(), map[string]any{"channel": "c1", "content": "hello"})
			if err == nil {
				t.Fatalf("send returned no error for http %d", tc.status)
			}
			// No silent success: a caller that ignored the error must not be
			// handed a result that looks like a posted message.
			if got != "" {
				t.Errorf("result = %q, want empty on failure", got)
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not name %q", err.Error(), want)
				}
			}
			if !strings.Contains(err.Error(), "discord: send:") {
				t.Errorf("error %q does not name the operation", err.Error())
			}
		})
	}
}

func TestDiscordClientToleratesAGarbageCreatedMessageBody(t *testing.T) {
	// The message WAS created; failing the call over an unreadable id would
	// invite the caller to post it a second time. So the id is best-effort and
	// its absence is deliberate, not an error.
	for _, tc := range []struct{ name, body string }{
		{"not json at all", `not-json`},
		{"an object with a blank id", `{"id":"   "}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &restServer{body: tc.body}
			c := newTestClient(t, srv)

			got, err := c.send(context.Background(), map[string]any{"channel": "c1", "content": "hello"})
			if err != nil {
				t.Fatalf("send: %v (an unread id must not fail the call)", err)
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(got), &out); err != nil {
				t.Fatalf("the tool result %q is not JSON: %v", got, err)
			}
			if out["sent"] != true {
				t.Errorf("sent = %v, want true", out["sent"])
			}
			if _, present := out["message_id"]; present {
				t.Errorf("message_id = %v, want the key omitted when the id cannot be read", out["message_id"])
			}
		})
	}
}

// TestDiscordGatewayIdentifySendsTheRawTokenNotTheRESTPrefix pins the split
// between the two places a token is presented. The REST client writes
// `Bot <token>` in Authorization (asserted above); IDENTIFY's JSON "token"
// field carries the RAW token, and a "Bot " there is rejected by the gateway.
func TestDiscordGatewayIdentifySendsTheRawTokenNotTheRESTPrefix(t *testing.T) {
	gw := newFakeGateway(frameHello, frameReady)
	gatewayTestConnector(t, gw, roomSubscription())

	var identify map[string]any
	waitFor(t, "the IDENTIFY frame", func() bool {
		for _, f := range gw.sentFrames() {
			if f["op"] == float64(opIdentify) {
				identify = f
				return true
			}
		}
		return false
	})
	d, ok := identify["d"].(map[string]any)
	if !ok {
		t.Fatalf("IDENTIFY d = %#v, want an object", identify["d"])
	}
	if got := d["token"]; got != "bot-token" {
		t.Errorf("IDENTIFY token = %v, want the raw token %q (\"Bot \" belongs only in the REST Authorization header)", got, "bot-token")
	}
	// Belt and braces: no frame may ever carry the prefixed form.
	for _, f := range gw.sentFrames() {
		if strings.Contains(strings.Join([]string{toString(f["d"])}, " "), "Bot bot-token") {
			t.Errorf("frame %v carries the REST prefix on the gateway", f)
		}
	}
}

// toString renders any JSON-decoded value for the substring check above.
func toString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}
