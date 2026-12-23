package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/thought"
)

// The chain grid (NAVI-661, superseding ADR 0038 decision 3; the DAG rules
// themselves came from NAVI-659). Home is a GRID of chain tiles — one tile per
// active dependency chain, as many tiles as the region fits.
//
// A tile's node set is "the chains that are active or up next": the closure of
// the running thoughts over declared `depends_on` edges, upward (including
// completed ancestors whose dependents are still in the set — their chains are
// still active) and downward (the pending work they unblock). Purely historical
// branches prune off. Each connected component of that set becomes its own
// tile, so two independent chains are two tiles, not one tree with two roots.
//
// The graph is built from the DESCRIPTOR, not from a hardcoded field name: the
// grid renders whenever the current type declares a self-relation (the thought
// type declares `depends_on`, Target thought), so a new type with
// self-relations gets a correct grid with no new code. When the type has no
// self-relation, or nothing is running, or the set carries no in-set edge, home
// falls back to the flat queue list — the list remains the honest shape when
// there is no chain to tell.

// ── the view ────────────────────────────────────────────────────────────

// chainRow is one node in its flattened display position: the connectors
// carry the tree structure as text, so rendering never has to route edges.
type chainRow struct {
	id        string
	label     string
	status    string
	depth     int
	connector string // prefix drawn before the glyph ("├─ ", "│  ", …)
	// deps are this node's in-set parents, by id. The block diagram needs the
	// EDGES, not just a nesting depth: it draws one connector per dependency.
	deps []string
	// priority is the thought's queue priority (0 is the most urgent band,
	// ADR 0035). It breaks ties between tiles that are equally urgent.
	priority int
	// next is true for the thought the queue will claim next, so the renderer
	// can give it a colour of its own.
	next      bool
	extraDeps int // dependencies beyond the primary parent, shown as (+n)
}

// chainView is ONE tile: its rows in display order, the same ids for cursor
// movement, and the count collapsed by the tile's row budget.
type chainView struct {
	rows   []chainRow
	ids    []string
	total  int
	hidden int
}

// chainGrid is home's whole content: the tiles in display order and the id
// sequence the cursor walks (the concatenation of the tiles' ids, so the cursor
// moves across tiles with one key).
type chainGrid struct {
	tiles  []*chainView
	ids    []string
	total  int
	hidden int
}

// terminalStatus reports whether a lifecycle status is finished. It matches
// isOnBoard's vocabulary: a finished thought is history unless something
// still waits on it.
func terminalStatus(status string) bool {
	switch status {
	case "complete", "failed", "cancelled":
		return true
	}
	return false
}

// chainGlyph is the one-column status marker scanned down a tile. The coloured
// status word carries the state; the glyph makes the column scannable without
// reading.
func chainGlyph(status string) string {
	switch status {
	case "running":
		return "●"
	case "paused":
		return "◐"
	case "awaiting_input":
		// A dotted circle: a conversation resting until the user replies.
		// Distinct from the paused half-circle and the pending ring.
		return "◌"
	case "pending":
		return "○"
	case "complete":
		return "✓"
	case "failed":
		return "✗"
	case "cancelled":
		return "⊘"
	}
	return "·"
}

// chainStatusRank orders siblings within a parent: what is happening first,
// then what is up next, then history kept for context.
func chainStatusRank(status string) int {
	switch status {
	case "running":
		return 0
	case "paused", "awaiting_input", "blocked", "preempted":
		return 1
	case "pending":
		return 2
	}
	return 3
}

// selfRelation finds the type's self-relation — the declared relation whose
// target is the type itself. The thought type's `depends_on` is it; any type
// declaring one gets the grid for free (ADR 0038 decision 2: descriptors, not
// special cases).
func selfRelation(t object.Type) (object.Relation, bool) {
	for _, rel := range t.Relations {
		if rel.Target == t.Name && rel.Kind == object.RelationMany {
			return rel, true
		}
	}
	return object.Relation{}, false
}

