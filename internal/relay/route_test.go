package relay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validPathRoute() WebhookRoute {
	return WebhookRoute{
		Provider: "github",
		Navi:     "bastilli",
		Path:     "/webhooks/github/bastilli",
		Upstream: "http://bastilli.navi.svc.cluster.local:8081",
		Route:    "/github",
	}
}

func validHostRoute() WebhookRoute {
	return WebhookRoute{
		Provider: "github",
		Navi:     "bastilli",
		Host:     "bastilli.webhooks.flintwillow.software",
		Upstream: "http://bastilli.navi.svc.cluster.local:8081",
		Route:    "/github",
	}
}

func TestWebhookRouteValidate(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(*WebhookRoute)
		wantErr string
	}{
		{"valid path", func(*WebhookRoute) {}, ""},
		{"valid host", func(r *WebhookRoute) { *r = validHostRoute() }, ""},
		{"no provider", func(r *WebhookRoute) { r.Provider = "" }, "provider is required"},
		{"no navi", func(r *WebhookRoute) { r.Navi = "" }, "navi is required"},
		{"both path and host", func(r *WebhookRoute) { r.Host = "x.example" }, "either path or host"},
		{"neither path nor host", func(r *WebhookRoute) { r.Path = "" }, "declare a path or a host"},
		{"path not rooted", func(r *WebhookRoute) { r.Path = "webhooks/github/bastilli" }, "must be rooted"},
		{"path with query", func(r *WebhookRoute) { r.Path = "/webhooks?x=1" }, "must not carry a query"},
		{"no upstream", func(r *WebhookRoute) { r.Upstream = "" }, "upstream is required"},
		{"upstream not a url", func(r *WebhookRoute) { r.Upstream = "://nope" }, "not a URL"},
		{"upstream scheme", func(r *WebhookRoute) { r.Upstream = "ftp://host" }, "http or https"},
		{"upstream no host", func(r *WebhookRoute) { r.Upstream = "http://" }, "must name a host"},
		{"route empty", func(r *WebhookRoute) { r.Route = "" }, "internal route is required"},
		{"route not rooted", func(r *WebhookRoute) { r.Route = "github" }, "must be rooted"},
		{"route with fragment", func(r *WebhookRoute) { r.Route = "/github#f" }, "must not carry a query"},
		{"negative rate", func(r *WebhookRoute) { r.Rate = -1 }, "must not be negative"},
		{"negative burst", func(r *WebhookRoute) { r.Burst = -1 }, "must not be negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validPathRoute()
			tc.mutate(&r)
			err := r.validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want no error, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestWebhookConfigValidate(t *testing.T) {
	t.Run("routes without listen", func(t *testing.T) {
		c := WebhookConfig{Routes: []WebhookRoute{validPathRoute()}}
		if err := c.Validate(); err == nil {
			t.Fatal("want error for routes with no listen address")
		}
	})
	t.Run("empty table is fine", func(t *testing.T) {
		if err := (WebhookConfig{}).Validate(); err != nil {
			t.Fatalf("empty table should validate, got %v", err)
		}
	})
	t.Run("duplicate provider+navi", func(t *testing.T) {
		c := WebhookConfig{Listen: ":8080", Routes: []WebhookRoute{
			validPathRoute(),
			{Host: "other.example", Provider: "github", Navi: "bastilli", Upstream: "http://n:8081", Route: "/github"},
		}}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "declared twice") {
			t.Fatalf("want duplicate provider+navi error, got %v", err)
		}
	})
	t.Run("duplicate destination", func(t *testing.T) {
		// Two routes with the same external path but different provider+navi.
		a := validPathRoute()
		b := validPathRoute()
		b.Navi = "other"
		c := WebhookConfig{Listen: ":8080", Routes: []WebhookRoute{a, b}}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "already claimed") {
			t.Fatalf("want duplicate destination error, got %v", err)
		}
	})
	t.Run("duplicate host destination", func(t *testing.T) {
		a := validHostRoute()
		b := validHostRoute()
		b.Provider = "forgejo"
		b.Navi = "other"
		c := WebhookConfig{Listen: ":8080", Routes: []WebhookRoute{a, b}}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "already claimed") {
			t.Fatalf("want duplicate host error, got %v", err)
		}
	})
}

func TestLoadWebhookConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "routes.yaml")
	yaml := `
webhooks:
  listen: ":8080"
  routes:
    - provider: github
      navi: bastilli
      path: /webhooks/github/bastilli
      upstream: http://bastilli.navi.svc.cluster.local:8081
      route: /github
    - provider: github
      navi: other
      host: other.webhooks.flintwillow.software
      upstream: http://other.navi.svc.cluster.local:8081
      route: /github
      rate: 5
      burst: 10
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWebhookConfig(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Listen != ":8080" {
		t.Fatalf("listen = %q", cfg.Listen)
	}
	if len(cfg.Routes) != 2 {
		t.Fatalf("routes = %d", len(cfg.Routes))
	}
	if cfg.Routes[1].Rate != 5 || cfg.Routes[1].Burst != 10 {
		t.Fatalf("rate/burst not parsed: %+v", cfg.Routes[1])
	}

	t.Run("missing file", func(t *testing.T) {
		if _, err := LoadWebhookConfig(filepath.Join(dir, "nope.yaml")); err == nil {
			t.Fatal("want error for missing file")
		}
	})
	t.Run("unknown key rejected", func(t *testing.T) {
		bad := filepath.Join(dir, "bad.yaml")
		if err := os.WriteFile(bad, []byte("webhooks:\n  listen: \":1\"\n  routez: []\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWebhookConfig(bad); err == nil {
			t.Fatal("want error for unknown key")
		}
	})
	t.Run("invalid table rejected", func(t *testing.T) {
		bad := filepath.Join(dir, "invalid.yaml")
		if err := os.WriteFile(bad, []byte("webhooks:\n  listen: \"\"\n  routes:\n    - provider: github\n      navi: b\n      path: /x\n      upstream: http://h:1\n      route: /github\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadWebhookConfig(bad); err == nil {
			t.Fatal("want error for routes with no listen")
		}
	})
}

func TestLookupWebhook(t *testing.T) {
	cfg := WebhookConfig{Listen: ":8080", Routes: []WebhookRoute{
		validPathRoute(),
		validHostRoute(),
		{Provider: "forgejo", Navi: "bastilli", Path: "/webhooks/forgejo/bastilli", Upstream: "http://b:8081", Route: "/forgejo"},
	}}

	t.Run("path match", func(t *testing.T) {
		r, ok := cfg.LookupWebhook("relay.example", "/webhooks/github/bastilli")
		if !ok || r.Provider != "github" || r.Navi != "bastilli" {
			t.Fatalf("path lookup: ok=%v route=%+v", ok, r)
		}
	})
	t.Run("host match wins over path", func(t *testing.T) {
		r, ok := cfg.LookupWebhook("bastilli.webhooks.flintwillow.software", "/webhooks/github/bastilli")
		if !ok || r.Host == "" {
			t.Fatalf("host lookup should match the host route: %+v", r)
		}
	})
	t.Run("host match ignores case and port", func(t *testing.T) {
		r, ok := cfg.LookupWebhook("BASTILLI.webhooks.flintwillow.software:443", "/")
		if !ok || r.Host == "" {
			t.Fatalf("normalized host lookup failed: ok=%v route=%+v", ok, r)
		}
	})
	t.Run("unknown path", func(t *testing.T) {
		if _, ok := cfg.LookupWebhook("relay.example", "/webhooks/github/nobody"); ok {
			t.Fatal("unknown path should not match")
		}
	})
	t.Run("unknown host and path", func(t *testing.T) {
		if _, ok := cfg.LookupWebhook("nobody.example", "/nope"); ok {
			t.Fatal("unknown destination should not match")
		}
	})
	t.Run("second provider routes independently", func(t *testing.T) {
		r, ok := cfg.LookupWebhook("", "/webhooks/forgejo/bastilli")
		if !ok || r.Provider != "forgejo" || r.Route != "/forgejo" {
			t.Fatalf("forgejo lookup: ok=%v route=%+v", ok, r)
		}
	})
}

func TestNormalizeHost(t *testing.T) {
	cases := map[string]string{
		"Example.COM":       "example.com",
		"example.com:8443":  "example.com",
		"[::1]:8080":        "[::1]",
		"  spaced.example ": "spaced.example",
	}
	for in, want := range cases {
		if got := normalizeHost(in); got != want {
			t.Errorf("normalizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}
