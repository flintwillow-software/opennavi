package tui

import (
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// The home tab is the fleet grid (NAVI-747; UX doc §1 "Home — your favourite
// navis at a glance"): one box per FAVOURITE navi, a glance at what the fleet
// is doing, never a second queue table. Home answers "what is my fleet doing"
// and shows only status words + stats; the chain grid moved to the navi page
// (NAVI-748), where a single navi's work lives.
//
// The boxes are rendered from the same PeerRow the navis tab renders (the
// hub's PeerManager answers them), so there is one source of truth for a
// peer's status word and stats — a home box is the navis row condensed to
// name, status, queue and memory.

// homeBoxWidth is the natural width of a navi box. The box is a fixed
// skeleton — border, a name row, a queue row, a memory row — so it flows at a
// fixed natural width and a row packs as many boxes as fit (the chain grid's
// packing rule, ADR 0049 decision 2).
const homeBoxWidth = 34

// homeFavourites returns the peer rows the home grid shows: exactly the
// starred (favourite) rows, in the order the peer list declares them. A
// favourite survives its navi being offline, so an unreachable favourite is
// still shown (greyed with its age) rather than dropped. A relay can be
// starred too, but has no queue or memory to glance at — its box shows `—`
// on both stats lines; the navis tab is where the scope is.
func (m *tuiModel) homeFavourites() []PeerRow {
	out := make([]PeerRow, 0, len(m.peers))
	for _, p := range m.peers {
		if p.Favourite {
			out = append(out, p)
		}
	}
	return out
}

// homeUrgencyBand groups boxes so a row never mixes a healthy navi with a
// failing one (UX doc §1: "one row per urgency band, the same packing rule the
// chain grid uses today"). What is running or failing comes first, then idle,
// then down/unreachable, then anything unknown.
func homeUrgencyBand(status string) int {
	switch status {
	case "busy", "degraded":
		return 0
	case "idle":
		return 1
	case "down":
		return 2
	case "unreachable":
		return 3
	}
	return 4
}

// namedBox is one packed box with its resolved peer row.
type namedBox struct {
	row   int // band-row index inside the grid
	name  string
	lines []string
}

// homeGrid is the packed home grid: boxes in pack order and the box indices
// of each row, so the cursor can move left/right across a row and up/down
// between bands.
type homeGrid struct {
	boxes []namedBox
	rows  [][]int
}

// homeGridFor packs the favourite boxes for the frame. It returns nil when
// there is nothing to show (no favourites), which is the empty state the body
// handles.
func (m *tuiModel) homeGridFor(f frame) *homeGrid {
	favs := m.homeFavourites()
	if len(favs) == 0 {
		return nil
	}
	width := f.innerWidth()
	if width < 1 {
		width = 1
	}
	boxW := homeBoxWidth
	if boxW > width {
		boxW = width
	}

	// Sort by urgency band only (stable, so within a band the peer list's
	// order is kept), then pack rows by band.
	order := make([]int, len(favs))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return homeUrgencyBand(favs[order[a]].Status) < homeUrgencyBand(favs[order[b]].Status)
	})

	const gap = 2
	grid := &homeGrid{}
	band := -1
	row := -1
	rowUsed := 0
	rowStarted := false
	for _, idx := range order {
		p := favs[idx]
		b := homeUrgencyBand(p.Status)
		if b != band || (rowStarted && rowUsed+gap+boxW > width) {
			row++
			rowUsed = 0
			rowStarted = false
			band = b
			grid.rows = append(grid.rows, nil)
		}
		if rowStarted {
			rowUsed += gap
		}
		boxIdx := len(grid.boxes)
		grid.boxes = append(grid.boxes, namedBox{
			row:   row,
			name:  p.Name,
			lines: m.homeBoxLines(p, boxW),
		})
		grid.rows[row] = append(grid.rows[row], boxIdx)
		rowUsed += boxW
		rowStarted = true
	}
	return grid
}

