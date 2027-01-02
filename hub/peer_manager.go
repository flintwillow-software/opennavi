package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/portal/p2p"
	"github.com/flintwillow-software/opennavi/portal/tui"
	"github.com/flintwillow-software/opennavi/principal"
)

// Status is a peer's connection/health state — the word is the contract and
// colour is never the only signal (UX doc §1). It is the word every screen
// prints.
type Status string

const (
	// StatusBusy — stream open, work is running.
	StatusBusy Status = "busy"
	// StatusIdle — connected, nothing running.
	StatusIdle Status = "idle"
	// StatusDegraded — stream open, a door reported failed.
	StatusDegraded Status = "degraded"
	// StatusDown — stream refused or closed.
	StatusDown Status = "down"
	// StatusUnreachable — dial failed.
	StatusUnreachable Status = "unreachable"
)

// QueueStats are a navi's queue counts (running / pending / awaiting), the
// numbers the navi's own `thought` surface answers.
type QueueStats struct {
	Running  int `json:"running"`
	Pending  int `json:"pending"`
	Awaiting int `json:"awaiting"`
}

// MemoryStats are the short-term budget usage as a percentage and a count of
// long-term notes (or HasMemory=false when the surface exposes no memory type).
type MemoryStats struct {
	HasMemory bool `json:"has_memory"`
	Percent   int  `json:"percent"`
	Notes     int  `json:"notes"`
}

// PeerState is one peer's tracked state as the hub renders it. It is the
// model layer's answer, not a UI type.
type PeerState struct {
	// Name is the peer's label from the peer entry (or the navi's own name
	// from its surface when the entry is unnamed).
	Name string
	// Kind is navi or relay.
	Kind string
	// Via is "local" for a configured peer, "relay:<name>" for a discovered
	// navi.
	Via string
	// Through is the DECLARED upstream relay name for a relay entry the
	// operator reaches through another one (ADR 0075 D3), and for a discovered
	// navi it is the FORWARDING relay's PeerID — the tier boundary the listing
	// crossed (ADR 0075 D4) — empty when the answering relay held the
	// assertion directly. Like Via it is PROVENANCE, never an authority.
	Through string
	// Endpoint is the peer's endpoint: a gateway url for a configured navi,
	// or the first multiaddress a discovered navi advertised.
	Endpoint string
	// PeerID is the peer's libp2p PeerID, known for a relay-discovered navi
	// (the assertion carries it, already checked to derive from the pinned
	// key). It is one of the two facts a p2p dial needs.
	PeerID string
	// Addrs are every multiaddress the peer advertises. A p2p dial offers
	// them all: a navi may listen on QUIC and TCP, or on a direct address and
	// a relayed one, and the dial succeeds on whichever works.
	Addrs []string
	// Scopes are a relay's declared query scopes (UX doc §2: a relay row shows
	// its scope instead of queue/memory). Empty for a navi.
	Scopes []string
	// Status is the honest word for the connection/health state.
	Status Status
	// NameFromSurface is the navi's own name from its surface (navi_config),
	// when known.
	NameFromSurface string
	// Queue is the navi's queue counts. Valid when the peer is reachable.
	Queue *QueueStats
	// Memory is the navi's memory stats.
	Memory *MemoryStats
	// LastSeen is the time the hub last heard from the peer.
	LastSeen time.Time
	// Stale is true when the stats shown are the cached last-known values
	// (the peer is unreachable and the hub is showing what it remembered).
	Stale bool
	// Reason is the last error/refusal, when Status is down/unreachable/degraded.
	Reason string
	// Stream is the peer's OPEN portal stream, when the hub has attached one
	// to it (ADR 0077 decision 2). Nil for a relay, for a peer that is down or
	// unreachable, and for a peer that has not been dialled. The TUI binds a
	// navi page (and every write) to THIS stream — one dial per navi, not a
	// second one.
	Stream Stream
}

// PeerManager is the hub's model of the fleet: every configured peer is
// dialed, and each peer's status/stats are tracked from its surface (ADR 0058
// decision 5; UX doc "The model in one paragraph"). No UI: this is the model
// layer the TUI binds to.
//
// TWO DIALLING PATHS BEHIND ONE PEER (ADR 0072, NAVI-753): the path is derived
// from the peer's SHAPE, never a flag. An http(s) endpoint is the gateway
// binding (`gateway.Client`); a libp2p multiaddress is the p2p portal binding
// (`p2p.Client`, dialed on the hub's own peer host). A relay-discovered navi is
// exactly the second case — its assertion carries multiaddresses, not a
// gateway url — so the p2p binding is what makes it drivable rather than merely
// listed. A relay peer is not portal-dialed at all (it serves the relay's
// protocols, not `/navi/portal/1`): its state comes from whether it answered
// the presence query (NAVI-752).
//
// State-dir cache: the last-known stats are kept on disk while a peer is
// unreachable, refreshed on reconnect, and marked stale with LastSeen.
type PeerManager struct {
	peers []Peer
	cfg   *Settings
	state *stateStore
	logf  func(msg string, kv ...any)
	now   func() time.Time
	// discovery is the hub's relay querier (NAVI-752). Nil means no relay is
	// asked: no declared relay, no pinned trust store, or no credential to
	// build a host from — the fail-closed default, which leaves the fleet
	// exactly the hand-listed peers it was before discovery existed. It is ALSO
	// the source of the hub's peer host for a p2p dial (Discovery.Host), so
	// with no discovery there is no host and no p2p dial — and no credential to
	// present on one either.
	discovery *Discovery

	mu     sync.RWMutex
	byName map[string]*PeerState
	// open holds the portal streams the hub currently has ATTACHED, keyed by
	// peer name. A stream is opened by Attach (the TUI binding) or by a
	// refresh that found the peer reachable while nothing was attached; it
	// stays open until Close, or until a dial fails. Refresh reads its stats
	// through the open stream instead of opening a second one and closing it
	// again (ADR 0077 decision 2).
	open map[string]peerClient
	// closed is set by Close so a late Refresh cannot re-open a stream on a
	// manager the caller has finished with.
	closed bool
}