// buildGrid builds home's tiles. capRows is the number of node lines one tile
// can show; overflow collapses into that tile's hidden count.
//
// Returns nil when home should fall back to the flat queue list: no current
// type, no self-relation, nothing running, or no declared edge inside the
// active set.
func (m *tuiModel) buildChainGrid(capRows int) *chainGrid {
	t, ok := m.currentType()
	if !ok || m.objects == nil || capRows < 1 {
		return nil
	}
	rel, ok := selfRelation(t)
	if !ok {
		return nil
	}
	// Index the page in its sorted order; the sort is the tie-break everywhere
	// the grid needs determinism.
	var pageIDs []string
	for _, row := range m.list.Rows {
		pageIDs = append(pageIDs, row.ID)
	}
	pageIdx := make(map[string]int, len(pageIDs))
	for i, id := range pageIDs {
		pageIdx[id] = i
	}
	// Edges: child depends on parent. Only edges INSIDE the page count — an
	// edge to an object the page does not carry is not this grid's to draw.
	deps := make(map[string][]string, len(pageIDs))     // id -> parents present
	children := make(map[string][]string, len(pageIDs)) // parent -> dependents
	for _, id := range pageIDs {
		obj, known := m.items[id]
		if !known {
			continue
		}
		seen := map[string]bool{}
		for _, dep := range stringListField(obj, rel.Name) {
			if dep == id || seen[dep] {
				continue
			}
			if _, onPage := m.items[dep]; !onPage {
				continue
			}
			seen[dep] = true
			deps[id] = append(deps[id], dep)
			children[dep] = append(children[dep], id)
		}
	}
	// Seeds: everything ACTIVE OR UP NEXT, in page order. Seeding only the
	// running thoughts hid work that was queued but unrelated to them — a
	// pending thought with no dependencies was in the queue (4 thoughts) and
	// absent from home (3), because it sat outside the running thought's
	// closure. Pending and paused thoughts are exactly "up next": they run as
	// soon as a slot frees, and their own ancestry explains what they wait on.
	var seeds []string
	for _, id := range pageIDs {
		switch m.statusOf(id) {
		case "running", "pending", "paused", "awaiting_input", "blocked", "preempted":
			// An awaiting conversation is dormant foreground work waiting
			// for a reply, and it belongs in the DAG as its own state (ADR
			// 0050 decision 12) rather than vanishing into the fallback.
			seeds = append(seeds, id)
		}
	}
	// Nothing active and nothing queued: there is no chain to draw, and the
	// flat list is the honest fallback.
	if len(seeds) == 0 {
		return nil
	}
	// Closure over declared edges: everything the seeds block (ancestors,
	// including completed ones) plus everything they unblock (descendants).
	set := map[string]bool{}
	for _, seed := range seeds {
		if set[seed] {
			continue
		}
		set[seed] = true
		stack := []string{seed}
		for len(stack) > 0 {
			id := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, dep := range deps[id] {
				if !set[dep] {
					set[dep] = true
					stack = append(stack, dep)
				}
			}
			for _, child := range children[id] {
				if !set[child] {
					set[child] = true
					stack = append(stack, child)
				}
			}
		}
	}
	// Prune finished leaves that nothing in the set waits on: pure history
	// drops off. A completed thought WITH a dependent in the set stays — its
	// chain is still active, which is exactly the node set the grid wants.
	for changed := true; changed; {
		changed = false
		for id := range set {
			if !terminalStatus(m.statusOf(id)) || m.statusOf(id) == "" {
				continue
			}
			isSeed := false
			for _, seed := range seeds {
				if seed == id {
					isSeed = true
					break
				}
			}
			hasChild := false
			for _, child := range children[id] {
				if set[child] {
					hasChild = true
					break
				}
			}
			if !isSeed && !hasChild {
				delete(set, id)
				changed = true
			}
		}
	}
	// Each node's primary parent is its earliest in-set dependency; extra
	// dependencies are annotated rather than drawn twice.
	primary := make(map[string]string, len(set))
	for id := range set {
		best := ""
		for _, dep := range deps[id] {
			if !set[dep] {
				continue
			}
			if best == "" || pageIdx[dep] < pageIdx[best] {
				best = dep
			}
		}
		if best != "" {
			primary[id] = best
		}
	}
	siblingRank := func(a, b string) int {
		ra, rb := chainStatusRank(m.statusOf(a)), chainStatusRank(m.statusOf(b))
		if ra != rb {
			return ra - rb
		}
		pa := intField(m.items[a].Fields["priority"])
		pb := intField(m.items[b].Fields["priority"])
		if pa != pb {
			return pa - pb
		}
		return pageIdx[a] - pageIdx[b]
	}
	kids := make(map[string][]string, len(set))
	for id := range set {
		if parent, ok := primary[id]; ok {
			kids[parent] = append(kids[parent], id)
		}
	}
	for _, list := range kids {
		sortStrings(list, siblingRank)
	}
	var roots []string
	for id := range set {
		if _, hasParent := primary[id]; !hasParent {
			roots = append(roots, id)
		}
	}
	sortStrings(roots, siblingRank)

	// Components: a root and everything reachable from it through the primary
	// edges is one tile. Two independent chains are two tiles.
	comp := make(map[string]int, len(set))
	var comps [][]string
	for _, root := range roots {
		idx := len(comps)
		members := []string{}
		stack := []string{root}
		for len(stack) > 0 {
			id := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if _, seen := comp[id]; seen {
				continue
			}
			comp[id] = idx
			members = append(members, id)
			stack = append(stack, kids[id]...)
		}
		comps = append(comps, members)
	}

	// Flatten each component depth-first into its own tile. A node already
	// placed is not drawn twice (a diamond shows once under its primary
	// parent); the cycle guard rides along with `placed`.
	grid := &chainGrid{}
	placed := map[string]bool{}
	for _, root := range roots {
		tile := &chainView{}
		var emit func(id string, depth int, prefix string, last bool)
		emit = func(id string, depth int, prefix string, last bool) {
			if placed[id] {
				tile.hidden++
				return
			}
			placed[id] = true
			conn := ""
			if depth > 0 {
				if last {
					conn = "└─ "
				} else {
					conn = "├─ "
				}
				conn = prefix + conn
			}
			obj := m.items[id]
			// One line: a prompt is multi-line prose (a continuation carries
			// "READ FIRST ...\n\n..." blocks), and fit() below hands the string
			// to lipgloss, which wraps an embedded newline onto a second
			// physical line. That made the frame taller than the terminal, so
			// the alt screen scrolled and the whole chrome (tab bar + rule)
			// scrolled off the top — home looked like a bare list (NAVI-742).
			label := sanitizeLine(stringField(obj, "prompt"))
			if label == "" {
				label = id
			}
			extra := len(deps[id]) - boolInt(primary[id] != "")
			var inSet []string
			for _, dep := range deps[id] {
				if set[dep] {
					inSet = append(inSet, dep)
				}
			}
			tile.rows = append(tile.rows, chainRow{
				id: id, label: label, status: m.statusOf(id),
				depth: depth, connector: conn, deps: inSet, extraDeps: extra,
				priority: intField(m.items[id].Fields["priority"]),
			})
			tile.ids = append(tile.ids, id)
			for i, child := range kids[id] {
				childPrefix := prefix
				if depth > 0 {
					if last {
						childPrefix = prefix + "   "
					} else {
						childPrefix = prefix + "│  "
					}
				}
				emit(child, depth+1, childPrefix, i == len(kids[id])-1)
			}
		}
		emit(root, 0, "", true)
		tile.total = len(tile.rows)
		// Bound the tile: overflow collapses to a count rather than paging.
		if tile.total > capRows {
			tile.hidden += tile.total - capRows
			tile.rows = tile.rows[:capRows]
			tile.ids = tile.ids[:capRows]
		}
		grid.tiles = append(grid.tiles, tile)
		grid.ids = append(grid.ids, tile.ids...)
	}
	// A component that produced no tile (every member already placed) is not
	// a tile: a chain reached from an earlier root is that tile's content.
	kept := grid.tiles[:0]
	for _, t := range grid.tiles {
		if len(t.rows) > 0 {
			kept = append(kept, t)
		}
	}
	grid.tiles = kept
	_ = comps

	// The thought the queue will claim NEXT: the claimable one with the best
	// (priority, arrival) — the same order Dequeue uses (ADR 0035). It gets its
	// own colour so "what runs next" is legible even when a row holds several
	// thoughts of the same band.
	//
	// Chosen from the nodes the grid actually DREW, not from the page: a child
	// queued a moment ago is in the event stream before the next page read, so
	// keying on the page left the highlight on the previous head — or on
	// nothing — while the new child was already on screen.
	var drawn []string
	for _, t := range grid.tiles {
		drawn = append(drawn, t.ids...)
	}
	next := m.nextClaimable(drawn)
	for _, t := range grid.tiles {
		for i := range t.rows {
			t.rows[i].next = t.rows[i].id == next
		}
	}

	// ORDER BY URGENCY, and let the GRID carry it: tiles fill left to right and
	// wrap, so the work that runs soonest sits highest on the screen. Sorting
	// by a tile's ROOT put a pending standalone thought above a chain whose
	// root is complete but which has a thought running right now — the root
	// says where the chain started, not how soon it runs, so urgency is taken
	// from each tile's most-actionable thought.
	sortStrings2(grid.tiles, func(a, b *chainView) int {
		ra, rb := tileUrgency(a), tileUrgency(b)
		if ra != rb {
			return ra - rb
		}
		pa, pb := tilePriority(a), tilePriority(b)
		if pa != pb {
			return pa - pb
		}
		return 0
	})
	// The cursor walks the tiles in DISPLAY order, so it has to be rebuilt after
	// the sort or it would step through the old arrangement.
	grid.ids = grid.ids[:0]
	for _, t := range grid.tiles {
		grid.ids = append(grid.ids, t.ids...)
		grid.total += t.total
		grid.hidden += t.hidden
	}
	if grid.total == 0 {
		return nil
	}
	return grid
}

