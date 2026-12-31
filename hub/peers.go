package hub

import (
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// Peer kinds (ADR 0058 decision 5; UX doc "Peers — navis and relays, all
// dialed"). A `navi` is a gateway endpoint dialed directly; a `relay` is a p2p
// discovery source whose answer adds the navis it lists. `kind` defaults to
// `navi`, so an entry that names only a url is a navi.
const (
	KindNavi  = "navi"
	KindRelay = "relay"
)

// Wildcard is the scope query that asks a relay for everything the calling
// principal may see (ADR 0058 decision 5). It is a QUERY value, never a
// declared namespace — ValidateScope refuses it on a peer declaration.
const Wildcard = "*"

// Credential is a peer's credential REFERENCE (ADR 0008): never a key or a
// token. One of two shapes:
//
//   - a signed request: principal + key (path to the private key PEM) +
//     key_id;
//   - a bearer token: token_env (the name of an environment variable read at
//     attach time).
//
// An absent credential means the client presents nothing — a development
// gateway accepts it, a fail-closed gateway refuses it.
type Credential struct {
	Principal string `yaml:"principal,omitempty"`
	Key       string `yaml:"key,omitempty"`
	KeyID     string `yaml:"key_id,omitempty"`
	TokenEnv  string `yaml:"token_env,omitempty"`
}

// Peer is one configured peer the hub dials: a navi or a relay.
type Peer struct {
	// Name is the peer's label — what every screen prints, and the key
	// `--peer` and `favourites` refer to. Required and unique.
	Name string `yaml:"name"`
	// URL is the endpoint. A bare host:port is normalised to http:// on load,
	// the same rule the CLI applies to --url.
	URL string `yaml:"url"`
	// Kind is "navi" (default) or "relay".
	Kind string `yaml:"kind,omitempty"`
	// Via names the DECLARED upstream relay entry to reach this relay THROUGH
	// (ADR 0075 D3), for a relay that is only reachable behind another one.
	// It is a peer NAME, never an address, so a hop is always through a relay
	// the operator declared — the same DECLARED RELAYS ONLY rule the querier
	// keeps (ADR 0042 decisions 2-3). Only a `kind: relay` entry may carry one
	// (a navi is not hopped), and the chain is validated at load: the named
	// entry must exist, be a relay, and form no cycle.
	//
	// It is deliberately NOT PeerState.Via, which is provenance ("local", or
	// "relay:<name>" for a discovered navi): this one is a DECLARATION the
	// operator wrote, and overloading the provenance field would make the two
	// indistinguishable on a row that has both.
	Via string `yaml:"via,omitempty"`
	// Scopes names the namespaces to ask a relay about (ADR 0042 decision 6).
	// `*` (or an omitted list) asks for everything the calling principal may
	// see; on a navi entry scopes are declared namespaces (ValidateScope).
	Scopes []string `yaml:"scopes,omitempty"`
	// Credential is the optional credential reference for this peer.
	Credential *Credential `yaml:"credential,omitempty"`
}

// IsRelay reports whether the entry is a relay peer.
func (p Peer) IsRelay() bool { return p.Kind == KindRelay }

// IsChained reports whether the entry is a relay reached through another
// declared relay (ADR 0075 D3).
func (p Peer) IsChained() bool { return p.IsRelay() && p.Via != "" }

// PeersFile is the peers.yaml document: one list, every entry a configured
// peer the hub dials. The hub READS this file; it never rewrites it (settings'
// `peers` row opens it in $EDITOR).
type PeersFile struct {
	Peers []Peer `yaml:"peers"`
}

// LoadPeers reads and validates the peer list at path. A missing file is an
// empty peer list, not an error — a hub with no configured peers says so on the
// navis tab rather than refusing to start. A malformed or invalid file is a
// clear error naming the peer.
func LoadPeers(path string) (*PeersFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &PeersFile{}, nil
		}
		return nil, fmt.Errorf("hub: read peers %s: %w", path, err)
	}
	var f PeersFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("hub: parse peers %s: %w", path, err)
	}
	if err := f.Validate(); err != nil {
		return nil, fmt.Errorf("hub: peers %s: %w", path, err)
	}
	return &f, nil
}

