// Presence access validation and withholding (NAVI-752; ADR 0042 decisions
// 5, 6, 9). This file is the DECLARED side of the presence half: the
// `presence:` section of the relay's table, its validation, and the two
// questions a query asks of it — may this caller be listed to at all, and
// which of the assertions the relay holds may this answer carry.
//
// The relay is a FORWARDER, never a trust authority (ADR 0024 decision 5).
// Nothing here verifies an assertion, resolves a principal, or decides who a
// caller IS: the caller's identity is the libp2p transport's own
// (s.RemotePeer(), ADR 0031 decision 2), and the only other fact the relay
// holds is the scope list a publisher declared in the CLEAR beside its opaque
// blob. So the table is a match against labels the relay already holds — a
// label, not a rule (ADR 0042 decision 6) — and it can express exactly two
// operator choices: who may query, and which of the held assertions an answer
// may include.
//
// A declared table is OPT-IN. A relay with no `presence:` section behaves as
// it did before this table existed: no filtering, and a `*`/empty query means
// everything. A relay that declares one is fail-closed: a caller the table
// does not name is listed to nobody, and only the scopes it names are
// answerable to that caller.
//
// Withholding (ADR 0042 decision 9) is deliberately NOT an authorization
// statement: a withheld publisher is filtered out of every answer, but a
// withheld navi is not thereby unauthorized — a peer that knows its address
// from its own configuration can still reach it directly, and the design
// tolerates a relay that refuses (a refusable relay beats an unrefusable one).
package relay

import (
	"fmt"
	"os"
	"strings"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"gopkg.in/yaml.v3"
)

// PresenceConfig is the presence half of the relay's declared table: the
// callers that may query, and the publishers whose assertions are withheld.
// It is what the YAML file holds under the top-level `presence` key.
//
// An ABSENT section (Declared false) is the pre-NAVI-752 behaviour — the relay
// filters nothing. A DECLARED section is fail-closed: an allow list with no
// entry for a caller lists nothing to that caller.
type PresenceConfig struct {
	// Declared records whether the operator wrote a `presence:` section at
	// all. It is set by the loader, not read from YAML: an absent section
	// means "no filtering" while a present-but-empty one means "list to
	// nobody", and the two must not be confused.
	Declared bool `yaml:"-"`
	// Allow names the callers that may query presence, each with the scopes
	// it may be listed. An allow entry with no scopes (or with `*`) may be
	// listed everything the relay holds (minus Withhold).
	Allow []PresenceAllow `yaml:"allow"`
	// Withhold names publishers whose assertions are never listed, whatever
	// the caller (ADR 0042 decision 9). It filters answers; it does not
	// authorize anyone.
	Withhold []string `yaml:"withhold"`
	// Forward names the RELAYS whose forwarded assertions this relay accepts
	// (ADR 0075 D1, D5), each by its transport PeerID. It says whose FEED this
	// relay will hold, never who a requester IS: a forwarded blob is still
	// verified by the querier against the publisher's own pinned key.
	//
	// It is fail-closed on its own: a relay that declared no `presence:`
	// section at all accepts NO forward, because an undeclared relay must not
	// be an open sink for another relay's feed (ADR 0075 D5).
	Forward []string `yaml:"forward"`
	// Upstream names the relays this relay PUSHES the assertions it holds to
	// (ADR 0075 D1, D7), each as a libp2p multiaddress. It is the downstream
	// half of the declaration: the operator of the relay that HOLDS the
	// assertions says where they may travel, and the upstream operator says
	// separately whose feed it accepts (Forward). Neither is inferred from the
	// other, and neither is learned from discovery.
	Upstream []string `yaml:"upstream"`
}

// PresenceAllow is one declared caller of the presence surface: the caller's
// transport identity (its libp2p PeerID) and the scopes it may be listed.
//
// The caller is named by PEERID, not by principal reference: the relay is
// principal-less (ADR 0024 decision 5) and authenticates at the transport, so
// the only identity it holds is the PeerID a connection arrived under. A
// principal ref (`navi:<name>`) is refused at load rather than guessed at,
// because resolving one would require the relay to hold the very trust
// mapping it must not (ADR 0042 decision 3).
type PresenceAllow struct {
	// Peer is the caller's libp2p PeerID (the base58 form, as
	// s.Conn().RemotePeer().String() renders it).
	Peer string `yaml:"peer"`
	// Scopes are the scopes this caller may be listed. Empty, or containing
	// `*`, means every scope the relay holds (minus Withhold).
	Scopes []string `yaml:"scopes"`
}

// LoadPresenceConfig reads the `presence` section of a relay table from a YAML
// file. A missing file is an error (a relay told to filter presence with no
// declaration is a misconfiguration). The section being absent is NOT an
// error: it yields a zero PresenceConfig (Declared false), which filters
// nothing.
func LoadPresenceConfig(path string) (PresenceConfig, error) {
	_, cfg, err := LoadRelayTable(path)
	return cfg, err
}