// statusUrgency ranks a lifecycle for "how soon does this need attention":
// lower runs sooner. Blocked and paused sit next to running because they are
// active work that is stopped, not queued work that has not started.
func statusUrgency(status string) int {
	switch status {
	case "running":
		return 0
	case "paused", "awaiting_input", "blocked", "preempted":
		return 1
	case "pending":
		return 2
	}
	return 3 // complete / failed / cancelled: history
}

// tileUrgency is a tile's most urgent thought — the reason the tile is worth
// showing at all, and what decides its height among its peers.
func tileUrgency(t *chainView) int {
	best := 3
	for _, r := range t.rows {
		if u := statusUrgency(r.status); u < best {
			best = u
		}
	}
	return best
}

// tilePriority is the most urgent QUEUE priority among a tile's most urgent
// thoughts. 0 is the most urgent band (ADR 0035), so the lowest number wins.
func tilePriority(t *chainView) int {
	best := -1
	u := tileUrgency(t)
	for _, r := range t.rows {
		if statusUrgency(r.status) != u {
			continue
		}
		if best < 0 || r.priority < best {
			best = r.priority
		}
	}
	if best < 0 {
		return 0
	}
	return best
}

// sortStrings2 is sortStrings for tiles: a stable insertion sort over a small
// slice, keeping the runner-up order deterministic when urgency ties.
func sortStrings2(s []*chainView, less func(a, b *chainView) int) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && less(s[j], s[j-1]) < 0; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// boolInt is the local 0/1 helper for counting annotations.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sortStrings sorts in place by the given comparator. The slices are bounded
// by the page, so the simple sort is ample.
func sortStrings(s []string, less func(a, b string) int) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && less(s[j], s[j-1]) < 0; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// gridFor builds the grid against the row budget the last home render gave it.
// Home rebuilds per render (the set is at most the page bound, so rebuilding is
// cheap and the grid cannot drift from the feed between frames); key routing
// reads the same budget the render used.
func (m *tuiModel) gridFor() *chainGrid {
	budget := m.chainBudget - 2 // title + rule
	if budget < 1 {
		// Before the first home render there is no measured budget. Deriving
		// one from the terminal keeps `gridFor` usable from the key routing and
		// from panelLabel on the very first frame, which is where the header
		// decides whether to say "chains" or "queue".
		budget = m.height - 8
		if budget < 1 {
			budget = 1
		}
	}
	return m.buildChainGrid(budget)
}

