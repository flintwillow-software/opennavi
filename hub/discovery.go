package hub

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/navi"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/principal"
	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	libp2pquic "github.com/libp2p/go-libp2p/p2p/transport/quic"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
)

// This file is the hub's relay querier (NAVI-752; ADR 0042 decisions 1-3, 5,
// 9; ADR 0058 decision 5): how the hub learns which navis are out there, and
// the only place in the hub a discovery answer is believed.
//
// It follows navi/servicereg.go's discipline rather than inventing a second
// one, because the relay is untrusted in exactly the same way:
//
//   - DECLARED RELAYS ONLY. The querier asks the relays the operator's
//     peers.yaml declares (`kind: relay`), never a relay a result pointed it
//     at. A relay can withhold or lie about what exists; it can never extend
//     the set of parties the hub asks. A SECOND-TIER relay is reached because
//     the operator wrote a `via:` entry naming its upstream (ADR 0075 D3), not
//     because a relay suggested it — a relay's pointer is refused explicitly
//     (ADR 0075 D2), so the multi-tier path widens the querier's relay set by
//     a DECLARATION and never by an answer.
//   - PINNED-KEY VERIFICATION, per assertion. Every returned blob is verified
//     against a key the hub's OWN trust.yaml resolves for the principal the
//     assertion names — never against a key the relay supplied (ADR 0042
//     decision 2: a relay that could supply both the key and the assertion
//     would prove nothing). An unpinned navi is dropped, because discovery
//     never onboards trust (ADR 0042 decision 3 — TOFU is the trust store's
//     decision, made by an operator).
//   - ONE BAD ANSWER NEVER POISONS THE REST. Each is verified independently; a
//     refusal is reported through the log and dropped, not swallowed.
//   - NO CA. There is no authority that attests a navi; the pin is the anchor.
//
// Two fail-closed defaults, both deliberate:
//
//   - NO TRUST STORE, NO DISCOVERY. A hub with no trust.yaml lists nothing,
//     while a hand-listed navi peer still works — a direct `peers:` entry needs
//     no assertion at all.
//   - NO CREDENTIAL, NO HOST, NO DISCOVERY. The hub queries over libp2p, and
//     its own principal key is its PeerID (ADR 0031 decision 2). With no
//     default_credential there is no key to build a host from, so there is
//     nothing to ask with — and the hub's PeerID, which is the fact a relay's
//     `presence.allow` table must name, is unknowable.
//
// The hub's own identity is a QUERIER identity: it dials the relay and asks.
// It is deliberately the same Ed25519 key the hub presents as a credential
// everywhere else (ADR 0021 decision 10), so a relay's allow entry and a
// navi's pin name one principal, not two.

// DiscoveryPending is the reason a discovered navi carries in the moment
// between being listed and being dialed. It is a TRANSIENT value, not a
// verdict: Refresh folds the discovery answers in and then dials each
// discovered navi over p2p, so this reason is overwritten by the dial's
// outcome — a real state, or a real failure — before any caller reads the
// rows back. Before the p2p portal binding existed (ADR 0072, NAVI-753) this
// slot held a permanent "not dialable yet"; the point of the binding is that
// it is no longer true, so the row no longer says it.
const DiscoveryPending = "discovered via relay; dial pending"

// Discovered is one VERIFIED presence assertion as the hub holds it: the navi
// it names, where the assertion says it can be dialed, the scopes it publishes
// to, and the relay that answered with it.
//
// The relay is carried so a caller can say WHERE a listing came from — a
// hint's provenance is worth keeping (ADR 0042 decision 9) — and never so it
// can be used as an authority.
type Discovered struct {
	// Name is the navi's name part, which is the hub's peer label and the key
	// a favourite pins by.
	Name string
	// Ref is the navi's principal reference (`navi:<name>`).
	Ref string
	// PeerID is the navi's libp2p PeerID, already checked to derive from the
	// pinned key (VerifyPresenceAssertion).
	PeerID string
	// Endpoint is the first multiaddress the assertion advertises, empty when
	// it advertises none.
	Endpoint string
	// Addrs are EVERY multiaddress the assertion advertises. A dialer wants
	// them all: a navi may advertise a QUIC and a TCP address, or a direct one
	// and a relayed one, and the dial succeeds on whichever works.
	Addrs []string
	// Scopes are the scopes the navi publishes to (its discoverability
	// decision, ADR 0042 decision 6).
	Scopes []string
	// Relay is the NAME of the declared relay peer that answered.
	Relay string
	// Through is the forwarding relay's PeerID when the assertion reached the
	// answering relay by a FORWARD (ADR 0075 D4) — the tier boundary the
	// listing crossed — and empty when the answering relay holds the
	// publisher's own assertion directly. It is PROVENANCE, like Relay: a
	// label the relay supplied, never an authority (ADR 0042 decision 9).
	Through string
	// Seen is when the hub verified this assertion — the moment it last heard
	// from the navi.
	Seen time.Time
}

