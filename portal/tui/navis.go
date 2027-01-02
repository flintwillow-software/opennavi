package tui

import (
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// PeerRow is one row of the navis tab — a configured peer the hub dials and
// its tracked state. It is deliberately a plain data struct so portal/tui
// never imports the hub package: the caller (cmd/opennavi, the hub) fills
// these from hub.PeerState and hands them over with SetPeers.
type PeerRow struct {
	// Name is the peer's label from the peer entry.
	Name string
	// Kind is "navi" or "relay".
	Kind string
	// Via is "local" for a configured peer, "relay:<name>" for a discovered one.
	Via string
	// Through is the tier boundary a row crossed: the DECLARED upstream relay
	// name for a relay the operator reaches through another one (ADR 0075 D3),
	// or the forwarding relay's PeerID for a discovered navi whose assertion
	// reached the answering relay by a forward (ADR 0075 D4). Empty when the
	// row crossed no tier. Provenance, like Via.
	Through string
	// Endpoint is the peer's url.
	Endpoint string
	// Status is the honest status word: busy / idle / degraded / down / unreachable.
	Status string
	// Queue is the running/pending/awaiting summary, e.g. "2/3"; empty when the
	// peer exposes none (a relay, or an unreachable navi with no cached stats).
	Queue string
	// QueueShort is the compact `running/pending/awaiting` form the navis
	// TABLE shows (`2/3`); Queue is the descriptive form the home box shows
	// (`2 running · 3 pending`). When QueueShort is empty the table falls back
	// to Queue.
	QueueShort string
	// Memory is the short-term budget percentage, e.g. "41%".
	Memory string
	// MemNotes is the long-term note count, e.g. "1.2k".
	MemNotes string
	// Scopes is a relay's declared query scopes, e.g. "team/alpha, team/beta"
	// (or "*"). A relay row shows this instead of queue/memory (UX doc §2);
	// empty for a navi.
	Scopes string
	// Favourite is the local pin (the star in the flags gutter).
	Favourite bool
	// Stale marks cached last-known stats (the peer is unreachable).
	Stale bool
	// LastSeen is when the hub last heard from the peer, so a stale row can
	// show its age (`down · last seen 4m`) rather than a blank that looks like
	// zero. Zero when unknown.
	LastSeen time.Time
}

// SetPeers installs the fleet directory the navis tab renders and the callback
// that refreshes it (the hub's PeerManager.Refresh, typically). It is how the
// hub feeds the TUI without portal/tui importing hub (the transport stays the
// portal seam; the peer list is hub-owned data the caller supplies).
//
// A favourite toggle (`f` on the navis tab, UX doc §2) is persisted by the
// caller through SetFavouriteToggle when one is installed; without one the
// pin is local to this process.
func (m *tuiModel) SetPeers(peers func() []PeerRow, refresh func()) {
	m.peersFn = peers
	m.peersRefresh = refresh
	m.loadPeers()
}

// SetClipper installs the callback the navis-tab `c` uses to copy a peer's
// connect command to the terminal clipboard. Without one, `c` puts the command
// on the status line so it can be typed or copied by hand — never a silent
// no-op.
func (m *tuiModel) SetClipper(clip func(text string)) {
	m.clipper = clip
}

// SetFavouriteToggle installs the callback a navis-tab `f` uses to persist a
// pin (the hub's Settings.ToggleFavourite + SaveSettings) and to tell the
// caller the new state. The callback returns the new pinned state. Without
// one, `f` toggles only this process's row.
func (m *tuiModel) SetFavouriteToggle(toggle func(name string) bool) {
	m.favouriteToggle = toggle
}

// loadPeers pulls the current fleet rows from the supplied callback when the
// navis tab is entered (or on refresh). No callback means the navis tab has
// nothing to show and says so.
func (m *tuiModel) loadPeers() {
	if m.peersFn == nil {
		m.peers = nil
		return
	}
	m.peers = m.peersFn()
	// Fold the hub's fresh status into the fleet state so the cross-navi
	// tables mark a down peer stale (and clear it when it returns) the moment
	// the fleet rows change (ADR 0077 decision 3).
	for _, p := range m.peers {
		if st, ok := m.peersByName[p.Name]; ok {
			if p.Status != "" {
				st.Status = p.Status
			}
			if !p.LastSeen.IsZero() {
				st.updatedAt = p.LastSeen
			}
		}
	}
}

// peersRefresh invokes the hub refresh if one was installed.
func (m *tuiModel) refreshPeers() {
	if m.peersRefresh != nil {
		m.peersRefresh()
	}
	m.loadPeers()
}

// navisRows returns the rows the navis tab shows: the peer list narrowed by
// the active navis filter (NAVI-748), in the list's order.
func (m *tuiModel) navisRows() []PeerRow {
	return m.navisFilter.apply(m.peers)
}

// bodyNavis renders the `navis` tab: the fleet directory — every configured
// peer with peer, kind, status, queue, memory, mem, via and endpoint (UX doc
// §2), a favourite star in the flags gutter, and a relay's scopes in place of
// the queue/memory columns it has none of. An empty peer list says the list is
// empty and names the file it reads; a filter that empties it names the filter.
func (m *tuiModel) bodyNavis(f frame) []string {
	rows := m.navisRows()
	out := []string{
		"",
		" " + m.theme.Title("navis"),
		"",
	}
	if m.filtering && m.mode == ModeNavis {
		out = append(out, " "+m.theme.Title("/")+" "+m.filterInput+m.theme.Subtle("_"))
		out = append(out, " "+m.theme.Subtle("status: kind: via: name: — enter apply · esc cancel"))
	}
	if len(m.peers) == 0 {
		out = append(out,
			" "+m.theme.Subtle("no peers configured."),
			"",
			" "+m.theme.Subtle("add navis and relays to ")+m.theme.Title(peersPathHint()),
		)
		return padBody(out, f.bodyHeight())
	}
	if len(rows) == 0 && m.navisFilter.active() {
		return padBody(append(out, " "+m.theme.Subtle("(no match for "+m.navisFilter.describe()+")")), f.bodyHeight())
	}

	const (
		kName  = 14
		kKind  = 6
		kSt    = 12
		kQ     = 10
		kMem   = 6
		kNotes = 6
	)
	header := "   " + fit("peer", kName) + " " + fit("kind", kKind) + " " + fit("status", kSt) +
		" " + fit("queue", kQ) + " " + fit("memory", kMem) + " " + fit("mem", kNotes) +
		" " + "via" + "  endpoint"
	out = append(out, " "+m.theme.Subtle(header))
	out = append(out, " "+m.theme.Subtle(strings.Repeat("─", minInt(f.innerWidth()-2, len(header)+24))))

	rowH := f.bodyHeight() - len(out)
	if rowH < 1 {
		return out
	}
	if m.navisSel >= len(rows) {
		m.navisSel = len(rows) - 1
	}
	if m.navisSel < 0 {
		m.navisSel = 0
	}
	start := 0
	if m.navisSel >= rowH {
		start = m.navisSel - rowH + 1
	}
	for i := start; i < len(rows) && len(out) < f.bodyHeight(); i++ {
		p := rows[i]
		mark := " "
		if i == m.navisSel {
			mark = "▸"
		}
		star := " "
		if p.Favourite {
			star = "★"
		}
		status := p.Status
		if p.Stale {
			status += " · stale"
		}
		qCell, memCell, notesCell := p.Queue, p.Memory, p.MemNotes
		if p.QueueShort != "" {
			qCell = p.QueueShort
		}
		if p.Kind == "relay" {
			// A relay has no queue or memory: its row shows its declared
			// scopes instead (UX doc §2).
			qCell, memCell, notesCell = p.Scopes, "—", "—"
			if qCell == "" {
				qCell = "—"
			}
		}
		via := sanitizeLine(p.Via)
		if p.Through != "" {
			// The tier boundary is drawn BESIDE via, never in place of it: a
			// row can be both discovered through a relay and forwarded by one
			// (ADR 0075 D4), and collapsing the two would hide which relay the
			// hub actually asked.
			via += " through " + sanitizeLine(p.Through)
		}
		line := " " + mark + star + " " + fit(sanitizeLine(p.Name), kName) + " " +
			fit(sanitizeLine(p.Kind), kKind) + " " + fit(statusWord(status), kSt) + " " +
			fit(sanitizeLine(qCell), kQ) + " " + fit(sanitizeLine(memCell), kMem) + " " +
			fit(sanitizeLine(notesCell), kNotes) + " " +
			via + "  " + sanitizeLine(p.Endpoint)
		out = append(out, " "+truncate(line, f.innerWidth()-2, "…"))
	}
	return padBody(out, f.bodyHeight())
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// padBody pads a body to exactly h rows so the frame's regions align.
func padBody(out []string, h int) []string {
	for len(out) < h {
		out = append(out, "")
	}
	return out
}

// statusWord is the honest word for a status (colour is never the only signal).
// An unknown status is passed through rather than blanked.
func statusWord(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// peersPathHint is where the peer list lives (ADR 0058 decision 5): a hint for
// the empty state's message. It avoids importing hub by mirroring its layout:
// <config>/peers.yaml.
func peersPathHint() string {
	if p := strings.TrimSpace(os.Getenv("NAVI_PEERS")); p != "" {
		return p
	}
	if d := strings.TrimSpace(os.Getenv("NAVI_CONFIG_DIR")); d != "" {
		return d + "/peers.yaml"
	}
	return "<config>/peers.yaml"
}

// navisKey is the navis tab's keyboard: walk the fleet rows, refresh, toggle
// the favourite pin, copy the connect command, and open the filter bar
// (NAVI-748; UX doc §2). `esc` clears an active filter (or leaves to the tab
// bar via the generic path when none is set).
func (m *tuiModel) navisKey(k tea.KeyMsg) bool {
	// Quit is handled here for the same reason home's grid handles it: the
	// tab dispatches to this handler before the shared keymap switch.
	if matchesAny(k, m.keys.Quit) {
		return true
	}
	rows := m.navisRows()
	switch k.String() {
	case "up", "k":
		if m.navisSel > 0 {
			m.navisSel--
		}
	case "down", "j":
		if m.navisSel < len(rows)-1 {
			m.navisSel++
		}
	case "enter":
		if m.navisSel >= 0 && m.navisSel < len(rows) {
			m.openNavipage(rows[m.navisSel])
		}
	case "r":
		m.refreshPeers()
		m.status = "refreshed peers"
	case "f":
		if m.navisSel >= 0 && m.navisSel < len(rows) {
			p := rows[m.navisSel]
			pin := !p.Favourite
			if m.favouriteToggle != nil {
				pin = m.favouriteToggle(p.Name)
			}
			// Reflect the new state on the loaded row so the star updates
			// without a relist when the caller has no callback installed.
			for i := range m.peers {
				if m.peers[i].Name == p.Name {
					m.peers[i].Favourite = pin
					break
				}
			}
			m.status = "favourite " + p.Name
			if pin {
				m.status = "starred " + p.Name
			}
		}
	case "c":
		if m.navisSel >= 0 && m.navisSel < len(rows) {
			m.copyConnectCommand(rows[m.navisSel])
		}
	case "/":
		m.filtering = true
		m.filterInput = m.navisFilterText
	case "esc", "escape":
		if m.navisFilter.active() {
			m.navisFilter.clear()
			m.navisFilterText = ""
			m.navisSel = 0
			m.status = "filter cleared"
		}
	default:
		return false
	}
	return false
}

// copyConnectCommand copies the line that would attach another hub to this
// peer (UX doc §2): `opennavi portal tui --peer <name>` for a navi. A relay is
// not a portal endpoint, so its row copies nothing and says why rather than
// offering a command that cannot work.
func (m *tuiModel) copyConnectCommand(p PeerRow) {
	if p.Kind == "relay" {
		m.status = "relay " + p.Name + " is a discovery source, not a portal — no connect command"
		return
	}
	cmd := "opennavi portal tui --peer " + p.Name
	if m.clipper != nil {
		m.clipper(cmd)
		m.status = "copied: " + cmd
		return
	}
	m.status = "connect: " + cmd
}

// applyNavisFilterInput parses the filter bar's text into the navis filter.
// A parse error puts the message on the status line and keeps the previous
// filter rather than silently applying half a query.
func (m *tuiModel) applyNavisFilterInput() {
	f, errMsg := parseNavisFilter(m.filterInput)
	if errMsg != "" {
		m.status = "filter: " + errMsg
		return
	}
	m.navisFilter = f
	m.navisFilterText = m.filterInput
	m.navisSel = 0
	if f.active() {
		m.status = "filter: " + f.describe()
	} else {
		m.status = ""
	}
}