// ── rendering ───────────────────────────────────────────────────────────

// minTileWidth is the narrowest a chain tile may be before the grid drops to a
// single column: below it the connector gutters and the status column squeeze
// the prompt to nothing.
const minTileWidth = 34

// bodyHome draws the chain grid: as many chain tiles as the region fits, in
// columns, wrapping to as many rows as the height allows. Overflow is counted
// in the header rather than paged — home is a glance, the queue is the tool.
func (m *tuiModel) bodyHome(f frame) []string {
	w, h := f.innerWidth(), f.bodyHeight()
	grid := m.gridFor()
	if grid == nil {
		// No chain to tell: the honest fallback is the flat queue list.
		return m.bodyHomeFallback(f)
	}

	// Tiles FLOW at their NATURAL width rather than sharing the row equally.
	// Equal columns gave a one-thought chain the same slot as a four-level one,
	// so a single box sat in a wide empty cell and its neighbour was squeezed
	// into a diagram too narrow for its depth.
	type placed struct {
		lines []string
		w     int
		// ids are the chain nodes this tile draws, so the row holding the
		// cursor's chain can be found when the grid has to scroll.
		ids []string
	}
	var rows [][]placed
	var cur []placed
	used := 0
	const gap = 3

	band := -1 // (urgency, priority) of the row being filled
	for _, tile := range grid.tiles {
		nw := m.tileNaturalWidth(tile, w)
		// A new URGENCY BAND — or a new PRIORITY within one — starts a new row.
		// Height is how this screen conveys priority, and packing tiles side by
		// side put running, paused and pending work all on the same line (and
		// two pending thoughts of different priority on one line too), so the
		// ordering was right in the data and invisible on screen. Only tiles of
		// equal urgency AND priority may share a row.
		key := tileUrgency(tile)*100 + tilePriority(tile)
		if key != band {
			if len(cur) > 0 {
				rows = append(rows, cur)
			}
			cur = nil
			used = 0
			band = key
		}
		if used > 0 && used+gap+nw > w {
			rows = append(rows, cur)
			cur = nil
			used = 0
		}
		if used > 0 {
			used += gap
		}
		cur = append(cur, placed{lines: m.tileLines(tile, nw, h), w: nw, ids: tile.ids})
		used += nw
	}
	if len(cur) > 0 {
		rows = append(rows, cur)
	}

	// Each row is as tall as its TALLEST tile, not an equal share of the body.
	// Sharing the height equally gave a one-thought row the same band as a
	// four-level chain, so the grid spread out into mostly empty rows.
	trim := func(ls []string) []string {
		for len(ls) > 0 && strings.TrimSpace(ls[len(ls)-1]) == "" {
			ls = ls[:len(ls)-1]
		}
		return ls
	}

	out := make([]string, 0, h)
	// The frame clips the body at the region height (frame.render keeps the
	// first r.main lines), so the grid has to CHOOSE a window of rows: stopping
	// at h silently dropped every tile below the fold while the cursor still
	// walked onto them (moveChain reads grid.ids, which holds every tile), so
	// the highlight vanished off-screen.
	rendered := make([][]string, 0, len(rows))
	rowOf := make(map[string]int, len(grid.ids)) // chain node id -> its row
	for ri, row := range rows {
		height := 0
		for i := range row {
			row[i].lines = trim(row[i].lines)
			if len(row[i].lines) > height {
				height = len(row[i].lines)
			}
		}
		if height < 3 {
			height = 3
		}
		for i := range row {
			for len(row[i].lines) < height {
				row[i].lines = append(row[i].lines, "")
			}
			for _, id := range row[i].ids {
				if _, seen := rowOf[id]; !seen {
					rowOf[id] = ri
				}
			}
		}
		block := make([]string, 0, height)
		for r := 0; r < height; r++ {
			parts := make([]string, 0, len(row))
			for i, p := range row {
				line := ""
				if r < len(p.lines) {
					line = p.lines[r]
				}
				parts = append(parts, fit(line, p.w))
				if i < len(row)-1 {
					parts = append(parts, strings.Repeat(" ", gap))
				}
			}
			block = append(block, strings.Join(parts, ""))
		}
		rendered = append(rendered, block)
	}

	// Pick the window of rows: the top row is the first one from which the
	// row holding the selected chain fits on screen. A row taller than the
	// whole body is rendered from its own top rather than skipped.
	top := 0
	if sel, ok := m.chainSelected(grid); ok {
		if ri, ok := rowOf[sel]; ok {
			for top < ri {
				used := 0
				for k := top; k <= ri; k++ {
					used += len(rendered[k])
				}
				if used <= h {
					break
				}
				top++
			}
		}
	}
	for ri := top; ri < len(rendered) && len(out) < h; ri++ {
		for _, l := range rendered[ri] {
			if len(out) >= h {
				break
			}
			out = append(out, l)
		}
	}
	return out
}

