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
	// Endpoint is the peer's url.
	Endpoint string
	// Status is the honest status word: busy / idle / degraded / down / unreachable.
	Status string
	// Queue is the running/pending/awaiting summary, e.g. "2/3"; empty when the
	// peer exposes none (a relay, or an unreachable navi with no cached stats).
	Queue string
	// Memory is the short-term budget percentage, e.g. "41%".
	Memory string
	// MemNotes is the long-term note count, e.g. "1.2k".
	MemNotes string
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
}

// peersRefresh invokes the hub refresh if one was installed.
func (m *tuiModel) refreshPeers() {
	if m.peersRefresh != nil {
		m.peersRefresh()
	}
	m.loadPeers()
}

// bodyNavis renders the `navis` tab: the fleet directory — every peer the hub
// dials, with kind, status, queue, memory, via, endpoint, and a favourite star
// in the flags gutter (UX doc §2). An empty peer list says the list is empty
// and names the file it reads — not a blank panel.
func (m *tuiModel) bodyNavis(f frame) []string {
	out := []string{
		"",
		" " + m.theme.Title("navis"),
		"",
	}
	if len(m.peers) == 0 {
		out = append(out,
			" "+m.theme.Subtle("no peers configured."),
			"",
			" "+m.theme.Subtle("add navis and relays to ")+m.theme.Title(peersPathHint()),
		)
		return padBody(out, f.bodyHeight())
	}

	const (
		kName = 16
		kKind = 6
		kSt   = 10
		kQ    = 6
		kMem  = 6
	)
	header := "   " + fit("peer", kName) + " " + fit("kind", kKind) + " " + fit("status", kSt) +
		" " + fit("queue", kQ) + " " + fit("memory", kMem) + " " + "via" + "  endpoint"
	out = append(out, " "+m.theme.Subtle(header))
	out = append(out, " "+m.theme.Subtle(strings.Repeat("─", minInt(f.innerWidth()-2, len(header)+24))))

	rowH := f.bodyHeight() - len(out)
	if rowH < 1 {
		return out
	}
	start := 0
	if m.navisSel >= rowH {
		start = m.navisSel - rowH + 1
	}
	for i := start; i < len(m.peers) && len(out) < f.bodyHeight(); i++ {
		p := m.peers[i]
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
		line := " " + mark + star + " " + fit(sanitizeLine(p.Name), kName) + " " +
			fit(sanitizeLine(p.Kind), kKind) + " " + fit(statusWord(status), kSt) + " " +
			fit(p.Queue, kQ) + " " + fit(p.Memory, kMem) + " " + sanitizeLine(p.Via) + "  " + sanitizeLine(p.Endpoint)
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
// the favourite pin. `esc` leaves to the tab bar (the generic path handles the
// digits and `?`).
func (m *tuiModel) navisKey(k tea.KeyMsg) bool {
	switch k.String() {
	case "up", "k":
		if m.navisSel > 0 {
			m.navisSel--
		}
	case "down", "j":
		if m.navisSel < len(m.peers)-1 {
			m.navisSel++
		}
	case "r":
		m.refreshPeers()
		m.status = "refreshed peers"
	case "f":
		if m.navisSel >= 0 && m.navisSel < len(m.peers) {
			p := &m.peers[m.navisSel]
			if m.favouriteToggle != nil {
				p.Favourite = m.favouriteToggle(p.Name)
			} else {
				p.Favourite = !p.Favourite
			}
			m.status = "favourite " + p.Name
			if p.Favourite {
				m.status = "starred " + p.Name
			}
		}
	default:
		return false
	}
	return false
}
