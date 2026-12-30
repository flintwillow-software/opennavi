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

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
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
	// navi (a later slice).
	Via string
	// Endpoint is the peer's url.
	Endpoint string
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
}

// PeerManager is the hub's model of the fleet: every configured peer is
// dialed, and each peer's status/stats are tracked from its surface (ADR 0058
// decision 5; UX doc "The model in one paragraph"). No UI: this is the model
// layer the TUI binds to.
//
// A navi peer is dialed over its gateway stream (`gateway.Client` — the
// unified stream + object surface). A relay peer is a later slice (relay
// discovery, NAVI-752): the model leaves room for it — a relay's state is
// tracked but it exposes no queue/memory stats, and it has no stats here yet.
//
// State-dir cache: the last-known stats are kept on disk while a peer is
// unreachable, refreshed on reconnect, and marked stale with LastSeen.
type PeerManager struct {
	peers  []Peer
	cfg    *Settings
	state  *stateStore
	logf   func(msg string, kv ...any)
	now    func() time.Time
	dialer func(peer Peer) (*gateway.Client, error)
	// discovery is the hub's relay querier (NAVI-752). Nil means no relay is
	// asked: no declared relay, no pinned trust store, or no credential to
	// build a host from — the fail-closed default, which leaves the fleet
	// exactly the hand-listed peers it was before discovery existed.
	discovery *Discovery

	mu     sync.RWMutex
	byName map[string]*PeerState
}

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
	}
	if stateDir != "" {
		m.state = newStateStore(filepath.Join(stateDir, "peer-state.json"))
	}
	m.now = time.Now
	m.dialer = defaultDialer(settings)
	for _, p := range peers {
		m.byName[p.Name] = &PeerState{
			Name:     p.Name,
			Kind:     p.Kind,
			Via:      "local",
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
// fail-closed default for a hub with no trust store or no credential.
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
// for the navis it lists (NAVI-752), and each verified answer joins the fleet
// as a discovered peer. Refresh is safe to call concurrently and is the one
// entry point the TUI's refresh/redial action calls.
func (m *PeerManager) Refresh(ctx context.Context) {
	for _, p := range m.peers {
		m.refreshOne(ctx, p)
	}
	if m.discovery != nil {
		m.mergeDiscovered(m.discovery.Discover(ctx))
	}
	if m.state != nil {
		m.state.save(m.Peers())
	}
}

// mergeDiscovered folds verified discovery answers into the fleet. A relay
// peer's own state is set from its answer (idle when it answered, unreachable
// when it could not be asked); a discovered navi is added under
// `via: relay:<name>` UNLESS the operator has hand-listed a peer of that name
// — the operator's declaration always wins, because a discovery answer is a
// hint and a hand-listed peer is a decision (ADR 0042 decisions 5 and 9). A
// discovered navi is not dialable yet (its assertion carries multiaddresses,
// not a gateway URL, and the navi's p2p portal binding is unbuilt, ADR 0031
// decision 10), so it is recorded unreachable with a reason that says so
// rather than pretending otherwise.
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
				Endpoint: d.Endpoint,
				Scopes:   append([]string(nil), d.Scopes...),
				Status:   StatusUnreachable,
				Reason:   DiscoveryNotDrivable,
				Stale:    true,
				LastSeen: d.Seen,
			}
		}
	}
}

func (m *PeerManager) refreshOne(ctx context.Context, p Peer) {
	if p.IsRelay() {
		// Relay discovery (NAVI-752) is a later slice: the peer is tracked but
		// not dialed for stats yet. The model leaves room for it.
		m.mu.Lock()
		if st, ok := m.byName[p.Name]; ok && st.Status == "" {
			st.Status = StatusUnreachable
		}
		m.mu.Unlock()
		return
	}
	client, err := m.dialer(p)
	if err != nil {
		m.fail(p, StatusUnreachable, err)
		return
	}
	openCtx, cancel := context.WithTimeout(ctx, m.timeout())
	err = client.OpenStream(openCtx)
	cancel()
	if err != nil {
		_ = client.Close()
		m.fail(p, StatusUnreachable, err)
		return
	}
	defer client.Close()

	// Reading the surface is a second failure point: the stream opened but the
	// navi refused the read (a policy refusal, a broken surface) → down, not
	// unreachable. A stream that opened but whose surface errors is "degraded"
	// per the UX doc ("stream open, a door reported failed"), so report that.
	stats, name, serr := readStats(ctx, client)
	if serr != nil {
		m.fail(p, StatusDegraded, serr)
		return
	}
	st := m.success(p, stats, name)
	_ = st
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
func (m *PeerManager) fail(p Peer, status Status, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.byName[p.Name]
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
func (m *PeerManager) success(p Peer, stats *PeerState, name string) PeerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.byName[p.Name]
	if !ok {
		st = &PeerState{Name: p.Name, Kind: p.Kind, Via: "local", Endpoint: p.URL}
		m.byName[p.Name] = st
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
// surface. It returns a PeerState carrying Status (busy/idle/degraded) computed
// from the queue counts.
func readStats(ctx context.Context, c *gateway.Client) (*PeerState, string, error) {
	types, err := c.Types()
	if err != nil {
		return nil, "", fmt.Errorf("types: %w", err)
	}
	has := map[string]bool{}
	for _, ty := range types {
		has[ty.Name] = true
	}
	out := &PeerState{}

	if has["navi_config"] {
		if objs, _, err := c.List("navi_config", object.Query{Limit: 1}); err == nil {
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
		count := func(status string) int {
			n := 0
			cursor := ""
			for page := 0; page < 50; page++ {
				objs, next, err := c.List("thought", object.Query{
					Filter: map[string]any{"status": status},
					Cursor: cursor,
					Limit:  500,
				})
				if err != nil {
					return n
				}
				n += len(objs)
				if next == "" {
					break
				}
				cursor = next
			}
			return n
		}
		qs := &QueueStats{
			Running:  count("running"),
			Pending:  count("pending"),
			Awaiting: count("awaiting_input"),
		}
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
		ms := &MemoryStats{HasMemory: true}
		if objs, _, err := c.List("memory", object.Query{Limit: 500}); err == nil {
			ms.Notes = len(objs)
		}
		out.Memory = ms
	}
	return out, out.NameFromSurface, nil
}

// defaultDialer builds a gateway client for a navi peer, presenting the
// peer's credential reference (or the hub's default credential, or nothing).
func defaultDialer(settings *Settings) func(Peer) (*gateway.Client, error) {
	return func(p Peer) (*gateway.Client, error) {
		if p.IsRelay() {
			return nil, fmt.Errorf("hub: relay peer %q has no gateway", p.Name)
		}
		cred := p.Credential
		if cred == nil && settings != nil {
			cred = settings.DefaultCredential
		}
		src, err := credentialSource(cred)
		if err != nil {
			return nil, err
		}
		return gateway.NewClient(p.URL, src), nil
	}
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
