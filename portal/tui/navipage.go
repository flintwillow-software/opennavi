package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// ModeNaviPage is the pushed navi page (UX doc §2a "Navi page — one navi, in
// full"): the screen reached from a home box or a navis row. It is one navi in
// full — its queue DAG, its running thought, its queue table and its read-only
// config — the four regions stacked top to bottom, the same four the navi
// itself would show.
//
// A down/unreachable navi draws every data region as a dashed box saying
// `not connected` rather than hiding it: the shape is the same whether the
// navi is up or not.

// naviRegion names one of the page's four regions, in tab order.
type naviRegion int

const (
	naviRegionDAG naviRegion = iota
	naviRegionRunning
	naviRegionQueue
	naviRegionConfig
	naviRegionCount
)

// naviRegionLabels is the label each region's rule carries.
var naviRegionLabels = [naviRegionCount]string{"dag", "running", "queue", "config"}

// naviPageDown reports whether the page's navi is down/unreachable, so its
// data regions draw the dashed `not connected` shape. A navi with no status
// yet is treated as unreachable (honest: the hub has not heard from it).
func (m *tuiModel) naviPageDown() bool {
	// Re-resolve the page's peer from the last loaded fleet so the page
	// follows the peer's state (a reconnect is reflected without re-opening).
	if m.naviPage.Name != "" {
		for _, p := range m.peers {
			if p.Name == m.naviPage.Name {
				m.naviPage = p
				break
			}
		}
	}
	switch m.naviPage.Status {
	case "busy", "idle", "degraded":
		return false
	}
	return true
}

// naviPageRunningID is the thought the running region shows: the running thought
// on the attached navi (or the remembered one when nothing is running, so the
// last conversation stays readable). Empty when there is nothing to show.
func (m *tuiModel) naviPageRunningID() string {
	if id, ok := m.firstRunning(); ok {
		return id
	}
	if m.liveID != "" && m.isOnPage(m.liveID) {
		return m.liveID
	}
	if id, ok := m.firstAwaiting(); ok {
		return id
	}
	return ""
}

// naviPageKey routes the keyboard on the pushed navi page (UX doc §2a):
// `tab` / `l` / `h` move between the four regions, `esc` returns to the tab it
// came from, `n` enqueues on this navi, `a` opens the action menu. Within the
// DAG region the arrows walk the chain diagram's dependency edges (the shared
// chain-grid key handler); within the running region the arrows scroll the
// conversation and typing steers it.
func (m *tuiModel) naviPageKey(k tea.KeyMsg) bool {
	if matchesAny(k, m.keys.Quit) {
		return true
	}
	// While the steer box owns the keyboard, every printable rune is text.
	if m.inputFocused && naviRegion(m.naviRegion) == naviRegionRunning && m.naviRunningSteerable() {
		return m.conversationKey(k)
	}
	switch k.String() {
	case "esc", "escape":
		m.leaveNaviPage()
		return false
	case "tab":
		m.naviRegion = (m.naviRegion + 1) % int(naviRegionCount)
		return false
	case "shift+tab":
		m.naviRegion = (m.naviRegion + int(naviRegionCount) - 1) % int(naviRegionCount)
		return false
	case "n":
		m.startEnqueue()
		return false
	case "a":
		m.openActionMenu()
		return false
	}
	switch naviRegion(m.naviRegion) {
	case naviRegionRunning:
		// A steerable thought: the first printable rune starts steering it —
		// typing into a run conversation must not be eaten by the region's
		// h/l walk. `tab`/`shift+tab` still move between regions.
		if len(k.Runes) > 0 {
			if id := m.naviPageRunningID(); id != "" && m.naviThoughtSteerable(id) {
				m.enterNaviSteer(id)
				return m.conversationKey(k)
			}
		}
		switch k.String() {
		case "enter":
			if id := m.naviPageRunningID(); id != "" {
				m.enterLive(id)
			}
			return false
		case "l", "right":
			m.naviRegion = (m.naviRegion + 1) % int(naviRegionCount)
			return false
		case "h", "left":
			m.naviRegion = (m.naviRegion + int(naviRegionCount) - 1) % int(naviRegionCount)
			return false
		}
		if chatHandles(k) {
			m.chat.update(k)
			return false
		}
	case naviRegionDAG:
		// In the DAG region the ARROWS belong to the chain diagram (left/right
		// walk dependency edges, up/down the grid) — the shared chain-grid
		// key handler — so region movement there is `tab` / `shift+tab` only.
		if k.String() == "enter" {
			if id, ok := m.chainSelected(m.gridFor()); ok {
				m.selectChain(id)
				m.open(id)
			}
			return false
		}
		return m.chainKey(k)
	case naviRegionQueue:
		switch k.String() {
		case "l", "right":
			m.naviRegion = (m.naviRegion + 1) % int(naviRegionCount)
			return false
		case "h", "left":
			m.naviRegion = (m.naviRegion + int(naviRegionCount) - 1) % int(naviRegionCount)
			return false
		case "up", "k":
			if m.sel > 0 {
				m.sel--
			}
			return false
		case "down", "j":
			if m.sel < len(m.list.Rows)-1 {
				m.sel++
			}
			return false
		case "enter":
			if len(m.list.Rows) > 0 {
				if id, ok := m.focused(); ok {
					m.open(id)
				}
			}
			return false
		}
	case naviRegionConfig:
		switch k.String() {
		case "l", "right":
			m.naviRegion = (m.naviRegion + 1) % int(naviRegionCount)
			return false
		case "h", "left":
			m.naviRegion = (m.naviRegion + int(naviRegionCount) - 1) % int(naviRegionCount)
			return false
		}
	}
	return false
}