// LoadRelayTable reads the whole relay table — the `webhooks` and `presence`
// sections — from one YAML file. The two are declared together (ADR 0024
// decision 6: a declared table, loaded at startup) so a relay's operator has
// one file to reason about, and KnownFields keeps a typo in either a startup
// failure rather than a silent default.
func LoadRelayTable(path string) (WebhookConfig, PresenceConfig, error) {
	raw, err := readTableFile(path)
	if err != nil {
		return WebhookConfig{}, PresenceConfig{}, err
	}
	var doc struct {
		Webhooks WebhookConfig `yaml:"webhooks"`
		Presence *struct {
			Allow    []PresenceAllow `yaml:"allow"`
			Withhold []string        `yaml:"withhold"`
			Forward  []string        `yaml:"forward"`
			Upstream []string        `yaml:"upstream"`
		} `yaml:"presence"`
	}
	if err := decodeKnownFields(raw, &doc); err != nil {
		return WebhookConfig{}, PresenceConfig{}, fmt.Errorf("relay: parse table %s: %w", path, err)
	}
	if err := doc.Webhooks.Validate(); err != nil {
		return WebhookConfig{}, PresenceConfig{}, fmt.Errorf("relay: table %s: %w", path, err)
	}
	presence := PresenceConfig{}
	if doc.Presence != nil {
		presence = PresenceConfig{
			Declared: true,
			Allow:    doc.Presence.Allow,
			Withhold: doc.Presence.Withhold,
			Forward:  doc.Presence.Forward,
			Upstream: doc.Presence.Upstream,
		}
	}
	if err := presence.Validate(); err != nil {
		return WebhookConfig{}, PresenceConfig{}, fmt.Errorf("relay: table %s: %w", path, err)
	}
	return doc.Webhooks, presence, nil
}

// Validate checks a presence configuration: every caller and every withheld
// publisher names a real PeerID, no caller is declared twice, and no scope
// list repeats itself. It is exported so a test, or a deploy-time check, can
// validate a table before the relay serves it.
func (c PresenceConfig) Validate() error {
	seen := map[string]bool{}
	for i, a := range c.Allow {
		peerID := strings.TrimSpace(a.Peer)
		if peerID == "" {
			return fmt.Errorf("presence.allow[%d]: peer is required", i)
		}
		if err := validPeerID(peerID); err != nil {
			return fmt.Errorf("presence.allow[%d]: %w", i, err)
		}
		if seen[peerID] {
			return fmt.Errorf("presence.allow[%d]: peer %q is declared twice", i, peerID)
		}
		seen[peerID] = true
		scopes := map[string]bool{}
		for j, s := range a.Scopes {
			s = strings.TrimSpace(s)
			if s == "" {
				return fmt.Errorf("presence.allow[%d].scopes[%d]: a scope must not be empty", i, j)
			}
			if scopes[s] {
				return fmt.Errorf("presence.allow[%d].scopes[%d]: scope %q is repeated", i, j, s)
			}
			scopes[s] = true
		}
	}
	forwarded := map[string]bool{}
	for i, f := range c.Forward {
		peerID := strings.TrimSpace(f)
		if peerID == "" {
			return fmt.Errorf("presence.forward[%d]: peer is required", i)
		}
		if err := validPeerID(peerID); err != nil {
			return fmt.Errorf("presence.forward[%d]: %w", i, err)
		}
		if forwarded[peerID] {
			return fmt.Errorf("presence.forward[%d]: peer %q is declared twice", i, peerID)
		}
		forwarded[peerID] = true
	}
	upstream := map[string]bool{}
	for i, u := range c.Upstream {
		addr := strings.TrimSpace(u)
		if addr == "" {
			return fmt.Errorf("presence.upstream[%d]: address is required", i)
		}
		if err := validRelayMultiaddr(addr); err != nil {
			return fmt.Errorf("presence.upstream[%d]: %w", i, err)
		}
		if upstream[addr] {
			return fmt.Errorf("presence.upstream[%d]: address %q is declared twice", i, addr)
		}
		upstream[addr] = true
	}
	held := map[string]bool{}
	for i, p := range c.Withhold {
		peerID := strings.TrimSpace(p)
		if peerID == "" {
			return fmt.Errorf("presence.withhold[%d]: peer is required", i)
		}
		if err := validPeerID(peerID); err != nil {
			return fmt.Errorf("presence.withhold[%d]: %w", i, err)
		}
		if held[peerID] {
			return fmt.Errorf("presence.withhold[%d]: peer %q is declared twice", i, peerID)
		}
		held[peerID] = true
	}
	return nil
}