// homeBoxLines renders one navi box at width w: a bordered box whose top line
// is the name + a status dot and word, then a queue stats line, then a memory
// stats line. A stale (down/unreachable) navi shows its last-known values
// greyed with the age on the status line rather than a blank that looks like
// zero — `down · last seen 4m`.
func (m *tuiModel) homeBoxLines(p PeerRow, w int) []string {
	if w < 8 {
		w = 8
	}
	inner := w - 4 // "│ " + content + " │"
	if inner < 1 {
		inner = 1
	}
	border := m.theme.border
	topEdge := border("┌" + strings.Repeat("─", w-2) + "┐")
	botEdge := border("└" + strings.Repeat("─", w-2) + "┘")
	wrap := func(content string) string {
		return border("│") + " " + fit(content, inner) + " " + border("│")
	}

	style := func(s string) string {
		if p.Stale {
			return m.theme.Subtle(s)
		}
		return s
	}

	status := p.Status
	if status == "" {
		status = "unreachable"
	}
	word := status
	if p.Stale {
		word = status
		if !p.LastSeen.IsZero() {
			now := time.Now()
			if m.nowFn != nil {
				now = m.nowFn()
			}
			word += " · last seen " + shortAge(now.Sub(p.LastSeen))
		}
	}
	dot := "●"
	switch status {
	case "down", "unreachable":
		dot = "○"
	case "degraded":
		dot = "◐"
	}
	// The word is the contract. On a narrow box the full word would crowd the
	// name off the line; the age suffix goes first, then the name truncates,
	// then the word itself.
	name := sanitizeLine(p.Name)
	wordText := sanitizeLine(word)
	nameW := inner - displayWidth(wordText) - 3 // space + dot + space
	if nameW < 4 {
		// Drop the age suffix: the status word is the part that carries meaning.
		wordText = status
		if p.Stale {
			wordText = status + "·"
		}
		nameW = inner - displayWidth(wordText) - 3
	}
	if nameW < 1 {
		nameW = 1
	}
	if displayWidth(name) > nameW {
		name = truncate(name, nameW, "…")
	}
	room := inner - nameW - 3
	if room < 1 {
		room = 1
	}
	top := fit(name, nameW) + " " + dot + " " + truncate(wordText, room, "…")

	qLine := "—"
	if strings.TrimSpace(p.Queue) != "" {
		qLine = sanitizeLine(p.Queue)
	}
	memLine := "—"
	if strings.TrimSpace(p.Memory) != "" || strings.TrimSpace(p.MemNotes) != "" {
		parts := make([]string, 0, 2)
		if strings.TrimSpace(p.Memory) != "" {
			parts = append(parts, "mem "+sanitizeLine(p.Memory))
		}
		if strings.TrimSpace(p.MemNotes) != "" {
			parts = append(parts, sanitizeLine(p.MemNotes)+" notes")
		}
		memLine = strings.Join(parts, " · ")
	}

	out := make([]string, 0, 5)
	out = append(out, topEdge)
	out = append(out, wrap(style(truncate(top, inner, "…"))))
	out = append(out, wrap(style(truncate(qLine, inner, "…"))))
	out = append(out, wrap(style(truncate(memLine, inner, "…"))))
	out = append(out, botEdge)
	return out
}

// shortAge renders a duration as the compact age the home box and navis row
// use: `4m`, `2h`, `12s`, `3d`.
func shortAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return itoa(int(d/time.Second)) + "s"
	case d < time.Hour:
		return itoa(int(d/time.Minute)) + "m"
	case d < 24*time.Hour:
		return itoa(int(d/time.Hour)) + "h"
	}
	return itoa(int(d/(24*time.Hour))) + "d"
}

// bodyHomeFleet renders the home tab's fleet grid. The empty state (no
// favourites) is a single line naming the navis tab, never an empty grid.
func (m *tuiModel) bodyHomeFleet(f frame) []string {
	h := f.bodyHeight()
	grid := m.homeGridFor(f)
	if grid == nil {
		out := []string{
			"",
			" " + m.theme.Subtle("no favourites yet."),
			"",
			" " + m.theme.Subtle("pick some on the navis tab (2) — ") + m.theme.Title("f") + m.theme.Subtle(" stars a navi"),
		}
		return padBody(out, h)
	}

	// The cursor rests on a box; clamp it when a favourite was unpinned while
	// home was in the background.
	sel := m.homeSel
	if sel < 0 {
		sel = 0
	}
	if sel >= len(grid.boxes) {
		sel = len(grid.boxes) - 1
	}
	m.homeSel = sel

	// Render each row as its box lines side by side.
	rowLines := make([][]string, len(grid.rows))
	for ri, boxIdxs := range grid.rows {
		height := 0
		for _, bi := range boxIdxs {
			if n := len(grid.boxes[bi].lines); n > height {
				height = n
			}
		}
		block := make([]string, 0, height)
		for l := 0; l < height; l++ {
			parts := make([]string, 0, len(boxIdxs)*2)
			for k, bi := range boxIdxs {
				b := grid.boxes[bi]
				line := ""
				if l < len(b.lines) {
					line = b.lines[l]
				}
				if bi == sel && l == 0 {
					// The selected box is marked on its top edge: a glyph, not
					// colour alone.
					line = m.theme.Marker("▸") + line
				} else {
					line = " " + line
				}
				parts = append(parts, line)
				if k < len(boxIdxs)-1 {
					parts = append(parts, "  ")
				}
			}
			block = append(block, strings.Join(parts, ""))
		}
		rowLines[ri] = block
	}

	// Window the rows so the row holding the selected box is on screen.
	selRow := grid.boxes[sel].row
	top := 0
	for top < selRow {
		used := 0
		for k := top; k <= selRow; k++ {
			used += len(rowLines[k])
		}
		if used <= h {
			break
		}
		top++
	}
	out := make([]string, 0, h)
	for ri := top; ri < len(rowLines) && len(out) < h; ri++ {
		for _, l := range rowLines[ri] {
			if len(out) >= h {
				break
			}
			out = append(out, l)
		}
	}
	return padBody(out, h)
}