// RelayResult is one declared relay's answer: the navis it listed, or the
// error that stopped it. The two travel together because a relay that could
// not be asked is not the same as a relay that listed nobody, and the caller
// renders them differently.
type RelayResult struct {
	// Relay is the relay peer's name from peers.yaml.
	Relay string
	// Found are the assertions from this relay that verified.
	Found []Discovered
	// Err is why the relay could not be asked, or nil.
	Err error
}

// Discovery queries the hub's declared relays for navis and verifies every
// answer against the hub's pinned trust store.
type Discovery struct {
	relays []Peer
	trust  navi.TrustSource
	h      host.Host
	log    *slog.Logger
	now    func() time.Time
	// dialURL maps a declared relay peer to the address the hub DIALS it at,
	// which differs from its own url for a CHAINED relay (ADR 0075 D3): the
	// upstream relay's address plus a circuit hop to the downstream one. It is
	// nil for a Discovery built without a peers file, in which case an entry's
	// own url is used — the pre-NAVI-754 shape.
	dialURL func(Peer) string
}

// NewDiscovery builds the hub's relay querier. A nil trust source or a nil or
// incomplete credential yields a Discovery that asks nothing (Enabled reports
// false): both are the fail-closed default rather than an error, so a hub with
// no trust store still starts and still serves its hand-listed peers.
//
// It returns an error only when a host was ATTEMPTED and could not be built —
// a malformed key file, a bind failure — because that is a configuration
// mistake an operator should see, not a silent "discovery is off".
func NewDiscovery(relays []Peer, trust navi.TrustSource, settings *Settings, log *slog.Logger) (*Discovery, error) {
	return NewDiscoveryWithDialer(relays, trust, settings, log, nil)
}

// NewDiscoveryWithDialer is NewDiscovery with the DECLARED chained-relay
// resolution (ADR 0075 D3): dialURL maps a relay peer to the address the hub
// dials it at, so a `via:` entry is reached through its declared upstream. A
// nil dialURL (what NewDiscovery passes) uses each entry's own url, which is
// exactly the pre-NAVI-754 behaviour for a peer list that declares no chains.
func NewDiscoveryWithDialer(relays []Peer, trust navi.TrustSource, settings *Settings, log *slog.Logger, dialURL func(Peer) string) (*Discovery, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	d := &Discovery{trust: trust, log: log, now: time.Now, dialURL: dialURL}
	for _, p := range relays {
		if p.IsRelay() {
			d.relays = append(d.relays, p)
		}
	}
	if trust == nil || len(d.relays) == 0 {
		return d, nil
	}
	h, err := hubHost(settings)
	if err != nil {
		return nil, err
	}
	d.h = h
	return d, nil
}

// Enabled reports whether this querier can actually ask: it has a declared
// relay, a pinned trust store, and a host built from the hub's own credential.
// False is the fail-closed answer, and the caller says so rather than
// presenting an empty fleet as "nobody is out there".
func (d *Discovery) Enabled() bool {
	return d != nil && d.h != nil && d.trust != nil && len(d.relays) > 0
}

// PeerID reports the hub's own libp2p PeerID, or "" when no host runs. It is
// the fact a relay operator declares in the relay's `presence.allow` table
// (internal/relay's PresenceConfig names callers by transport PeerID, because
// the relay is principal-less and holds no trust mapping).
func (d *Discovery) PeerID() string {
	if d == nil || d.h == nil {
		return ""
	}
	return d.h.ID().String()
}

// Host returns the querier's libp2p host, or nil when it built none. It is
// the host the hub's p2p PORTAL dials speak on: the hub presents ONE PeerID
// on every transport (ADR 0042 decision 10), so a navi's pin and a relay's
// allow entry name one principal, and the hub never needs a second network
// identity to reach a discovered navi.
func (d *Discovery) Host() host.Host {
	if d == nil {
		return nil
	}
	return d.h
}

// Close shuts the querier's host down, if it built one.
func (d *Discovery) Close() error {
	if d == nil || d.h == nil {
		return nil
	}
	err := d.h.Close()
	d.h = nil
	return err
}

// Discover asks every declared relay and returns one RelayResult per relay.
//
// A relay is asked once per declared scope; a relay that declares no scopes
// (or the wildcard) is asked once for `*`, which asks the relay for everything
// the hub's principal may see (the relay decides that listing, ADR 0042
// decision 6). The same navi answered by two relays, or twice by one, appears
// once — in the FIRST answer that verified it.
func (d *Discovery) Discover(ctx context.Context) []RelayResult {
	if d == nil || !d.Enabled() {
		return nil
	}
	out := make([]RelayResult, 0, len(d.relays))
	seen := map[string]bool{}
	for _, relay := range d.relays {
		res := RelayResult{Relay: relay.Name}
		for _, scope := range relayQueryScopes(relay) {
			answers, err := navi.QueryPresenceWithProvenance(ctx, d.h, d.relayDialURL(relay), scope, d.trust.Resolve, d.now(), d.log)
			if err != nil {
				// The first failure is the one reported, but a partial answer's
				// verified assertions are still kept: what verified verified.
				if res.Err == nil {
					res.Err = err
				}
				d.log.Warn("hub: presence query failed", "relay", relay.Name, "scope", scope, "err", err)
			}
			for _, a := range answers {
				if seen[a.Assertion.Ref] {
					continue
				}
				seen[a.Assertion.Ref] = true
				res.Found = append(res.Found, discoveredFrom(relay.Name, a, d.now()))
			}
		}
		out = append(out, res)
	}
	return out
}