// peerClient is the ONE dialling seam the model needs: the portal stream
// (which carries its own object.Surface) plus the stream lifecycle. Both
// bindings satisfy it — `gateway.Client` over HTTP, `p2p.Client` over libp2p —
// so PeerManager picks a transport without knowing either one (ADR 0072).
type peerClient interface {
	// OpenStream opens the portal stream and reads the opening snapshot.
	OpenStream(ctx context.Context) error
	// Close ends the stream.
	Close() error
	portal.Stream
}

// Stream is the exported form of the dialling seam (ADR 0077 decision 2): an
// OPEN portal stream to one peer — its object surface, its observation feed,
// and control — plus the lifecycle. Both bindings (`gateway.Client` over HTTP,
// `p2p.Client` over libp2p) satisfy it, so a caller that has a Stream does not
// know (and does not need to know) which transport carried the dial.
type Stream = peerClient

// NewPeerManager builds a manager over the peer list and settings. The state
// dir is used for the last-known stats cache; it may be empty to disable
// caching (tests).
func NewPeerManager(peers []Peer, settings *Settings, stateDir string) *PeerManager {
	if settings == nil {
		settings = DefaultSettings()
	}
	m := &PeerManager{
		peers:  append([]Peer(nil), peers...),
		cfg:    settings,
		byName: make(map[string]*PeerState, len(peers)),
		open:   make(map[string]peerClient),
	}
	if stateDir != "" {
		m.state = newStateStore(filepath.Join(stateDir, "peer-state.json"))
	}
	m.now = time.Now
	for _, p := range peers {
		m.byName[p.Name] = &PeerState{
			Name:     p.Name,
			Kind:     p.Kind,
			Via:      "local",
			Through:  p.Via,
			Endpoint: p.URL,
			Scopes:   append([]string(nil), p.Scopes...),
			Status:   StatusUnreachable,
		}
	}
	return m
}

// SetLogger attaches a structured logger (optional).
func (m *PeerManager) SetLogger(logf func(msg string, kv ...any)) { m.logf = logf }

// SetDiscovery installs the hub's relay querier (NAVI-752). Without one a
// relay peer is tracked but never asked — the pre-NAVI-752 behaviour, and the
// fail-closed default for a hub with no trust store or no credential. It is
// also what gives the hub a peer host to dial a p2p peer on (Discovery.Host),
// so no discovery means no p2p dial either.
func (m *PeerManager) SetDiscovery(d *Discovery) { m.discovery = d }

// Peers returns the tracked peer states: the configured peers in the order the
// peer list declares them, then any discovered navis in a stable name order.
// Discovered navis sort AFTER the configured list so a hand-curated list never
// churns as discovery answers come and go.
func (m *PeerManager) Peers() []PeerState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]PeerState, 0, len(m.byName))
	seen := map[string]bool{}
	for _, p := range m.peers {
		if st, ok := m.byName[p.Name]; ok {
			out = append(out, *st)
			seen[p.Name] = true
		}
	}
	discovered := make([]string, 0, len(m.byName)-len(seen))
	for name := range m.byName {
		if !seen[name] {
			discovered = append(discovered, name)
		}
	}
	sort.Strings(discovered)
	for _, name := range discovered {
		out = append(out, *m.byName[name])
	}
	return out
}

// Streams returns every portal stream the manager currently holds open, in
// peer-list order (ADR 0077 decision 2): one per reachable navi peer, the
// same streams Peers() carries in PeerState.Stream. It is what a caller pumps
// (the hub TUI's per-peer feed pumps).
func (m *PeerManager) Streams() []Stream {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Stream, 0, len(m.open))
	for _, p := range m.peers {
		if c, ok := m.open[p.Name]; ok {
			out = append(out, c)
		}
	}
	return out
}

// Get returns one peer's tracked state and whether it exists.
func (m *PeerManager) Get(name string) (PeerState, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st, ok := m.byName[name]
	if !ok {
		return PeerState{}, false
	}
	return *st, true
}