// tileNaturalWidth is the width a tile wants: its box columns plus the gutters
// between them, capped at the region so a deep chain still fits.
func (m *tuiModel) tileNaturalWidth(cv *chainView, max int) int {
	depth := 0
	for _, r := range cv.rows {
		if r.depth+1 > depth {
			depth = r.depth + 1
		}
	}
	if depth < 1 {
		depth = 1
	}
	want := depth*dagBoxMax + 3*(depth-1)
	if want > max {
		want = max
	}
	if want < dagBoxMin {
		want = dagBoxMin
	}
	return want
}

// tileLines renders one chain tile at the given width: its title, a rule, and
// its rows with the chain cursor marker and lifecycle colour.
func (m *tuiModel) tileLines(cv *chainView, w, h int) []string {
	if w < 1 {
		w = 1
	}
	out := make([]string, 0, h)
	// No per-tile title. It said "chains · N" while N was the NODE count in one
	// chain — so a six-thought chain read as six chains. The diagram is
	// self-describing, and the accurate summary lives in the footer (see
	// homeSummary).
	//
	// The BLOCK DIAGRAM is the preferred form: boxes per node, one column per
	// dependency level, edges drawn between them. It needs room for boxes, and
	// when the tile is too small it falls back to the compact row list below —
	// a diagram squeezed below its minimum is a smear of border pieces.
	if diagram := m.renderDAG(cv, w, h); diagram != nil {
		return diagram
	}
	budget := h - len(out)
	for i, row := range cv.rows {
		if i >= budget {
			break
		}
		mark := " "
		if row.id == m.homeID {
			mark = m.theme.Marker("▸")
		}
		glyph := chainGlyph(row.status)
		label := row.label
		if row.extraDeps > 0 {
			label += " (+" + itoa(row.extraDeps) + ")"
		}
		// Budget: gutter+marker, the drawn connector, glyph+space, the status
		// column, and one separating space. Everything else is the label.
		room := w - 2 - displayWidth(row.connector) - 2 - statusW - 1
		if room < 4 {
			room = 4
		}
		line := mark + " " + row.connector + glyph + " " +
			fit(label, room) + " " +
			m.theme.Status(row.status, statusCellLabel(row.status), statusW, alignRight)
		out = append(out, truncate(line, w, "…"))
	}
	return out
}

