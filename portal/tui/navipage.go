package tui

import (
	tea "github.com/charmbracelet/bubbletea"
)

// ModeNaviPage is the pushed navi page (UX doc §2a). NAVI-747 only gives it
// its entry point — `enter` on a home box or a navis row pushes it — and a
// stub body: the chain grid the old home tab showed, so the push lands on
// something real. NAVI-748 fills the page with its four regions (queue DAG,
// running thought, queue table, read-only config) and the dashed
// `not connected` shape for a down navi.
//
// The key routing here is the chain grid's while the page is a stub: arrows
// walk the chain diagram's dependency edges, `enter` opens the node, `esc`
// returns to the tab it came from.

// naviPageKey routes the keyboard on the pushed navi page stub.
func (m *tuiModel) naviPageKey(k tea.KeyMsg) bool {
	if matchesAny(k, m.keys.Quit) {
		return true
	}
	switch k.String() {
	case "esc", "escape":
		m.leaveNaviPage()
		return false
	case "n":
		m.startEnqueue()
		return false
	case "a":
		m.openActionMenu()
		return false
	}
	return m.chainKey(k)
}

// leaveNaviPage returns from the pushed navi page to the tab it came from —
// home when it was opened from a box, navis when it was opened from a row.
func (m *tuiModel) leaveNaviPage() {
	from := m.tabFrom
	m.tabFrom = -1
	if from < 0 {
		from = tabHome
	}
	m.goTab(from)
}

// bodyNaviPage renders the pushed navi page. The stub is the chain grid.
func (m *tuiModel) bodyNaviPage(f frame) []string {
	return m.bodyHome(f)
}

// openNavipage pushes the navi page for a peer: records the peer, remembers
// the tab it was opened from (so `esc` returns there), and re-derives the
// tracked thought (the queue may have moved).
func (m *tuiModel) openNavipage(p PeerRow) {
	m.naviPage = p
	m.tabFrom = m.activeTab()
	m.mode = ModeNaviPage
	m.trackRunning("")
}

// startEnqueue begins the staged enqueue flow (prompt → priority → defer).
func (m *tuiModel) startEnqueue() {
	m.enqueue = true
	m.inputID = ""
	m.stage = 0
	m.input = m.input.Reset()
	m.mode = ModeInput
}

// naviPageSummary is the footer text on the pushed navi page: the same
// chain/thought count the old home grid reported.
func (m *tuiModel) naviPageSummary() string {
	grid := m.gridFor()
	if grid == nil {
		return ""
	}
	chains := len(grid.tiles)
	nodes := 0
	for _, t := range grid.tiles {
		nodes += t.total
	}
	s := itoa(chains) + " chain"
	if chains != 1 {
		s += "s"
	}
	s += " · " + itoa(nodes) + " thought"
	if nodes != 1 {
		s += "s"
	}
	return s
}

// openNavipageForTest is the test helper for the navi page: it selects a
// synthetic peer and enters the page mode. The chain-grid tests use it because
// the grid moved from home to the page in NAVI-747.
func (m *tuiModel) openNavipageForTest(name string) {
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: name, Kind: "navi", Via: "local", Status: "busy"}}
	}, nil)
	m.naviPage = PeerRow{Name: name, Kind: "navi", Via: "local", Status: "busy"}
	m.mode = ModeNaviPage
	m.trackRunning("")
}