// Validate checks every peer: a non-empty name, a unique name, a non-empty url,
// a kind of navi or relay, a credential shape that is one of the two supported
// shapes (a principal+key+key_id signer, or a token_env bearer), and scopes
// that are either the wildcard query or declared namespaces.
func (f *PeersFile) Validate() error {
	seen := make(map[string]bool, len(f.Peers))
	for i := range f.Peers {
		p := &f.Peers[i]
		if err := p.normalise(); err != nil {
			return err
		}
		if p.Name == "" {
			return fmt.Errorf("peer %d: name is required", i+1)
		}
		if seen[p.Name] {
			return fmt.Errorf("peer %q: duplicate name", p.Name)
		}
		seen[p.Name] = true
		if p.URL == "" {
			return fmt.Errorf("peer %q: url is required", p.Name)
		}
		if p.Kind != KindNavi && p.Kind != KindRelay {
			return fmt.Errorf("peer %q: kind %q is not %q or %q", p.Name, p.Kind, KindNavi, KindRelay)
		}
		if err := p.Credential.validate(); err != nil {
			return fmt.Errorf("peer %q: %w", p.Name, err)
		}
		if p.Via != "" && !p.IsRelay() {
			return fmt.Errorf("peer %q: via is only for a relay entry (a navi is not reached through a relay hop)", p.Name)
		}
		for _, s := range p.Scopes {
			if strings.TrimSpace(s) == Wildcard {
				continue
			}
			if err := validateScope(s); err != nil {
				return fmt.Errorf("peer %q: scope: %w", p.Name, err)
			}
		}
	}
	return f.validateChains()
}

// validateChains checks every `via:` declaration as a whole (ADR 0075 D3): the
// named entry must exist and be a relay, and following the chain must not
// cycle. It is a separate pass because it is a statement about the LIST, not
// about one entry — and it is fail-closed at load, so an operator's typo is a
// startup error naming the peer rather than a relay the hub silently never
// asks.
func (f *PeersFile) validateChains() error {
	byName := make(map[string]Peer, len(f.Peers))
	for _, p := range f.Peers {
		byName[p.Name] = p
	}
	for _, p := range f.Peers {
		if p.Via == "" {
			continue
		}
		if p.Via == p.Name {
			return fmt.Errorf("peer %q: via names itself", p.Name)
		}
		up, ok := byName[p.Via]
		if !ok {
			return fmt.Errorf("peer %q: via names %q, which is not a declared peer", p.Name, p.Via)
		}
		if !up.IsRelay() {
			return fmt.Errorf("peer %q: via names %q, which is a %s entry, not a relay", p.Name, p.Via, up.Kind)
		}
		// Walk the chain from this entry; a repeat is a cycle.
		seen := map[string]bool{p.Name: true}
		for cur := p.Via; cur != ""; {
			if seen[cur] {
				return fmt.Errorf("peer %q: via chain cycles through %q", p.Name, cur)
			}
			seen[cur] = true
			cur = byName[cur].Via
		}
	}
	return nil
}

// RelayDialURL is the address the hub DIALS a relay entry at (ADR 0075 D3).
// For a plain relay it is the entry's own url. For a CHAINED relay it is the
// entry's url reached THROUGH the declared upstream: the upstream relay's
// multiaddress, then `/p2p-circuit`, then the downstream relay's own
// `/p2p/<id>` suffix. That is the standard circuit-v2 address form, and the
// hub needs no new dial code for it — `peer.AddrInfoFromP2pAddr` splits the
// LAST `/p2p` component, so the transport half is the upstream's address plus
// the circuit hop and the ID is the downstream relay's.
//
// A chain that cannot be resolved (an unknown or non-relay `via`, or an url
// with no `/p2p/<id>` suffix) falls back to the entry's own url: load
// validation has already refused that declaration, so this is the shape a
// PeersFile built by hand in a test may hold, and the honest answer there is
// the address the operator wrote rather than a mangled one.
func (f *PeersFile) RelayDialURL(p Peer) string {
	if !p.IsChained() {
		return p.URL
	}
	var up *Peer
	for i := range f.Peers {
		if f.Peers[i].Name == p.Via {
			up = &f.Peers[i]
			break
		}
	}
	if up == nil || !up.IsRelay() {
		return p.URL
	}
	target := p2pSuffix(p.URL)
	if target == "" {
		return p.URL
	}
	return strings.TrimRight(up.URL, "/") + "/p2p-circuit" + target
}