// bodyHomeFallback is home with no chain to draw: the flat queue list, exactly
// as the sidebar used to render it, so home is never blank when there is work.
func (m *tuiModel) bodyHomeFallback(f frame) []string {
	w, rows := f.innerWidth(), f.bodyHeight()
	out := make([]string, 0, rows)
	if len(m.list.Rows) == 0 {
		return append(out, "", " "+m.theme.Subtle("queue empty"))
	}
	out = append(out, " "+m.theme.Title("queue · "+itoa(len(m.list.Rows))))
	if rows > 2 {
		out = append(out, m.theme.Subtle(" "+strings.Repeat("─", maxInt(1, w-1))))
	}
	for _, row := range m.list.Rows {
		if len(out) >= rows {
			break
		}
		mark := " "
		if row.ID == m.homeID {
			mark = m.theme.Marker("▸")
		}
		prompt := sanitizeLine(cellValue(row, "prompt"))
		if prompt == "" {
			prompt = row.ID
		}
		status := m.statusOf(row.ID)
		room := w - 2 - statusW - 1
		if room < 4 {
			room = 4
		}
		line := mark + " " + fit(prompt, room) + " " +
			m.theme.Status(status, statusCellLabel(status), statusW, alignRight)
		out = append(out, truncate(line, w, "…"))
	}
	return out
}

// ── interaction ─────────────────────────────────────────────────────────

// gridVisible reports whether home is drawing tiles rather than the fallback
// list. The key routing consults it so the cursor keys only move a chain cursor
// when there is a grid to move in.
func (m *tuiModel) gridVisible() bool {
	return m.mode == ModeHome && m.gridFor() != nil
}

// chainSelected returns the node the grid cursor rests on: the remembered
// choice while it is still on the grid, else the tracked thought, else the
// first row.
func (m *tuiModel) chainSelected(grid *chainGrid) (string, bool) {
	if grid == nil || len(grid.ids) == 0 {
		return "", false
	}
	for _, id := range grid.ids {
		if id == m.dagSelID {
			return id, true
		}
	}
	for _, id := range grid.ids {
		if id == m.homeID {
			return id, true
		}
	}
	return grid.ids[0], true
}