// Refresh dials every configured navi peer once, updates its state and stats,
// and writes the last-known stats to the state cache. A relay peer is ASKED
// for the navis it lists (NAVI-752), each verified answer joins the fleet as a
// discovered peer, and every discovered navi is then DIALED over p2p
// (NAVI-753) — being listed is no longer the end of the story. Refresh is safe
// to call concurrently and is the one entry point the TUI's refresh/redial
// action calls.
func (m *PeerManager) Refresh(ctx context.Context) {
	for _, p := range m.peers {
		m.refreshOne(ctx, p)
	}
	if m.discovery != nil {
		m.mergeDiscovered(m.discovery.Discover(ctx))
		m.refreshDiscovered(ctx)
	}
	if m.state != nil {
		m.state.save(m.Peers())
	}
}

// Attach opens (or returns the already-open) portal stream to one peer and
// records it on the peer's state (ADR 0077 decision 2). It is the seam the TUI
// binds a navi page and every write to: one dial per navi, over whichever
// binding the endpoint's shape names (ADR 0072/0074) and presenting the same
// credential rules a refresh uses. A relay has no portal stream and is
// refused; a peer that is not in the list is refused.
//
// The stream stays open until Close (or until a refresh finds the peer
// unreachable, which drops it); calling Attach twice returns the same stream
// rather than dialling again.
func (m *PeerManager) Attach(ctx context.Context, name string) (Stream, error) {
	m.mu.RLock()
	st, ok := m.byName[name]
	var p *Peer
	for i := range m.peers {
		if m.peers[i].Name == name {
			p = &m.peers[i]
			break
		}
	}
	var existing peerClient
	if m.open != nil {
		existing = m.open[name]
	}
	closed := m.closed
	m.mu.RUnlock()
	if !ok || p == nil {
		return nil, fmt.Errorf("hub: unknown peer %q", name)
	}
	if p.IsRelay() {
		return nil, fmt.Errorf("hub: %s is a relay — it has no portal stream to attach to", name)
	}
	if closed {
		return nil, fmt.Errorf("hub: peer manager is closed")
	}
	if existing != nil {
		return existing, nil
	}
	endpoint, peerID, addrs := st.Endpoint, st.PeerID, append([]string(nil), st.Addrs...)
	client, err := m.dialPeer(*p, endpoint, peerID, addrs)
	if err != nil {
		m.fail(name, StatusUnreachable, err)
		return nil, err
	}
	openCtx, cancel := context.WithTimeout(ctx, m.timeout())
	defer cancel()
	if err := client.OpenStream(openCtx); err != nil {
		_ = client.Close()
		m.fail(name, StatusUnreachable, err)
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = client.Close()
		return nil, fmt.Errorf("hub: peer manager is closed")
	}
	if prev := m.open[name]; prev != nil {
		// Another goroutine attached the same peer while we dialled: keep the
		// stream already recorded and close ours, so one peer has one stream.
		m.mu.Unlock()
		_ = client.Close()
		return prev, nil
	}
	m.open[name] = client
	if st2, ok := m.byName[name]; ok {
		st2.Stream = client
		if st2.Status == StatusUnreachable || st2.Status == "" {
			st2.Status = StatusIdle
			st2.Reason = ""
		}
	}
	m.mu.Unlock()
	return client, nil
}

// Close drops every portal stream the hub has attached (ADR 0077 decision 2).
// It does not shut the discovery host down — the caller owns that — so a
// manager that was given a shared Discovery keeps its host for the next one.
// Safe to call more than once; a closed manager refuses further Attaches.
func (m *PeerManager) Close() {
	m.mu.Lock()
	m.closed = true
	clients := make([]peerClient, 0, len(m.open))
	for name, c := range m.open {
		clients = append(clients, c)
		delete(m.open, name)
	}
	for _, st := range m.byName {
		st.Stream = nil
		if st.Status == StatusBusy || st.Status == StatusIdle {
			// The stream is gone with the manager: the row must not keep
			// reading as reachable with nothing behind it.
			st.Status = StatusDown
			st.Reason = "hub closed"
		}
	}
	m.mu.Unlock()
	for _, c := range clients {
		_ = c.Close()
	}
}

// openStreamFor returns the peer's already-open stream, if any.
func (m *PeerManager) openStreamFor(name string) peerClient {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.open == nil {
		return nil
	}
	return m.open[name]
}