// homeKey routes the keyboard on the home fleet grid: arrows (and hjkl) walk
// the boxes, enter opens the selected navi's page, `q` quits, `?` opens help.
// There is no text field here, so the digits are always tabs (handled by the
// shared tab dispatch before this).
func (m *tuiModel) homeKey(k tea.KeyMsg) bool {
	if matchesAny(k, m.keys.Quit) {
		return true
	}
	switch k.String() {
	case "up", "k":
		m.moveHomeBox("up")
	case "down", "j":
		m.moveHomeBox("down")
	case "left", "h":
		m.moveHomeBox("left")
	case "right", "l":
		m.moveHomeBox("right")
	case "enter":
		if p, ok := m.homeSelectedPeer(); ok {
			m.openNavipage(p)
		}
	case "esc", "escape":
		return false
	}
	return false
}

// homeSelectedPeer returns the peer row under the home cursor.
func (m *tuiModel) homeSelectedPeer() (PeerRow, bool) {
	grid := m.homeGridFor(newFrame(m.width, m.height, m.theme))
	if grid == nil || len(grid.boxes) == 0 {
		return PeerRow{}, false
	}
	sel := m.homeSel
	if sel < 0 {
		sel = 0
	}
	if sel >= len(grid.boxes) {
		sel = len(grid.boxes) - 1
	}
	name := grid.boxes[sel].name
	for _, p := range m.peers {
		if p.Name == name {
			return p, true
		}
	}
	return PeerRow{}, false
}

// moveHomeBox moves the home cursor by direction through the packed grid.
func (m *tuiModel) moveHomeBox(dir string) {
	grid := m.homeGridFor(newFrame(m.width, m.height, m.theme))
	if grid == nil || len(grid.boxes) == 0 {
		return
	}
	sel := m.homeSel
	if sel < 0 || sel >= len(grid.boxes) {
		sel = 0
	}
	row := grid.boxes[sel].row
	col := 0
	for i, bi := range grid.rows[row] {
		if bi == sel {
			col = i
			break
		}
	}
	switch dir {
	case "left":
		if col > 0 {
			sel = grid.rows[row][col-1]
		}
	case "right":
		if col < len(grid.rows[row])-1 {
			sel = grid.rows[row][col+1]
		}
	case "up":
		// Move to the row above, keeping the column where it fits; otherwise
		// the last box of that row.
		if row > 0 {
			above := grid.rows[row-1]
			c := col
			if c >= len(above) {
				c = len(above) - 1
			}
			sel = above[c]
		}
	case "down":
		if row < len(grid.rows)-1 {
			below := grid.rows[row+1]
			c := col
			if c >= len(below) {
				c = len(below) - 1
			}
			sel = below[c]
		}
	}
	m.homeSel = sel
}

// homeSummary is the footer text on the home tab: how many navis the grid is
// showing, and how many of them are not healthy. Empty when there is no grid
// (the empty state says its own line).
func (m *tuiModel) homeSummary() string {
	favs := m.homeFavourites()
	if len(favs) == 0 {
		return ""
	}
	n := len(favs)
	s := itoa(n) + " navi"
	if n != 1 {
		s += "s"
	}
	bad := 0
	for _, p := range favs {
		if p.Status == "down" || p.Status == "unreachable" || p.Status == "degraded" {
			bad++
		}
	}
	if bad > 0 {
		s += " · " + itoa(bad) + " not healthy"
	}
	return s
}