// moveChainDir moves the home cursor by direction through the chain diagram
// (NAVI-741): left/right walk dependency edges (parent / child), up/down move
// to the nearest node in the same column. This is a canvas cursor rather than
// a list index: the same arrow key means the same spatial move wherever the
// cursor is, so a chain reads as a diagram you move around in, not a list you
// scroll. Falls back to the linear list move when no diagram is drawn (a
// terminal too narrow for boxes, where the compact row list is the view).
func (m *tuiModel) moveChainDir(dir string) {
	cv, g, cur := m.chainGeometry()
	if g == nil {
		switch dir {
		case "up":
			m.moveChain(-1)
		case "down":
			m.moveChain(+1)
		}
		return
	}
	i, ok := g.idx[cur]
	if !ok {
		return
	}
	pick := func(targets []string) {
		if len(targets) == 0 {
			return
		}
		m.dagSelID = targets[0]
		m.selectChain(targets[0])
	}
	switch dir {
	case "left":
		// Parent: the in-set dependency in an earlier column; prefer the
		// deepest one (the immediate parent when a node has several).
		var best string
		bestDepth := -1
		for _, dep := range cv.rows[i].deps {
			p, ok := g.idx[dep]
			if !ok || g.depth[p] >= g.depth[i] {
				continue
			}
			if g.depth[p] > bestDepth {
				bestDepth = g.depth[p]
				best = dep
			}
		}
		pick([]string{best})
	case "right":
		// Child: any in-set row that depends on this one, preferring the
		// nearest column.
		var best string
		bestDepth := 1 << 30
		for j, r := range cv.rows {
			for _, dep := range r.deps {
				if dep != cur {
					continue
				}
				d := g.depth[j]
				if d > g.depth[i] && d < bestDepth {
					bestDepth = d
					best = r.id
				}
			}
		}
		pick([]string{best})
	case "up", "down":
		// Nearest node vertically: same column first, then any column, so the
		// cursor never gets stuck when a column has one node.
		col, row := g.depth[i], g.top[i]
		best := ""
		bestDist := 1 << 30
		for j, r := range cv.rows {
			if j == i || g.depth[j] != col {
				continue
			}
			dy := g.top[j] - row
			if (dir == "up" && dy >= 0) || (dir == "down" && dy <= 0) {
				continue
			}
			if dy < 0 {
				dy = -dy
			}
			if dy < bestDist {
				bestDist = dy
				best = r.id
			}
		}
		if best == "" {
			for j, r := range cv.rows {
				if j == i {
					continue
				}
				dy := g.top[j] - row
				if (dir == "up" && dy >= 0) || (dir == "down" && dy <= 0) {
					continue
				}
				if dy < 0 {
					dy = -dy
				}
				if dy < bestDist {
					bestDist = dy
					best = r.id
				}
			}
		}
		if best == "" {
			// No node in this tile is vertically past the cursor: move to the
			// next/previous tile, which is how the grid of small chains is
			// walked (24 independent one-node tiles are a grid, not a column).
			best = m.adjacentTileNode(cur, dir)
		}
		pick([]string{best})
	}
}