// naviRunningSteerable reports whether the running region's thought takes a
// steer box (the ADR 0049 decision 3 rule: pending, running, paused, awaiting).
func (m *tuiModel) naviRunningSteerable() bool {
	id := m.naviPageRunningID()
	return id != "" && m.naviThoughtSteerable(id)
}

// naviThoughtSteerable reports whether a thought's lifecycle is one that takes
// a message.
func (m *tuiModel) naviThoughtSteerable(id string) bool {
	switch m.statusOf(id) {
	case "pending", "running", "paused", "awaiting_input", "preempted", "blocked":
		return true
	}
	return false
}

// enterNaviSteer focuses the steer box on the running region's thought and
// loads its conversation into the shared chat component.
func (m *tuiModel) enterNaviSteer(id string) {
	m.naviSteerID = id
	m.loadTranscript(id)
	m.inputFocused = true
}

// leaveNaviPage returns from the pushed navi page to the tab it came from —
// home when it was opened from a box, navis when it was opened from a row.
func (m *tuiModel) leaveNaviPage() {
	from := m.tabFrom
	m.tabFrom = -1
	if from < 0 {
		from = tabHome
	}
	m.inputFocused = false
	m.goTab(from)
}

// openNavipage pushes the navi page for a peer: records the peer, remembers
// the tab it was opened from (so `esc` returns there), focuses the DAG region
// and re-derives the tracked thought (the queue may have moved).
func (m *tuiModel) openNavipage(p PeerRow) {
	m.naviPage = p
	m.tabFrom = m.activeTab()
	m.mode = ModeNaviPage
	m.naviRegion = int(naviRegionDAG)
	m.naviSteerID = ""
	m.inputFocused = false
	// A navi page IS "attach to this peer" (ADR 0077 decision 1): the page's
	// DAG, running region, queue and config are that peer's own stream, so
	// the page reads through it, and its steer/enqueue writes go to it. A
	// peer the fleet has no stream for yet asks the caller to dial one (the
	// hub runtime's Attach hook); without a hook the page draws `not
	// connected`, as the UX doc says for a down navi.
	if m.peerForNavi(p.Name) == nil {
		if m.attachHook != nil {
			if ps, err := m.attachHook(p.Name); err == nil && ps.Stream != nil {
				m.SetPeerStreams(append(m.currentFleetStreams(), ps))
			} else if err != nil {
				m.status = "attach " + p.Name + ": " + err.Error()
			}
		}
	}
	if m.peerForNavi(p.Name) != nil {
		m.AttachPeer(p.Name)
	}
	m.trackRunning("")
}

// startEnqueue begins the staged enqueue flow (prompt → priority → defer).
func (m *tuiModel) startEnqueue() {
	m.enqueue = true
	m.inputID = ""
	m.stage = 0
	m.input = m.input.Reset()
	m.enqueueFromTab = m.activeTab()
	m.mode = ModeInput
}

// naviPageSummary is the footer text on the pushed navi page: the chain/thought
// count the page is showing.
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

// ── rendering ───────────────────────────────────────────────────────────

