package relay

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// captured records what an upstream (the navi's webhook listener) received.
type captured struct {
	mu     sync.Mutex
	method string
	path   string
	host   string
	body   []byte
	header http.Header
}

func (c *captured) record(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.method = r.Method
	c.path = r.URL.Path
	c.host = r.Host
	c.header = r.Header.Clone()
	b, _ := io.ReadAll(r.Body)
	c.body = b
}

func (c *captured) get() captured {
	c.mu.Lock()
	defer c.mu.Unlock()
	return captured{method: c.method, path: c.path, host: c.host, body: c.body, header: c.header}
}

// newIngressFor builds an ingress serving one path route whose upstream is the
// given test server, and returns it with its own bound test server.
func newIngressFor(t *testing.T, upstream string, mutate func(*WebhookRoute)) (*httptest.Server, *WebhookIngress) {
	t.Helper()
	route := WebhookRoute{
		Provider: "github",
		Navi:     "bastilli",
		Path:     "/webhooks/github/bastilli",
		Upstream: upstream,
		Route:    "/github",
	}
	if mutate != nil {
		mutate(&route)
	}
	cfg := WebhookConfig{Listen: ":0", Routes: []WebhookRoute{route}}
	ing := NewWebhookIngress(cfg)
	srv := httptest.NewServer(ing)
	t.Cleanup(srv.Close)
	return srv, ing
}

func TestIngressForwardsRawBodyHeadersAndRewrittenPath(t *testing.T) {
	up := &captured{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.Header().Set("X-Navi-Handled", "yes")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	srv, _ := newIngressFor(t, upstream.URL, nil)

	// A body with bytes that a JSON re-serialize would change, plus a GitHub
	// signature header. The relay must forward both VERBATIM.
	rawBody := "{\n  \"action\":\"opened\",  \"n\":  1  \n}\n"
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/github/bastilli", strings.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	req.Header.Set("X-GitHub-Delivery", "abc-123")
	req.Header.Set("X-GitHub-Event", "issues")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	// The navi's status and body come back unchanged (no synthesized 2xx).
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status = %d, want 202 (the navi's own)", resp.StatusCode)
	}
	if string(respBody) != `{"ok":true}` {
		t.Fatalf("response body = %q", respBody)
	}
	if resp.Header.Get("X-Navi-Handled") != "yes" {
		t.Fatalf("navi response header not passed back: %v", resp.Header)
	}

	got := up.get()
	if got.method != http.MethodPost {
		t.Fatalf("upstream method = %q", got.method)
	}
	// THE REWRITE: external /webhooks/github/bastilli -> navi's declared /github.
	if got.path != "/github" {
		t.Fatalf("upstream path = %q, want /github (rewritten to the connector route)", got.path)
	}
	if string(got.body) != rawBody {
		t.Fatalf("body not verbatim:\n got %q\nwant %q", got.body, rawBody)
	}
	for _, h := range []string{"X-Hub-Signature-256", "X-GitHub-Delivery", "X-GitHub-Event", "Content-Type"} {
		if got.header.Get(h) == "" {
			t.Fatalf("header %s not forwarded; headers = %v", h, got.header)
		}
	}
	if got.header.Get("X-Hub-Signature-256") != "sha256=deadbeef" {
		t.Fatalf("signature header altered: %q", got.header.Get("X-Hub-Signature-256"))
	}
}

func TestIngressDropsHopByHopHeaders(t *testing.T) {
	up := &captured{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	srv, _ := newIngressFor(t, upstream.URL, nil)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/webhooks/github/bastilli", strings.NewReader("x"))
	req.Header.Set("X-Forwarded-For", "203.0.113.7")
	req.Header.Set("X-Real-Ip", "203.0.113.7")
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("X-Keep-Me", "yes")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	got := up.get()
	if got.header.Get("X-Forwarded-For") != "" || got.header.Get("X-Real-Ip") != "" {
		t.Fatalf("proxy headers should be dropped: %v", got.header)
	}
	if got.header.Get("X-Keep-Me") != "yes" {
		t.Fatalf("ordinary header should be forwarded: %v", got.header)
	}
}

func TestIngressUnknownRouteIs404(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should not be reached for an unknown route")
	}))
	defer upstream.Close()
	srv, _ := newIngressFor(t, upstream.URL, nil)

	resp, err := http.Post(srv.URL+"/webhooks/github/nobody", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestIngressNonPostIs405(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should not be reached for a non-POST")
	}))
	defer upstream.Close()
	srv, _ := newIngressFor(t, upstream.URL, nil)

	resp, err := http.Get(srv.URL + "/webhooks/github/bastilli")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", resp.StatusCode)
	}
	if allow := resp.Header.Get("Allow"); allow != http.MethodPost {
		t.Fatalf("Allow = %q, want POST", allow)
	}
}