// adjacentTileNode returns the first node of the tile after (dir == "down")
// or before (dir == "up") the tile holding cur, in display order, or "" at an
// end. Matched by the cursor id: gridFor rebuilds the grid each call, so the
// tile pointer from chainGeometry is not the one in the fresh grid.
func (m *tuiModel) adjacentTileNode(cur, dir string) string {
	grid := m.gridFor()
	if grid == nil {
		return ""
	}
	ti := -1
	for i, t := range grid.tiles {
		for _, id := range t.ids {
			if id == cur {
				ti = i
				break
			}
		}
		if ti >= 0 {
			break
		}
	}
	if ti < 0 {
		return ""
	}
	next := ti + 1
	if dir == "up" {
		next = ti - 1
	}
	if next < 0 || next >= len(grid.tiles) {
		return ""
	}
	ids := grid.tiles[next].ids
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// chainGeometry returns the tile that holds the chain cursor, its block-diagram
// geometry at the current terminal size, and the cursor's id — or a nil
// geometry when the tile is drawn as the compact row list instead.
func (m *tuiModel) chainGeometry() (*chainView, *chainGeom, string) {
	grid := m.gridFor()
	if grid == nil {
		return nil, nil, ""
	}
	cur, ok := m.chainSelected(grid)
	if !ok {
		return nil, nil, ""
	}
	f := newFrame(m.width, m.height, m.theme)
	w, h := f.innerWidth(), f.bodyHeight()
	for _, tile := range grid.tiles {
		for _, id := range tile.ids {
			if id != cur {
				continue
			}
			nw := m.tileNaturalWidth(tile, w)
			return tile, m.layoutChainTile(tile, nw, h), cur
		}
	}
	return nil, nil, ""
}

// moveChain shifts the cursor and follows the selection: moving onto a node
// tracks it, so `current` previews what the cursor is on (k9s semantics — the
// selection IS the focus everywhere).
func (m *tuiModel) moveChain(delta int) {
	grid := m.gridFor()
	if grid == nil {
		return
	}
	idx := 0
	if sel, ok := m.chainSelected(grid); ok {
		for i, id := range grid.ids {
			if id == sel {
				idx = i
				break
			}
		}
	}
	idx += delta
	if idx < 0 {
		idx = 0
	}
	if idx >= len(grid.ids) {
		idx = len(grid.ids) - 1
	}
	m.dagSelID = grid.ids[idx]
	m.selectChain(m.dagSelID)
}

// selectChain points home's cursor at a chosen node and loads its transcript
// into the shared chat component, so opening it costs no second read.
func (m *tuiModel) selectChain(id string) {
	if id == "" {
		return
	}
	if id == m.homeID {
		return
	}
	m.homeID = id
	m.loadTranscript(id)
}

// chainKey routes the keyboard while the chain grid owns it. Up/Down (and their
// j/k twins) move the cursor; enter opens the node in the `current` tab; `esc`
// moves to the queue, which is the list-oriented surface. Any printable rune is
// ignored here rather than typed: home has no text field, so `2` is the way to
// reach the steer box.
func (m *tuiModel) chainKey(k tea.KeyMsg) bool {
	// Quit is checked HERE because home dispatches to this handler before the
	// shared keymap switch, so `q` was swallowed by the grid and the program
	// could not be exited from the screen it opens on.
	if matchesAny(k, m.keys.Quit) {
		return true
	}
	switch {
	case matchesAny(k, m.keys.Up):
		m.moveChainDir("up")
	case matchesAny(k, m.keys.Down):
		m.moveChainDir("down")
	case matchesAny(k, m.keys.Left):
		m.moveChainDir("left")
	case matchesAny(k, m.keys.Right):
		m.moveChainDir("right")
	case matchesAny(k, m.keys.Open):
		// Enter opens the node as a PUSHED page, exactly as a queue row does:
		// the tab bar keeps `home` marked and esc returns to the grid. Switching
		// to the `current` tab instead made "open this thought" indistinguishable
		// from "go look at whatever is running".
		if id, ok := m.chainSelected(m.gridFor()); ok {
			m.selectChain(id)
			m.open(id)
		}
	case matchesAny(k, m.keys.Back):
		m.goTab(tabQueue)
	}
	return false
}

// homeSummary is home's footer text: how many chains the grid holds and how
// many thoughts they contain. Empty when there is no grid (the fallback queue
// list already shows its own count).
func (m *tuiModel) homeSummary() string {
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

// nextClaimable is the id of the thought the queue will claim next: among the
// ones that COULD run (pending and unblocked) it is the best (priority,
// arrival), which is the order Dequeue uses. Empty when nothing is claimable.
//
// "Unblocked" is read from the live overlay's derived flag, because a blocked
// thought is pending in the status field but will never be claimed by priority.
func (m *tuiModel) nextClaimable(pageIDs []string) string {
	best := ""
	bestPrio := 0
	for _, id := range pageIDs {
		// "blocked" is a pending thought waiting on a dependency: still queued
		// work, still eligible to be the head.
		switch m.statusOf(id) {
		case "pending", "blocked":
		default:
			continue
		}
		p := intField(m.items[id].Fields["priority"])
		switch {
		case best == "":
			best, bestPrio = id, p
		case p < bestPrio:
			best, bestPrio = id, p
		case p == bestPrio && m.createdBefore(id, best):
			// The queue's own tie-break within a band is ARRIVAL: the earlier
			// thought is claimed first (ADR 0035). This comparison had its
			// arguments the wrong way round, so among equal priorities the
			// NEWEST won and the highlight skipped ahead of children queued
			// before it.
			best = id
		}
	}
	return best
}

// createdBefore reports whether a was enqueued before b, which is the queue's
// tie-break within a priority band.
func (m *tuiModel) createdBefore(a, b string) bool {
	ta, okA := m.items[a].Fields["created_at"].(time.Time)
	tb, okB := m.items[b].Fields["created_at"].(time.Time)
	if !okA || !okB {
		return false
	}
	return ta.Before(tb)
}

// nextThought is the queue head over the page, for the "runs next" highlight.
// It is recomputed rather than cached: a grid that remembered its head would go
// on pointing at a thought that had already run.
func (m *tuiModel) nextThought() string {
	ids := make([]string, 0, len(m.list.Rows))
	for _, r := range m.list.Rows {
		ids = append(ids, r.ID)
	}
	return m.nextClaimable(ids)
}

// isBlocked reports whether a thought is waiting on a dependency that has not
// completed. It is derived on demand from the current statuses, so it is never
// older than the event that changed them.
func (m *tuiModel) isBlocked(id string) bool {
	if m.statusOf(id) != string(thought.ThoughtPending) {
		return false
	}
	for _, dep := range stringListField(m.items[id], "depends_on") {
		if m.statusOf(dep) != string(thought.ThoughtComplete) {
			return true
		}
	}
	return false
}