// forgetStream drops a stream the manager owns because the peer stopped
// answering, so the next Attach dials again.
func (m *PeerManager) forgetStream(name string) {
	m.mu.Lock()
	c := m.open[name]
	delete(m.open, name)
	if st, ok := m.byName[name]; ok {
		st.Stream = nil
	}
	m.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// mergeDiscovered folds verified discovery answers into the fleet. A relay
// peer's own state is set from its answer (idle when it answered, unreachable
// when it could not be asked); a discovered navi is added under
// `via: relay:<name>` UNLESS the operator has hand-listed a peer of that name
// — the operator's declaration always wins, because a discovery answer is a
// hint and a hand-listed peer is a decision (ADR 0042 decisions 5 and 9).
//
// The row is stamped with the DIAL FACTS the assertion carried (its PeerID and
// every multiaddress) and an initial unreachable/DiscoveryPending state; the
// state is TRANSIENT, because Refresh dials the navi over p2p right after this
// (refreshDiscovered) and overwrites it with the dial's real outcome
// (NAVI-753). Before the p2p portal binding existed this slot held a permanent
// "not dialable yet"; the binding is what removed that verdict.
func (m *PeerManager) mergeDiscovered(results []RelayResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	handListed := map[string]bool{}
	for _, p := range m.peers {
		handListed[p.Name] = true
	}
	for _, res := range results {
		if st, ok := m.byName[res.Relay]; ok {
			st.Kind = KindRelay
			if res.Err != nil {
				st.Status = StatusUnreachable
				st.Reason = res.Err.Error()
			} else {
				st.Status = StatusIdle
				st.Reason = ""
				st.LastSeen = m.now().UTC()
			}
		}
		for _, d := range res.Found {
			if handListed[d.Name] {
				continue // a hand-listed peer keeps its own state
			}
			m.byName[d.Name] = &PeerState{
				Name:     d.Name,
				Kind:     KindNavi,
				Via:      "relay:" + res.Relay,
				Through:  d.Through,
				Endpoint: d.Endpoint,
				PeerID:   d.PeerID,
				Addrs:    append([]string(nil), d.Addrs...),
				Scopes:   append([]string(nil), d.Scopes...),
				Status:   StatusUnreachable,
				Reason:   DiscoveryPending,
				Stale:    true,
				LastSeen: d.Seen,
			}
		}
	}
}

// refreshOne dials one configured peer. A relay is never portal-dialed (it
// serves the relay's own protocols); its row's state comes from whether it
// answered the presence query. A CHAINED relay (ADR 0075 D3) is therefore not
// dialed here either — the circuit hop is taken by the querier, on the hub's
// discovery host, at the address the peers file resolves for the entry.
func (m *PeerManager) refreshOne(ctx context.Context, p Peer) {
	if p.IsRelay() {
		// A relay peer is not portal-dialed: it serves the relay's own
		// protocols, not `/navi/portal/1`, so a portal dial could only ever
		// fail. Its state comes from whether it answered the presence query
		// (mergeDiscovered) — the honest answer to "is this relay usable"
		// (NAVI-752).
		m.mu.Lock()
		if st, ok := m.byName[p.Name]; ok && st.Status == "" {
			st.Status = StatusUnreachable
		}
		// A relay with no discovery to ask (no trust store, or no credential
		// to build the hub host from) is INERT, and the row says why rather
		// than pretending the relay refused (NAVI-1044, the fail-closed
		// default).
		if m.discovery == nil || !m.discovery.Enabled() {
			if st, ok := m.byName[p.Name]; ok && st.Status == StatusUnreachable {
				st.Reason = "discovery is off: the hub has no trust store (trust.yaml) or no default_credential to ask a relay with"
			}
		}
		m.mu.Unlock()
		return
	}
	m.refreshPortal(ctx, p, p.URL, "", nil)
}

// refreshPortal dials ONE portal-bearing peer and records the outcome. It is
// the single dial path whatever binding the endpoint's shape names, so a
// configured navi reached by gateway url and a relay-discovered navi reached
// by multiaddress differ only in the transport (ADR 0072).
func (m *PeerManager) refreshPortal(ctx context.Context, p Peer, endpoint, peerID string, addrs []string) {
	m.mu.RLock()
	closed := m.closed
	m.mu.RUnlock()
	if closed {
		return
	}
	client := m.openStreamFor(p.Name)
	opened := client != nil
	if client == nil {
		var err error
		client, err = m.dialPeer(p, endpoint, peerID, addrs)
		if err != nil {
			m.fail(p.Name, StatusUnreachable, err)
			return
		}
		openCtx, cancel := context.WithTimeout(ctx, m.timeout())
		err = client.OpenStream(openCtx)
		cancel()
		if err != nil {
			_ = client.Close()
			m.fail(p.Name, StatusUnreachable, err)
			return
		}
	}

	// Reading the surface is a second failure point: the stream opened but the
	// navi refused the read (a policy refusal, a broken surface) → down, not
	// unreachable. A stream that opened but whose surface errors is "degraded"
	// per the UX doc ("stream open, a door reported failed"), so report that.
	stats, name, serr := readStats(ctx, client.Objects())
	if serr != nil {
		if opened {
			// The stream we kept open for a bound model has stopped
			// answering: drop it (so the next Attach dials again) and record
			// the failure honestly.
			m.forgetStream(p.Name)
		} else {
			_ = client.Close()
		}
		// The status word for a read that failed:
		//   - a principal POLICY refusal (403 / unauthorized): the navi
		//     answered and said no — a door reported failed, `degraded`;
		//   - anything else (transport failed, the peer is gone): the peer
		//     is not answering — `unreachable`, and the next refresh dials
		//     again.
		status := StatusUnreachable
		if isPolicyRefusal(serr) {
			status = StatusDegraded
		}
		m.fail(p.Name, status, serr)
		return
	}
	if !opened {
		// A peer whose surface READS but whose stream has already died (the
		// gateway's HTTP surface still answers a read AFTER the observation
		// stream was refused or closed, ADR 0019 decision 8) is not reachable:
		// the row must say `down` with the reason, not idle. This is the
		// difference between "the stats read worked" and "the peer is usable".
		if err := streamErrOf(client); err != nil {
			_ = client.Close()
			m.fail(p.Name, StatusDown, err)
			return
		}
		// A stats-only dial keeps its stream when the peer answered: the
		// model may attach to it next (ADR 0077 decision 2). The stream is
		// the hub's from here on and is closed by Close. Record the stream
		// FIRST (under the lock, refusing if the manager closed meanwhile),
		// so a closed manager never reports a reachable peer with no stream.
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			_ = client.Close()
			return
		}
		if _, exists := m.open[p.Name]; exists {
			// Lost the race to an Attach: close ours, keep theirs.
			m.mu.Unlock()
			_ = client.Close()
			return
		}
		m.open[p.Name] = client
		if st, ok := m.byName[p.Name]; ok {
			st.Stream = client
		}
		m.mu.Unlock()
		m.success(p.Name, stats, name)
		return
	}
	m.success(p.Name, stats, name)
}

