// Webhook ingress routing (ADR 0024 decisions 3, 6, 7). This file is the
// DECLARED side of the webhook half: the routing table the relay loads at
// startup, its validation, and the lookup that maps an inbound request to the
// navi that owns it.
//
// The table is declared at deploy time (decision 6) — a navi cannot register
// itself or a route the deployment did not declare — and it keeps the webhook
// address space separate from the peer address space (decision 7): a webhook
// destination is provider + navi, never a navi principal. Adding a provider or
// a navi is one table entry, not a new deployment (decision 3), so the table is
// small (single digits) and a linear match is the right shape.
package relay

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// MaxWebhookBody bounds a forwarded webhook body. It mirrors the navi-side
// connector bound (connector/github's maxWebhookBody, 1 MiB, ADR 0029 decision
// 7): the relay reads the raw body whole and bounded before forwarding, and
// refuses a body over the bound with 413 rather than streaming it through. The
// navi re-bounds on its own side; this is the fleet edge's ceiling.
const MaxWebhookBody = 1 << 20 // 1 MiB

// DefaultWebhookRate is the per-route sustained delivery rate the relay enforces
// at the fleet edge when the table names none (ADR 0029 decision 12: rate
// limiting is layered — the relay sheds at the edge, the navi enforces its own).
// Deliberately generous: the relay exists so navis need not be public.
const DefaultWebhookRate = 20.0 // deliveries per second, sustained

// DefaultWebhookBurst is the token-bucket burst for DefaultWebhookRate.
const DefaultWebhookBurst = 40

// WebhookConfig is the webhook half of the routing table: the HTTP ingress bind
// address and the declared routes. It is what the YAML file holds under the
// top-level `webhooks` key.
type WebhookConfig struct {
	// Listen is the HTTP ingress bind address (e.g. ":8080"). Empty disables
	// the webhook ingress — the relay then serves only the peer protocols.
	Listen string `yaml:"listen"`
	// Routes are the declared provider+navi destinations.
	Routes []WebhookRoute `yaml:"routes"`
}

// WebhookRoute is one declared destination (ADR 0024 decision 3): the external
// match (provider + navi, by path or host) and where it forwards to.
//
// A route names provider AND navi, never a navi principal, which is what keeps
// the webhook address space separate from the peer address space (decision 7):
// a webhook path can never name a peer, and a peer address can never collide
// with a provider route.
type WebhookRoute struct {
	// Provider is the provider vocabulary this destination serves ("github"
	// now; "forgejo", "discord" later). It is a label for the operator and for
	// diagnostics; the relay itself stays provider-agnostic and never keys
	// behavior on it.
	Provider string `yaml:"provider"`
	// Navi is the navi that owns the destination.
	Navi string `yaml:"navi"`
	// Path is the external request path (e.g. "/webhooks/github/bastilli").
	// Exactly one of Path or Host is required.
	Path string `yaml:"path"`
	// Host is the external request host (e.g.
	// "bastilli.webhooks.flintwillow.software"). Exactly one of Path or Host is
	// required.
	Host string `yaml:"host"`
	// Upstream is the navi's webhook listener base URL (e.g.
	// "http://bastilli.navi.svc.cluster.local:8081"). The relay joins this with
	// the declared Route to form the forwarded request URL.
	Upstream string `yaml:"upstream"`
	// Route is the navi's INTERNAL router path to rewrite the forwarded request
	// to (e.g. "/github", the connector's declared route — github's
	// DefaultWebhookRoute). ADR 0029 decision 11 makes a relay-forwarded post
	// indistinguishable from a direct one, so the relay MUST present the
	// connector's own route, not the external path. It is routing metadata, not
	// payload inspection: the relay still forwards the body verbatim.
	Route string `yaml:"route"`
	// Rate is the per-route sustained rate in deliveries per second. Zero uses
	// DefaultWebhookRate.
	Rate float64 `yaml:"rate"`
	// Burst is the per-route token-bucket burst. Zero uses DefaultWebhookBurst.
	Burst int `yaml:"burst"`
}

// LoadWebhookConfig reads and validates a routing table from a YAML file. A
// missing file is an error: the table is declared at deploy time (decision 6),
// so a relay told to serve webhooks with no declaration is a misconfiguration,
// not an empty fleet.
func LoadWebhookConfig(path string) (WebhookConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return WebhookConfig{}, fmt.Errorf("relay: read routing table %s: %w", path, err)
	}
	var doc struct {
		Webhooks WebhookConfig `yaml:"webhooks"`
	}
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true) // a typo'd key is a startup failure, not a silent default
	if err := dec.Decode(&doc); err != nil {
		return WebhookConfig{}, fmt.Errorf("relay: parse routing table %s: %w", path, err)
	}
	cfg := doc.Webhooks
	if err := cfg.Validate(); err != nil {
		return WebhookConfig{}, fmt.Errorf("relay: routing table %s: %w", path, err)
	}
	return cfg, nil
}