// bodyNaviPage renders the four regions stacked top to bottom. A down navi
// draws every data region as a dashed `not connected` box — the shape stays,
// the data does not.
func (m *tuiModel) bodyNaviPage(f frame) []string {
	w := f.innerWidth()
	h := f.bodyHeight()
	p := m.naviPage
	out := []string{" " + m.theme.Title(sanitizeLine(p.Name)+" · "+statusWord(p.Status))}
	if h > 1 {
		out = append(out, m.theme.Subtle(" "+strings.Repeat("─", maxInt(1, w-1))))
	}
	down := m.naviPageDown()

	// Split what is left across the four regions: each region's label costs a
	// row, the regions share the rest. The DAG and the running conversation
	// get the most; config and queue a compact window.
	avail := h - len(out)
	if avail < 0 {
		avail = 0
	}
	const labelRows = int(naviRegionCount)
	body := avail - labelRows
	if body < 0 {
		body = 0
	}
	heights := naviRegionHeights(body, down, naviRegion(m.naviRegion))

	for r := naviRegion(0); r < naviRegionCount; r++ {
		mark := " "
		if r == naviRegion(m.naviRegion) {
			mark = m.theme.Marker("▸")
		}
		out = append(out, " "+mark+m.theme.Subtle(naviRegionLabels[r]))
		rh := heights[r]
		if rh <= 0 {
			continue
		}
		if down {
			out = append(out, m.dashedNotConnected(w, rh)...)
			continue
		}
		switch r {
		case naviRegionDAG:
			out = append(out, m.naviPageDAG(w, rh)...)
		case naviRegionRunning:
			out = append(out, m.naviPageRunning(w, rh)...)
		case naviRegionQueue:
			out = append(out, m.naviPageQueue(w, rh)...)
		case naviRegionConfig:
			out = append(out, m.naviPageConfig(w, rh)...)
		}
	}
	return padBody(clipBody(out, h), h)
}

// naviRegionHeights divides the body rows across the four regions. The
// surplus beyond each region's floor is shared by WEIGHT (the DAG and the
// running conversation get the most: 4 : 3 : 2 : 1) rather than given wholly
// to one region, so every region shows real content at a normal terminal
// size. The focused region's floor is larger (3 rows) than the others' (1
// row) so tabbing to a region visibly opens it up. A down navi needs only 3
// rows per dashed box.
func naviRegionHeights(body int, down bool, focused naviRegion) [naviRegionCount]int {
	var h [naviRegionCount]int
	if body <= 0 {
		return h
	}
	if down {
		each := body / int(naviRegionCount)
		if each > 3 {
			each = 3
		}
		for i := range h {
			h[i] = each
		}
		return h
	}
	// Floors first.
	remaining := body
	for r := naviRegion(0); r < naviRegionCount; r++ {
		floor := 1
		if r == focused {
			floor = 3
		}
		if remaining < floor {
			floor = remaining
		}
		h[r] = floor
		remaining -= floor
	}
	// Share the surplus by weight.
	weights := [naviRegionCount]int{4, 3, 2, 1}
	total := 0
	for _, w := range weights {
		total += w
	}
	left := remaining
	for r := naviRegion(0); r < naviRegionCount && left > 0; r++ {
		add := remaining * weights[r] / total
		if add > left {
			add = left
		}
		h[r] += add
		left -= add
	}
	sum := 0
	for _, v := range h {
		sum += v
	}
	h[focused] += body - sum
	return h
}

// dashedNotConnected draws the dashed `not connected` box a down navi's data
// regions share: the region's shape, its data absent, and the age it was last
// seen when the hub knows it.
func (m *tuiModel) dashedNotConnected(width, rows int) []string {
	if rows <= 0 {
		return nil
	}
	if width < 8 {
		width = 8
	}
	msg := "not connected"
	if m.naviPage.Stale {
		msg = "not connected · last seen"
		if !m.naviPage.LastSeen.IsZero() {
			now := m.nowNow()
			msg += " " + shortAge(now.Sub(m.naviPage.LastSeen))
		}
	}
	inner := width - 4
	if inner < 1 {
		inner = 1
	}
	top := m.theme.Subtle("┄" + strings.Repeat("┄", maxInt(1, width-2)) + "┄")
	line := m.theme.Subtle("┆ " + fit(truncate(msg, inner, "…"), inner) + " ┆")
	out := []string{top, line}
	if rows > 2 {
		out = append(out, m.theme.Subtle("┆ "+fit("", inner)+" ┆"))
	}
	if rows > 3 {
		out = out[:rows-1]
		for len(out) < rows-1 {
			out = append(out, m.theme.Subtle("┆ "+fit("", inner)+" ┆"))
		}
		out = append(out, top)
	} else if rows == 1 {
		out = out[:1]
	} else if rows == 2 {
		out = out[:2]
	}
	return out
}