// streamErrOf asks a client whether its stream is dead. A binding that cannot
// say (a fake in a test) is treated as healthy.
func streamErrOf(c peerClient) error {
	if ch, ok := c.(interface{ StreamErr() error }); ok {
		return ch.StreamErr()
	}
	return nil
}

// isPolicyRefusal reports whether an error is a principal's policy refusal (a
// 403 / "unauthorized" / "no role or group grants") rather than a transport
// failure: the navi answered, it just said this principal may not read that
// type. A glance the navi will not provide is `—`, not a broken peer.
func isPolicyRefusal(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, frag := range []string{"unauthorized", "http 403", "no role or group grants", "forbidden"} {
		if strings.Contains(s, frag) {
			return true
		}
	}
	return false
}

// isTransportErr reports whether an error looks like the peer is gone rather
// than refusing a read: a connection failure, an EOF, or a closed stream.
func isTransportErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for _, frag := range []string{"connection refused", "no such host", "connection reset", "i/o timeout", "EOF", "stream is closed", "stream is not open", "broken pipe"} {
		if strings.Contains(s, frag) {
			return true
		}
	}
	return false
}

// refreshDiscovered dials every relay-discovered navi over p2p (NAVI-753):
// with the p2p portal binding in place a discovered navi IS drivable, so its
// row's state comes from a real dial rather than a "not dialable yet" stamp.
// A hand-listed peer never appears here — its row is dialed by refreshOne and
// the operator's declaration wins (ADR 0042 decision 9) — which is why the
// rows are selected by the `via: relay:<name>` marker discovery itself set.
func (m *PeerManager) refreshDiscovered(ctx context.Context) {
	type row struct {
		name, endpoint, peerID string
		addrs                  []string
	}
	m.mu.RLock()
	var rows []row
	for name, st := range m.byName {
		if st.Kind != KindNavi || !strings.HasPrefix(st.Via, "relay:") {
			continue
		}
		rows = append(rows, row{name, st.Endpoint, st.PeerID, append([]string(nil), st.Addrs...)})
	}
	m.mu.RUnlock()
	// A stable order, so two runs of the same fleet dial the same sequence and
	// a failure is reproducible.
	sort.Slice(rows, func(i, j int) bool { return rows[i].name < rows[j].name })
	for _, r := range rows {
		m.refreshPortal(ctx, Peer{Name: r.name, URL: r.endpoint, Kind: KindNavi}, r.endpoint, r.peerID, r.addrs)
	}
}

// host is the libp2p host the hub dials a p2p peer on: its discovery host,
// built from default_credential.key. Nil when the hub has no credential, which
// is also when it has no identity to present on the stream — so a p2p dial is
// impossible rather than anonymous, and the caller says so.
func (m *PeerManager) host() host.Host {
	if m.discovery == nil {
		return nil
	}
	return m.discovery.Host()
}

// dialPeer opens a portal to one peer over whichever binding its SHAPE names
// (ADR 0072): an http(s) endpoint is the gateway binding, a libp2p
// multiaddress is the p2p portal binding. The credential is the peer's own
// reference, else the hub's default — the same rule HTTP follows, so a navi
// sees ONE principal whichever transport the hub reached it by (ADR 0072
// decision 6).
func (m *PeerManager) dialPeer(p Peer, endpoint, peerID string, addrs []string) (peerClient, error) {
	if isMultiaddr(endpoint) {
		return m.dialP2P(p, endpoint, peerID, addrs)
	}
	src, err := credentialSource(m.credentialFor(p))
	if err != nil {
		return nil, err
	}
	return gateway.NewClient(endpoint, src), nil
}