// Validate checks a webhook configuration as a whole: each route on its own,
// and the table's invariants — a unique (provider, navi), and no two routes
// matching the same external destination. It is exported so a test, or a
// deploy-time check, can validate a table before the relay serves it.
func (c WebhookConfig) Validate() error {
	if strings.TrimSpace(c.Listen) == "" && len(c.Routes) > 0 {
		return errors.New("routes are declared but no listen address is set (set webhooks.listen)")
	}
	seenDest := map[string]string{}  // the external match -> the route that claimed it
	seenOwner := map[string]string{} // provider+navi -> the route that claimed it
	for i, r := range c.Routes {
		if err := r.validate(); err != nil {
			return fmt.Errorf("route %d (%s/%s): %w", i, r.Provider, r.Navi, err)
		}
		owner := r.Provider + "/" + r.Navi
		if prev, dup := seenOwner[owner]; dup {
			return fmt.Errorf("route %d: provider+navi %q is declared twice (also %s)", i, owner, prev)
		}
		seenOwner[owner] = fmt.Sprintf("route %d", i)
		dest := r.matchKey()
		if prev, dup := seenDest[dest]; dup {
			return fmt.Errorf("route %d: destination %q is already claimed by %s", i, dest, prev)
		}
		seenDest[dest] = fmt.Sprintf("route %d", i)
	}
	return nil
}

// validate checks one route's own fields.
func (r WebhookRoute) validate() error {
	if strings.TrimSpace(r.Provider) == "" {
		return errors.New("provider is required")
	}
	if strings.TrimSpace(r.Navi) == "" {
		return errors.New("navi is required")
	}
	hasPath := strings.TrimSpace(r.Path) != ""
	hasHost := strings.TrimSpace(r.Host) != ""
	switch {
	case hasPath && hasHost:
		return errors.New("declare either path or host, not both")
	case !hasPath && !hasHost:
		return errors.New("declare a path or a host")
	}
	if hasPath {
		p := strings.TrimSpace(r.Path)
		if !strings.HasPrefix(p, "/") {
			return fmt.Errorf("path %q must be rooted (start with /)", r.Path)
		}
		if strings.ContainsAny(p, "?#") {
			return fmt.Errorf("path %q must not carry a query or fragment", r.Path)
		}
	}
	if strings.TrimSpace(r.Upstream) == "" {
		return errors.New("upstream is required")
	}
	u, err := url.Parse(strings.TrimSpace(r.Upstream))
	if err != nil {
		return fmt.Errorf("upstream %q is not a URL: %w", r.Upstream, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("upstream %q must be an http or https URL", r.Upstream)
	}
	if u.Host == "" {
		return fmt.Errorf("upstream %q must name a host", r.Upstream)
	}
	if err := validNaviRoute(r.Route); err != nil {
		return fmt.Errorf("route: %w", err)
	}
	if r.Rate < 0 {
		return fmt.Errorf("rate %v must not be negative", r.Rate)
	}
	if r.Burst < 0 {
		return fmt.Errorf("burst %d must not be negative", r.Burst)
	}
	return nil
}

// validNaviRoute mirrors connector.Route's rule (the navi-side router's rule,
// ADR 0029 decision 2): a non-empty, rooted path with no query or fragment.
// The relay restates it here rather than importing the connector package so the
// relay's contract stays stdlib + yaml (ADR 0041): the rule is the navi's, and
// the relay only needs to declare a route that will satisfy it.
func validNaviRoute(route string) error {
	p := strings.TrimSpace(route)
	if p == "" {
		return errors.New("the navi's internal route is required (e.g. \"/github\")")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("the navi's internal route %q must be rooted (start with /)", route)
	}
	if strings.ContainsAny(p, "?#") {
		return fmt.Errorf("the navi's internal route %q must not carry a query or fragment", route)
	}
	return nil
}

// matchKey is the route's external destination, canonicalized for the
// duplicate check and the lookup. A path route keys on "path:<p>"; a host route
// keys on "host:<h>" (lowercased, no port).
func (r WebhookRoute) matchKey() string {
	if strings.TrimSpace(r.Path) != "" {
		return "path:" + strings.TrimSpace(r.Path)
	}
	return "host:" + normalizeHost(r.Host)
}

// routeRate is the route's effective sustained rate.
func (r WebhookRoute) routeRate() float64 {
	if r.Rate > 0 {
		return r.Rate
	}
	return DefaultWebhookRate
}

// routeBurst is the route's effective token-bucket burst.
func (r WebhookRoute) routeBurst() int {
	if r.Burst > 0 {
		return r.Burst
	}
	return DefaultWebhookBurst
}

// routeUpstreamURL is the parsed, validated upstream base URL. validate has
// already checked it, so the error here is defensive.
func (r WebhookRoute) routeUpstreamURL() (*url.URL, error) {
	return url.Parse(strings.TrimSpace(r.Upstream))
}

// normalizeHost lowercases a host and drops a port, so a host route matches an
// inbound request whatever the Host header's case or port.
func normalizeHost(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if i := strings.LastIndex(h, ":"); i >= 0 {
		// Keep IPv6 brackets intact: [::1]:8080 -> [::1].
		if !strings.Contains(h[i:], "]") {
			h = h[:i]
		}
	}
	return h
}

// LookupWebhook resolves an inbound request to its route: a host match first (a
// host route is the more specific claim — a navi named by hostname owns
// everything sent to it), then an exact path match. It returns the route and
// true, or the zero route and false when nothing is declared for the request
// (the caller answers 404).
func (c WebhookConfig) LookupWebhook(host, path string) (WebhookRoute, bool) {
	if h := normalizeHost(host); h != "" {
		for _, r := range c.Routes {
			if strings.TrimSpace(r.Host) != "" && normalizeHost(r.Host) == h {
				return r, true
			}
		}
	}
	if p := strings.TrimSpace(path); p != "" {
		for _, r := range c.Routes {
			if strings.TrimSpace(r.Path) != "" && strings.TrimSpace(r.Path) == p {
				return r, true
			}
		}
	}
	return WebhookRoute{}, false
}