func TestIngressOverBoundIs413(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream should not be reached for an oversized body")
	}))
	defer upstream.Close()
	srv, _ := newIngressFor(t, upstream.URL, nil)

	big := bytes.Repeat([]byte("a"), MaxWebhookBody+10)
	resp, err := http.Post(srv.URL+"/webhooks/github/bastilli", "application/json", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
}

func TestIngressRateLimitedSheds429(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	// A route with a tiny burst so the shed is deterministic.
	srv, _ := newIngressFor(t, upstream.URL, func(r *WebhookRoute) {
		r.Rate = 0.001
		r.Burst = 2
	})

	var last int
	for i := 0; i < 4; i++ {
		resp, err := http.Post(srv.URL+"/webhooks/github/bastilli", "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		last = resp.StatusCode
		if i < 2 && resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200", i, resp.StatusCode)
		}
		if i == 3 {
			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("shed request: status = %d, want 429", resp.StatusCode)
			}
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("429 should carry Retry-After")
			}
		}
	}
	_ = last
}

func TestIngressUpstreamDownIs502(t *testing.T) {
	// Point at a server that is already closed: the relay must not synthesize a
	// 2xx.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := dead.URL
	dead.Close()

	srv, _ := newIngressFor(t, url, nil)
	resp, err := http.Post(srv.URL+"/webhooks/github/bastilli", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
}

func TestIngressHostRouteMatches(t *testing.T) {
	up := &captured{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up.record(r)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	cfg := WebhookConfig{Listen: ":0", Routes: []WebhookRoute{{
		Provider: "github",
		Navi:     "bastilli",
		Host:     "bastilli.webhooks.flintwillow.software",
		Upstream: upstream.URL,
		Route:    "/github",
	}}}
	ing := NewWebhookIngress(cfg)
	srv := httptest.NewServer(ing)
	defer srv.Close()

	// A request to the test server carries 127.0.0.1 as Host; set the header.
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/anything", strings.NewReader("hi"))
	req.Host = "bastilli.webhooks.flintwillow.software"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if got := up.get(); got.path != "/github" {
		t.Fatalf("upstream path = %q, want /github", got.path)
	}
}

func TestIngressStartWithoutListenFails(t *testing.T) {
	ing := NewWebhookIngress(WebhookConfig{})
	if err := ing.Start(); err == nil {
		t.Fatal("Start with no listen address should fail")
	}
}

func TestIngressStartStopBindsAndReleases(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	ing := NewWebhookIngress(WebhookConfig{Listen: "127.0.0.1:0", Routes: []WebhookRoute{{
		Provider: "github", Navi: "b", Path: "/x", Upstream: upstream.URL, Route: "/github",
	}}})
	if err := ing.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	if ing.BoundAddr() == "" {
		t.Fatal("BoundAddr empty after Start")
	}
	if err := ing.Stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if ing.BoundAddr() != "" {
		t.Fatal("BoundAddr not cleared after Stop")
	}
}

func TestReadBounded(t *testing.T) {
	if _, err := readBounded(strings.NewReader("hello"), 10); err != nil {
		t.Fatalf("under bound: %v", err)
	}
	if _, err := readBounded(strings.NewReader("hello world"), 5); err != errBodyTooLarge {
		t.Fatalf("over bound: err = %v, want errBodyTooLarge", err)
	}
}

func TestTokenBucketRefills(t *testing.T) {
	b := &tokenBucket{tokens: 1, last: time.Unix(0, 0), rate: 1, burst: 1}
	if !b.allow(time.Unix(0, 0)) {
		t.Fatal("first request should be allowed")
	}
	if b.allow(time.Unix(0, 0)) {
		t.Fatal("second request in the same instant should be shed")
	}
	if !b.allow(time.Unix(2, 0)) {
		t.Fatal("after refill the request should be allowed")
	}
}

func TestJoinURLPath(t *testing.T) {
	cases := []struct{ base, route, want string }{
		{"", "/github", "/github"},
		{"/prefix", "/github", "/prefix/github"},
		{"/prefix/", "/github", "/prefix/github"},
	}
	for _, c := range cases {
		if got := joinURLPath(c.base, c.route); got != c.want {
			t.Errorf("joinURLPath(%q,%q) = %q, want %q", c.base, c.route, got, c.want)
		}
	}
}