// dialP2P opens the p2p portal binding to a peer: it dials the assertion's
// multiaddresses on the HUB'S OWN host and presents the hub's operator
// credential, so the PeerID a relay's allow table names and the principal a
// navi pins are the same identity (ADR 0031 decision 2, ADR 0072 decision 6).
func (m *PeerManager) dialP2P(p Peer, endpoint, peerID string, addrs []string) (peerClient, error) {
	h := m.host()
	if h == nil {
		return nil, fmt.Errorf("hub: %s: no peer host to dial p2p (declare default_credential with a key)", p.Name)
	}
	ai, err := p2pAddrInfo(peerID, addrs, endpoint)
	if err != nil {
		return nil, fmt.Errorf("hub: %s: %w", p.Name, err)
	}
	creds, err := p2pCredential(m.credentialFor(p))
	if err != nil {
		return nil, err
	}
	return p2p.NewClient(h, ai, creds)
}

// credentialFor picks a peer's credential reference: its own, else the hub's
// default, else none (the client presents nothing, which a fail-closed navi
// refuses).
func (m *PeerManager) credentialFor(p Peer) *Credential {
	if p.Credential != nil {
		return p.Credential
	}
	if m.cfg != nil {
		return m.cfg.DefaultCredential
	}
	return nil
}

// timeout bounds one peer's dial + read attempt.
func (m *PeerManager) timeout() time.Duration {
	if m.cfg != nil && m.cfg.Refresh > 0 {
		return m.cfg.Refresh
	}
	return 5 * time.Second
}

// fail records a failure, keeping the last-known stats as stale (so a down navi
// shows its last known values greyed with the age rather than zeros).
func (m *PeerManager) fail(name string, status Status, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.byName[name]
	if !ok {
		return
	}
	st.Status = status
	if err != nil {
		st.Reason = err.Error()
	}
	if st.Queue != nil || st.Memory != nil {
		st.Stale = true
	}
}

// success records a successful dial + read: the stats are fresh and LastSeen is
// now.
func (m *PeerManager) success(peerName string, stats *PeerState, name string) PeerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.byName[peerName]
	if !ok {
		st = &PeerState{Name: peerName}
		m.byName[peerName] = st
	}
	st.Status = stats.Status
	st.Queue = stats.Queue
	st.Memory = stats.Memory
	st.Stale = false
	st.Reason = ""
	st.LastSeen = m.now().UTC()
	if name != "" {
		st.NameFromSurface = name
	}
	return *st
}

// readStats reads a navi's queue/memory stats and own name through its object
// surface. It takes the SURFACE rather than a binding, so the same reading
// serves both transports: a gateway client and a p2p client expose the same
// contract, and the numbers the fleet shows cannot differ by transport. It
// returns a PeerState carrying Status (busy/idle/degraded) computed from the
// queue counts.
func readStats(ctx context.Context, c object.Surface) (*PeerState, string, error) {
	types, err := c.Types()
	if err != nil {
		return nil, "", fmt.Errorf("types: %w", err)
	}
	has := map[string]bool{}
	for _, ty := range types {
		has[ty.Name] = true
	}
	out := &PeerState{}

	// A surface that ERRORS on a read is a broken door, not a navi with an
	// empty queue: report the error rather than a zero that looks like an
	// idle navi (ADR 0019 decision 8). A navi whose gateway has stopped
	// answering fails on the very first read.
	if has["navi_config"] {
		// The navi's own name is a nicety: a principal that may read the
		// queue but not `navi_config` (a policy refusal) is still a reachable
		// navi with a queue; the read is best-effort, a TRANSPORT failure is
		// not.
		objs, _, err := c.List("navi_config", object.Query{Limit: 1})
		if err != nil {
			if !isPolicyRefusal(err) {
				return nil, "", fmt.Errorf("list navi_config: %w", err)
			}
		} else {
			for _, o := range objs {
				if n, ok := o.Fields["name"].(string); ok && n != "" {
					out.NameFromSurface = n
				}
			}
		}
	}

	if has["thought"] {
		// Count by status through the declared filter: a bounded read of each
		// state is enough for a glance (the UX doc's stats are counts, not a
		// full table).
		count := func(status string) (int, error) {
			n := 0
			cursor := ""
			for page := 0; page < 50; page++ {
				objs, next, err := c.List("thought", object.Query{
					Filter: map[string]any{"status": status},
					Cursor: cursor,
					Limit:  500,
				})
				if err != nil {
					return n, fmt.Errorf("list thought (status %s): %w", status, err)
				}
				n += len(objs)
				if next == "" {
					break
				}
				cursor = next
			}
			return n, nil
		}
		running, err := count("running")
		if err != nil {
			return nil, "", err
		}
		pending, err := count("pending")
		if err != nil {
			return nil, "", err
		}
		awaiting, err := count("awaiting_input")
		if err != nil {
			return nil, "", err
		}
		qs := &QueueStats{Running: running, Pending: pending, Awaiting: awaiting}
		out.Queue = qs
		if qs.Running > 0 || qs.Awaiting > 0 {
			out.Status = StatusBusy
		} else {
			out.Status = StatusIdle
		}
	} else {
		out.Status = StatusIdle
	}

	if has["memory"] {
		// The memory count is a GLANCE, and a principal may be refused
		// `read:memory` while the queue is readable — the surface still
		// exposes the type, so the navi is busy/idle on its queue, and the
		// memory cell is `—` rather than the whole peer going degraded.
		ms := &MemoryStats{HasMemory: false}
		objs, _, err := c.List("memory", object.Query{Limit: 500})
		if err == nil {
			ms.HasMemory = true
			ms.Notes = len(objs)
		} else if !isPolicyRefusal(err) {
			return nil, "", fmt.Errorf("list memory: %w", err)
		}
		out.Memory = ms
	}
	return out, out.NameFromSurface, nil
}