// naviPageDAG renders the page's DAG region: the chain grid scoped to this
// navi's queue, drawn by the shared chain-grid renderer into `rows` lines.
// The grid's own windowing keeps the selected chain on screen.
func (m *tuiModel) naviPageDAG(width, rows int) []string {
	if m.gridFor() == nil {
		return fitN([]string{" " + m.theme.Subtle("no active chain")}, width, rows)
	}
	sub := newFrame(width, rows+frameChromeRowsFor(m.theme), m.theme)
	lines := m.bodyHome(sub)
	return fitN(lines, width, rows)
}

// naviPageRunning renders the running region: the running thought's
// conversation through the shared chat component, with the steer box (the
// frame's editor) only when the thought is still active.
func (m *tuiModel) naviPageRunning(width, rows int) []string {
	id := m.naviPageRunningID()
	if id == "" {
		return fitN([]string{" " + m.theme.Subtle("nothing running")}, width, rows)
	}
	if m.chatThought != id {
		// The chat component is shared; load this thought's transcript into it
		// when the region first shows it.
		m.loadTranscript(id)
	}
	sub := newFrame(width, rows+frameChromeRowsFor(m.theme), m.theme)
	m.chat.setSize(width, rows)
	return fitN(m.chatLines(sub, width, rows), width, rows)
}

// naviPageQueue renders this navi's thought table — the same grid the queue
// tab draws (bodyListFor), windowed to `rows`.
func (m *tuiModel) naviPageQueue(width, rows int) []string {
	sub := newFrame(width, rows+frameChromeRowsFor(m.theme), m.theme)
	lines := m.bodyListFor(sub)
	return fitN(lines, width, rows)
}

// naviPageConfig renders the read-only `navi_config` singleton the settings
// tab renders (NAVI-705): the navi's own config lives on its page now.
func (m *tuiModel) naviPageConfig(width, rows int) []string {
	if m.naviConfig == nil && !m.configLoaded {
		m.loadNaviConfig()
	}
	if m.naviConfig == nil {
		msg := "no configuration reported"
		if m.configErr != nil {
			msg = "navi_config read failed: " + sanitizeLine(m.configErr.Error())
		}
		return fitN([]string{" " + m.theme.Subtle(msg)}, width, rows)
	}
	sub := newFrame(width, rows+frameChromeRowsFor(m.theme), m.theme)
	return fitN(m.settingsLines(sub), width, rows)
}

// fitN pads or clips a region's lines to exactly rows rows, each fitted to
// width columns.
func fitN(lines []string, width, rows int) []string {
	if rows <= 0 {
		return nil
	}
	out := make([]string, 0, rows)
	for i := 0; i < rows; i++ {
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		out = append(out, fit(line, maxInt(1, width)))
	}
	return out
}

// frameChromeRowsFor returns how many rows a frame with `theme` will spend on
// chrome at the page's standard shape, so a region frame's bodyHeight is the
// region's rows. It is the constant shape the page uses: tabs, footer and
// their rules (no header, no editor).
func frameChromeRowsFor(theme theme) int {
	return frameTabsRows + frameFooterRows + 2
}

// naviPageInputPrompt is the steer box label in the running region: `reply ›`
// for an awaiting conversation, `steer ›` otherwise (the same vocabulary as
// the `current` tab).
func (m *tuiModel) naviPageInputPrompt() string {
	if m.naviSteerID != "" && m.statusOf(m.naviSteerID) == "awaiting_input" {
		return "reply ›"
	}
	return "steer ›"
}

// nowNow is the page's clock: the model's installed clock when there is one,
// else the wall clock.
func (m *tuiModel) nowNow() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// openNavipageForTest enters the navi page on a synthetic "up" peer for the
// chain-grid tests (the grid lives in the page's DAG region since NAVI-747/748).
func (m *tuiModel) openNavipageForTest(name string) {
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: name, Kind: "navi", Via: "local", Status: "busy"}}
	}, nil)
	m.naviPage = PeerRow{Name: name, Kind: "navi", Via: "local", Status: "busy"}
	m.mode = ModeNaviPage
	m.naviRegion = int(naviRegionDAG)
	m.trackRunning("")
}