// p2pSuffix returns the trailing `/p2p/<id>` of a multiaddress, or "" when
// there is none — the half of a downstream relay's address a circuit hop
// needs.
func p2pSuffix(addr string) string {
	i := strings.LastIndex(addr, "/p2p/")
	if i < 0 {
		return ""
	}
	return addr[i:]
}

// normalise fills defaults a loaded entry may omit: kind defaults to navi, url
// is trimmed and bare host:port gets an http:// scheme, name is trimmed.
//
// The SCHEME rule applies to a NAVI entry only. A relay entry's url is a
// libp2p multiaddress (`/ip4/.../tcp/7300/p2p/<id>`), which the hub DIALS as a
// libp2p peer rather than fetching over HTTP (NAVI-752), so prepending a
// scheme would mangle it into something no host can parse. Trailing slashes are
// trimmed for both kinds: a multiaddress never ends in one, and a hand-written
// http url may.
func (p *Peer) normalise() error {
	p.Name = strings.TrimSpace(p.Name)
	p.URL = strings.TrimSpace(p.URL)
	p.Via = strings.TrimSpace(p.Via)
	if p.Kind == "" {
		p.Kind = KindNavi
	}
	p.Kind = strings.ToLower(strings.TrimSpace(p.Kind))
	if p.Kind == KindNavi && p.URL != "" &&
		!strings.HasPrefix(p.URL, "http://") && !strings.HasPrefix(p.URL, "https://") {
		p.URL = "http://" + p.URL
	}
	p.URL = strings.TrimRight(p.URL, "/")
	if p.Credential != nil {
		p.Credential.Principal = strings.TrimSpace(p.Credential.Principal)
		p.Credential.Key = strings.TrimSpace(p.Credential.Key)
		p.Credential.KeyID = strings.TrimSpace(p.Credential.KeyID)
		p.Credential.TokenEnv = strings.TrimSpace(p.Credential.TokenEnv)
	}
	for i, s := range p.Scopes {
		p.Scopes[i] = strings.TrimSpace(s)
	}
	return nil
}

// validate reports whether the credential reference is one of the supported
// shapes. An absent credential is valid (the client presents nothing); a
// partial one is refused loudly so a typo does not silently drop the
// credential.
func (c *Credential) validate() error {
	if c == nil {
		return nil
	}
	signed := c.Principal != "" || c.Key != "" || c.KeyID != ""
	bearer := c.TokenEnv != ""
	switch {
	case signed && bearer:
		return fmt.Errorf("credential: use either principal+key+key_id or token_env, not both")
	case bearer:
		return nil
	case signed:
		if c.Principal == "" {
			return fmt.Errorf("credential: principal is required with a key")
		}
		if c.Key == "" {
			return fmt.Errorf("credential: key is required with a principal")
		}
		if c.KeyID == "" {
			return fmt.Errorf("credential: key_id is required with a principal")
		}
		return nil
	default:
		return fmt.Errorf("credential: empty (omit it, or declare principal+key+key_id or token_env)")
	}
}

// validateScope checks a declared namespace the way navi.ValidateScope does
// (one or more non-empty slash-separated segments; `*` is refused there — a
// relay entry's `*` is a query, handled by the caller). Kept local so the hub
// package stays importable without the navi runtime.
func validateScope(scope string) error {
	s := strings.TrimSpace(scope)
	if s == "" {
		return fmt.Errorf("scope is empty")
	}
	if s == Wildcard {
		return fmt.Errorf("scope %q is a wildcard, not a declared namespace", s)
	}
	for _, seg := range strings.Split(s, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			return fmt.Errorf("scope %q has an empty segment", s)
		}
		if seg == Wildcard {
			return fmt.Errorf("scope %q has a wildcard segment", s)
		}
	}
	return nil
}