// isMultiaddr reports whether an endpoint names a libp2p multiaddress rather
// than an HTTP url — the SHAPE that selects the p2p portal binding. It is a
// leading slash: every multiaddress is rooted (`/ip4/...`, `/dns4/...`,
// `/p2p/...`), and no http url is.
func isMultiaddr(endpoint string) bool {
	return strings.HasPrefix(strings.TrimSpace(endpoint), "/")
}

// p2pAddrInfo resolves a discovered navi's dial target from the facts its
// assertion carried: every advertised multiaddress plus its PeerID. An address
// that already names a PeerID (`.../p2p/<id>`) supplies it; a bare transport
// address is paired with the assertion's own PeerID, which is the common case
// because a libp2p host advertises transport addresses and the PeerID
// separately. A malformed address is skipped rather than fatal — one bad
// address must not make a reachable navi undialable — and the target is
// refused only when nothing at all names a peer.
func p2pAddrInfo(peerID string, addrs []string, endpoint string) (peer.AddrInfo, error) {
	candidates := addrs
	if len(candidates) == 0 && strings.TrimSpace(endpoint) != "" {
		candidates = []string{endpoint}
	}
	out := peer.AddrInfo{}
	var bare []multiaddr.Multiaddr
	for _, a := range candidates {
		ma, err := multiaddr.NewMultiaddr(strings.TrimSpace(a))
		if err != nil {
			continue
		}
		if ai, err := peer.AddrInfoFromP2pAddr(ma); err == nil {
			if out.ID == "" {
				out.ID = ai.ID
			}
			if ai.ID == out.ID {
				out.Addrs = append(out.Addrs, ai.Addrs...)
			}
			continue
		}
		bare = append(bare, ma)
	}
	if out.ID == "" && strings.TrimSpace(peerID) != "" {
		id, err := peer.Decode(strings.TrimSpace(peerID))
		if err != nil {
			return peer.AddrInfo{}, fmt.Errorf("peer id %q: %w", peerID, err)
		}
		out.ID = id
	}
	out.Addrs = append(out.Addrs, bare...)
	if out.ID == "" {
		return peer.AddrInfo{}, fmt.Errorf("discovered navi has no PeerID and no address naming one")
	}
	return out, nil
}

// credentialSource turns a credential REFERENCE into the CredentialSource a
// gateway client presents: a bearer token read from the named environment
// variable, a signed request from a principal + key file + key id, or nil (the
// client presents nothing).
func credentialSource(c *Credential) (portal.CredentialSource, error) {
	if c == nil {
		return nil, nil
	}
	if c.TokenEnv != "" {
		token := strings.TrimSpace(os.Getenv(c.TokenEnv))
		if token == "" {
			return nil, fmt.Errorf("credential: environment variable %s is empty", c.TokenEnv)
		}
		return gateway.BearerToken(token), nil
	}
	if c.Principal == "" || c.Key == "" || c.KeyID == "" {
		return nil, fmt.Errorf("credential: incomplete reference")
	}
	keyPath := expandHome(c.Key)
	who, err := principal.Parse(c.Principal)
	if err != nil {
		return nil, err
	}
	key, err := gateway.LoadEd25519Key(keyPath)
	if err != nil {
		return nil, err
	}
	return gateway.Ed25519Signer(who, c.KeyID, key)
}

// p2pCredential turns the SAME credential REFERENCE into the stream-shaped
// presenter the p2p client uses — one identity, two transports (ADR 0072
// decision 6). It signs the ATTACHMENT's canonical message
// (`gateway.CanonicalStreamAuth`: the verb "attach" and the timestamp), because
// a stream has no method or path to bind and the credential rides inside the
// frame it would otherwise have to sign (ADR 0073). A nil reference presents
// nothing, which a fail-closed navi refuses.
func p2pCredential(c *Credential) (p2p.CredentialFunc, error) {
	if c == nil {
		return nil, nil
	}
	if c.TokenEnv != "" {
		token := strings.TrimSpace(os.Getenv(c.TokenEnv))
		if token == "" {
			return nil, fmt.Errorf("credential: environment variable %s is empty", c.TokenEnv)
		}
		return func(time.Time) (portal.Credential, error) {
			return portal.Credential{Scheme: portal.SchemeBearer, Token: token}, nil
		}, nil
	}
	if c.Principal == "" || c.Key == "" || c.KeyID == "" {
		return nil, fmt.Errorf("credential: incomplete reference")
	}
	who, err := principal.Parse(c.Principal)
	if err != nil {
		return nil, err
	}
	key, err := gateway.LoadEd25519Key(expandHome(c.Key))
	if err != nil {
		return nil, err
	}
	keyID := c.KeyID
	return func(now time.Time) (portal.Credential, error) {
		return gateway.SignStream(who, keyID, key, "attach", now.Unix(), nil), nil
	}, nil
}