// relayDialURL is the address the hub dials a declared relay peer at: the
// declared chained-relay resolution when one was installed (ADR 0075 D3), else
// the entry's own url.
func (d *Discovery) relayDialURL(p Peer) string {
	if d.dialURL != nil {
		return d.dialURL(p)
	}
	return p.URL
}

// relayQueryScopes is the scope list to ask a relay about: its declared scopes,
// or the wildcard query when it declares none. A declared list that names the
// wildcard is asked once, as the wildcard.
func relayQueryScopes(p Peer) []string {
	out := make([]string, 0, len(p.Scopes))
	for _, s := range p.Scopes {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if s == Wildcard {
			return []string{Wildcard}
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return []string{Wildcard}
	}
	return out
}

// discoveredFrom projects a VERIFIED assertion into the hub's own vocabulary.
// It reads only what verification established: the reference, the PeerID the
// pinned key derives, the advertised addresses and scopes.
func discoveredFrom(relay string, a navi.PresenceAnswer, seen time.Time) Discovered {
	d := Discovered{
		Ref:     a.Assertion.Ref,
		PeerID:  a.Assertion.PeerID,
		Scopes:  append([]string(nil), a.Assertion.Scopes...),
		Relay:   relay,
		Through: a.Forwarded,
		Seen:    seen.UTC(),
	}
	if ref, err := principal.Parse(a.Assertion.Ref); err == nil {
		d.Name = ref.Name()
	}
	if len(a.Assertion.Addrs) > 0 {
		d.Endpoint = a.Assertion.Addrs[0]
		d.Addrs = append([]string(nil), a.Assertion.Addrs...)
	}
	return d
}

// hubHost builds the hub's libp2p host from its own credential: the Ed25519
// key at default_credential.key, under the name its principal reference names.
// The name matters — the reference the hub acts as and the PeerID a relay's
// allow table pins must be the same identity (ADR 0031 decision 2).
//
// No credential, or one without a key file, is nil with no error: the
// fail-closed default, not a fault. The host listens on nothing
// (NoListenAddrs) — the hub asks questions, it answers none — and runs QUIC +
// TCP, the same transport set the navi's peer host uses (ADR 0044 decision 5).
//
// Circuit relay is ENABLED, because the hub is a DIALER and a declared relay is
// exactly how it reaches a navi that is not directly dialable: a navi behind
// NAT advertises a `/p2p-circuit` address in its assertion, and the hub cannot
// open that stream at all unless it speaks the circuit-relay client protocol.
// This is the hub-side counterpart of navi/peerhost.go's rule (the navi
// enables the relay transport when it declares a relay, NAVI-753 stage 3). The
// hub never ACCEPTS a relayed stream — it registers no stream handlers — so
// enabling the client half widens nothing inbound.
func hubHost(settings *Settings) (host.Host, error) {
	if settings == nil || settings.DefaultCredential == nil {
		return nil, nil
	}
	cred := settings.DefaultCredential
	if strings.TrimSpace(cred.Principal) == "" || strings.TrimSpace(cred.Key) == "" {
		return nil, nil
	}
	who, err := principal.Parse(cred.Principal)
	if err != nil {
		return nil, fmt.Errorf("hub: discovery credential principal: %w", err)
	}
	priv, err := gateway.LoadEd25519Key(expandHome(cred.Key))
	if err != nil {
		return nil, fmt.Errorf("hub: discovery credential: %w", err)
	}
	key, err := crypto.UnmarshalEd25519PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("hub: discovery credential: %w", err)
	}
	h, err := libp2p.New(
		libp2p.Identity(key),
		libp2p.NoTransports,
		libp2p.Transport(libp2pquic.NewTransport),
		libp2p.Transport(tcp.NewTCPTransport),
		libp2p.EnableRelay(),
		libp2p.NoListenAddrs,
	)
	if err != nil {
		return nil, fmt.Errorf("hub: discovery host: %w", err)
	}
	// The navi.Identity constructor is the one place the ref/name/PeerID
	// binding is stated (ADR 0031 decision 2); using it here keeps the hub's
	// PeerID the same derivation a peer would compute for that principal.
	if _, err := navi.NewIdentity(who.Name(), priv); err != nil {
		_ = h.Close()
		return nil, fmt.Errorf("hub: discovery identity: %w", err)
	}
	return h, nil
}