// validPeerID refuses anything that is not a parseable libp2p PeerID. A
// principal reference is the case worth naming: the relay cannot resolve one
// (it holds no trust mapping, ADR 0024 decision 5, ADR 0042 decision 3), so it
// is a load error rather than a rule that silently never matches.
func validPeerID(s string) error {
	if strings.Contains(s, ":") {
		return fmt.Errorf("peer %q looks like a principal reference; the relay matches the transport PeerID only (it holds no principal, ADR 0024 decision 5)", s)
	}
	if _, err := peer.Decode(s); err != nil {
		return fmt.Errorf("peer %q is not a valid libp2p PeerID: %w", s, err)
	}
	return nil
}

// validRelayMultiaddr refuses an upstream entry that is not a libp2p
// multiaddress naming a peer. The upstream half says where to PUSH, so it must
// be dialable: a bare PeerID is refused rather than guessed at, because a relay
// holds no discovery of its own (ADR 0075 D1 — the operator declares the
// address).
func validRelayMultiaddr(s string) error {
	if !strings.HasPrefix(s, "/") {
		return fmt.Errorf("address %q is not a multiaddress (it must say where to push, e.g. /ip4/…/udp/7300/quic-v1/p2p/<id>)", s)
	}
	ma, err := multiaddr.NewMultiaddr(s)
	if err != nil {
		return fmt.Errorf("address %q is not a valid multiaddress: %w", s, err)
	}
	if _, err := peer.AddrInfoFromP2pAddr(ma); err != nil {
		return fmt.Errorf("address %q does not name a peer: %w", s, err)
	}
	return nil
}

// forwards reports whether a RELAY whose transport PeerID is `relay` may push
// the assertions it holds to this relay (ADR 0075 D1, D5). Unlike caller and
// withholds it is fail-closed on its own: an UNDECLARED presence table accepts
// no forward, because accepting one would make an undeclared relay an open sink
// for another relay's feed. A declared table accepts exactly the PeerIDs its
// `forward:` list names.
func (c PresenceConfig) forwards(relay string) bool {
	for _, f := range c.Forward {
		if strings.TrimSpace(f) == relay {
			return true
		}
	}
	return false
}

// caller answers the two questions a query asks of the table for the
// transport-authenticated caller: may it be listed to at all, and if so,
// which scopes may it see. restricted reports whether a declared table is in
// force; when it is false the caller is unrestricted (the pre-NAVI-752
// behaviour). An allow entry with no scopes — or one naming `*` — yields an
// empty scope set, which every helper reads as "everything".
func (c PresenceConfig) caller(caller string) (restricted, allowed bool, scopes []string) {
	if !c.Declared {
		return false, true, nil
	}
	for _, a := range c.Allow {
		if strings.TrimSpace(a.Peer) == caller {
			return true, true, a.Scopes
		}
	}
	return true, false, nil
}

// withholds reports whether a publisher's assertion is withheld from every
// answer (ADR 0042 decision 9). It is a no-op on an undeclared table.
func (c PresenceConfig) withholds(publisher string) bool {
	if !c.Declared {
		return false
	}
	for _, p := range c.Withhold {
		if strings.TrimSpace(p) == publisher {
			return true
		}
	}
	return false
}

// scopeAllows reports whether a caller whose allow entry grants `allowed` may
// query the scope `want`. An empty grant, or one naming `*`, allows every
// scope.
func scopeAllows(allowed []string, want string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, s := range allowed {
		if s == "*" || s == want {
			return true
		}
	}
	return false
}

// scopeOverlaps reports whether a publisher that declares `published` shares a
// scope with a caller granted `allowed` — the test a `*`/empty query uses to
// decide whether a publisher is inside what the caller may see. An empty
// grant, or one naming `*`, overlaps everything.
func scopeOverlaps(published, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, s := range allowed {
		if s == "*" {
			return true
		}
		for _, p := range published {
			if p == s {
				return true
			}
		}
	}
	return false
}

// presenceAnswer reports whether an answer to the query `want` may include a
// publisher whose assertion declares `published`, for a caller granted
// `allowed`. It is the whole of the table's query semantics, factored out so
// it is unit-testable without a relay:
//
//   - a `*`/empty query lists everything the caller may see — a publisher is
//     included only when its declared scopes overlap the caller's grant;
//   - a named query lists that scope, and only when the caller's grant covers
//     it.
func presenceAnswer(allowed, published []string, want string) bool {
	if want == "" || want == "*" {
		return scopeOverlaps(published, allowed)
	}
	if !scopeAllows(allowed, want) {
		return false
	}
	return scopeAnswers(published, want)
}

// readTableFile reads a relay table file whole. It is the one place the file
// is read, so the webhook half and the presence half load from the same bytes.
func readTableFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("relay: read table %s: %w", path, err)
	}
	return raw, nil
}

// decodeKnownFields decodes YAML into v with unknown keys refused, so a typo'd
// key in either section is a startup failure rather than a silent default.
func decodeKnownFields(raw []byte, v any) error {
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	return dec.Decode(v)
}