// expandHome resolves a leading ~/ against the home directory, so a
// credential's key path reads the way the UX doc shows it.
func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// stateStore is the state-dir cache: the last-known peer stats the hub keeps
// while a peer is unreachable (UX doc, "The hub's files and where they live" —
// the state dir holds only non-secret local state).
type stateStore struct {
	path string
}

func newStateStore(path string) *stateStore { return &stateStore{path: path} }

// save writes the current peer states to the cache. A failure is not fatal (the
// hub still runs); the caller may log it.
func (s *stateStore) save(peers []PeerState) {
	data, err := json.MarshalIndent(peers, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	_ = os.WriteFile(s.path, data, 0o644)
}

// load reads the cached peer states, or nil if absent/unreadable.
func (s *stateStore) load() []PeerState {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil
	}
	var peers []PeerState
	if err := json.Unmarshal(data, &peers); err != nil {
		return nil
	}
	return peers
}

// ApplyCache seeds the manager's stale last-known stats from the state cache
// (called once at startup so a down navi shows what the hub remembered before
// the first refresh).
func (m *PeerManager) ApplyCache() {
	if m.state == nil {
		return
	}
	cached := m.state.load()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, cp := range cached {
		st, ok := m.byName[cp.Name]
		if !ok {
			continue
		}
		if cp.Queue != nil || cp.Memory != nil {
			st.Queue = cp.Queue
			st.Memory = cp.Memory
			st.NameFromSurface = cp.NameFromSurface
			st.LastSeen = cp.LastSeen
			st.Stale = true
		}
	}
}

// PeerRows projects the tracked peer states into the TUI's fleet rows (the
// navis tab and the home fleet grid, NAVI-747/748): one row per configured
// peer, in the peer list's order, with the favourite pin read from the hub's
// settings. The conversion lives here so the hub owns the "what is a peer's
// status, queue and memory" answer and portal/tui owns only rendering.
func (m *PeerManager) PeerRows(favourites func(name string) bool) []tui.PeerRow {
	states := m.Peers()
	rows := make([]tui.PeerRow, 0, len(states))
	for _, st := range states {
		row := tui.PeerRow{
			Name:     st.Name,
			Kind:     st.Kind,
			Via:      st.Via,
			Through:  st.Through,
			Endpoint: st.Endpoint,
			Status:   string(st.Status),
			Stale:    st.Stale,
			LastSeen: st.LastSeen,
		}
		if st.Kind == KindRelay {
			row.Scopes = formatScopes(st.Scopes)
		}
		if favourites != nil {
			row.Favourite = favourites(st.Name)
		}
		if st.Kind != KindRelay {
			if st.Queue != nil {
				row.Queue = formatQueueStats(st.Queue)
				row.QueueShort = formatQueueShort(st.Queue)
			}
			if st.Memory != nil && st.Memory.HasMemory {
				row.Memory = itoaPct(st.Memory.Percent)
				row.MemNotes = itoaShort(st.Memory.Notes)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// formatQueueStats renders the queue counts the way the UX doc's home box and
// navis table show them: `2 running · 3 pending`, with awaiting named when
// there is any.
func formatQueueStats(q *QueueStats) string {
	parts := make([]string, 0, 3)
	if q.Running > 0 {
		parts = append(parts, fmt.Sprintf("%d running", q.Running))
	}
	if q.Pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", q.Pending))
	}
	if q.Awaiting > 0 {
		parts = append(parts, fmt.Sprintf("%d awaiting", q.Awaiting))
	}
	if len(parts) == 0 {
		return "0/0"
	}
	return strings.Join(parts, " · ")
}

// formatScopes renders a relay's declared query scopes for the navis table:
// `team/alpha, team/beta`, or `*` when the entry asks for everything it may
// see (an omitted list means `*`, UX doc §2).
func formatScopes(scopes []string) string {
	if len(scopes) == 0 {
		return "*"
	}
	return strings.Join(scopes, ", ")
}

// formatQueueShort renders the compact `running/pending/awaiting` form the
// navis table shows (`2/3`, or `0/0`), the UX doc §2 queue column.
func formatQueueShort(q *QueueStats) string {
	if q.Awaiting > 0 {
		return fmt.Sprintf("%d/%d/%d", q.Running, q.Pending, q.Awaiting)
	}
	return fmt.Sprintf("%d/%d", q.Running, q.Pending)
}

// itoaPct renders a percentage for the memory column.
func itoaPct(n int) string { return fmt.Sprintf("%d%%", n) }

// itoaShort renders a count compactly (`1.2k`) for the notes column.
func itoaShort(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}
