package tui

import (
	"reflect"
	"strings"
)

// The chain tile as a BLOCK DIAGRAM (NAVI-661).
//
// The first cut drew a chain as an indented list with `├─`/`└─` connectors: one
// node per row, depth expressed as leading whitespace. That reads as a tree of
// text, not as a chart. This file lays each node out as a BOX, arranges the
// boxes into one column per dependency level (a layered DAG), and draws the
// edges between them — so a chain is legible as a structure at a glance, and a
// queue can be as deep as it likes (t01 → t11 → t1111) instead of collapsing
// into a wall of indent.
//
// Layout: columns are levels, left to right. Within a column boxes are stacked.
// Edges leave a parent's right edge, run vertically in the gutter to the child's
// centre row, and enter the child's left edge with an arrow.

// dagCell is one character cell on the diagram canvas, with the style of the
// thing that put it there. Styling is carried per cell rather than applied per
// line because a line mixes a box border, a label, and an edge — each in a
// different colour.
type dagCell struct {
	r  rune
	st func(string) string
}

// dagCanvas is a character grid a tile is drawn into.
type dagCanvas struct {
	w, h  int
	cells [][]dagCell
}

func newDAGCanvas(w, h int) *dagCanvas {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	c := &dagCanvas{w: w, h: h, cells: make([][]dagCell, h)}
	for y := range c.cells {
		row := make([]dagCell, w)
		for x := range row {
			row[x] = dagCell{r: ' '}
		}
		c.cells[y] = row
	}
	return c
}

func (c *dagCanvas) set(x, y int, r rune, st func(string) string) {
	if x < 0 || x >= c.w || y < 0 || y >= c.h {
		return
	}
	c.cells[y][x] = dagCell{r: r, st: st}
}

// text writes a string starting at x, in one style.
func (c *dagCanvas) text(x, y int, s string, st func(string) string) {
	for _, r := range s {
		c.set(x, y, r, st)
		x++
	}
}

// line renders one canvas row, grouping runs of the same style so the output
// carries no more escape sequences than it must.
func (c *dagCanvas) line(y int) string {
	if y < 0 || y >= c.h {
		return ""
	}
	var b strings.Builder
	x := 0
	for x < c.w {
		st := c.cells[y][x].st
		var run strings.Builder
		for x < c.w && sameFunc(c.cells[y][x].st, st) {
			run.WriteRune(c.cells[y][x].r)
			x++
		}
		if st == nil {
			b.WriteString(run.String())
		} else {
			b.WriteString(st(run.String()))
		}
	}
	return b.String()
}

// sameFunc compares two style funcs by identity. Funcs are not comparable in Go,
// so this compares the rendered effect: a nil/non-nil mismatch is the common
// case (plain run beside a styled one) and pointer comparison covers the rest.
func sameFunc(a, b func(string) string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return funcID(a) == funcID(b)
}

// funcID is a function value's identity. Go funcs are not comparable, so the
// underlying code pointer is the only handle — sufficient here because the
// theme's style funcs are a small fixed set of methods.
func funcID(f func(string) string) uintptr {
	return reflect.ValueOf(f).Pointer()
}

// boxW is one node box's width, borders included.
const dagBoxMin = 11
const dagBoxMax = 30

// dagGutter is the number of columns between two box columns: the edge and
// its arrow run through it.
const dagGutter = 3

// dagEdge is one parent→child link on the diagram.
type dagEdge struct {
	from, to int // indices into the tile's rows
}

// renderDAG lays a tile out as a layered block diagram at the given size.
// It returns nil when the space is too small for boxes, so the caller can fall
// back to the compact row form rather than drawing a smear of border pieces.
// chainGeom is a tile's laid-out geometry: which column and row each node
// occupies. renderDAG draws from it and the canvas cursor navigates by it, so
// the two can never disagree about where a node is (NAVI-741).
type chainGeom struct {
	idx     map[string]int
	depth   []int // COLUMN per row: longest-path depth, clamped when folded
	raw     []int // true longest-path depth, before folding
	cols    int
	boxW    int
	left    []int   // column x offsets
	top     []int   // row y offsets
	need    int     // body height in lines
	kids    []int   // in-column children count per row
	parents [][]int // in-column parents per row (for merge drawing)
	folded  bool    // true when depth was clamped past the affordable columns
}

// layoutChainTile computes a chain tile's block-diagram geometry at width w.
// It returns nil when no honest diagram fits (too narrow for two boxes), which
// is the caller's signal to use the compact row fallback.
func (m *tuiModel) layoutChainTile(cv *chainView, w, h int) *chainGeom {
	if len(cv.rows) == 0 || w < dagBoxMin*2 || h < 3 {
		return nil
	}
	g := &chainGeom{idx: make(map[string]int, len(cv.rows))}
	idx := g.idx
	for i, r := range cv.rows {
		idx[r.id] = i
	}

	// Depth is the LONGEST path from a root, so a node appears below its
	// deepest parent rather than overlapping a sibling's branch.
	depth := make([]int, len(cv.rows))
	for i, r := range cv.rows {
		for _, dep := range r.deps {
			p, ok := idx[dep]
			if !ok || p == i {
				continue
			}
			if depth[p]+1 > depth[i] {
				depth[i] = depth[p] + 1
			}
		}
	}
	// Rows arrive in DFS order, so a parent's depth is final before its
	// children are visited. One residual pass settles any that were not.
	for pass := 0; pass < len(cv.rows); pass++ {
		changed := false
		for i, r := range cv.rows {
			for _, dep := range r.deps {
				p, ok := idx[dep]
				if ok && depth[p]+1 > depth[i] {
					depth[i] = depth[p] + 1
					changed = true
				}
			}
		}
		if !changed {
			break
		}
	}

	cols := 0
	for _, d := range depth {
		if d+1 > cols {
			cols = d + 1
		}
	}
	if cols < 1 {
		cols = 1
	}
	// A gutter of three columns carries the edge and its arrow.
	const gutter = dagGutter
	// Fold a chain deeper than the terminal is wide into the last column it
	// can afford (NAVI-741). A long chain — fifteen continuation stages is a
	// normal day — needed more columns than the screen had (15 levels need
	// 207 columns at dagBoxMin), so renderDAG returned nil and the whole tile
	// fell back to the legacy `├─`/`└─` text tree. Folding keeps the diagram:
	// levels past maxCols are clamped onto the last column, and the folded
	// edges are drawn vertically inside that column.
	maxCols := (w + gutter) / (dagBoxMin + gutter)
	// Fold only when at least two columns still fit: a terminal too narrow for
	// two boxes is genuinely too narrow for a diagram, and the compact row
	// fallback is the honest answer there (TestBlockDiagramFallsBackWhenTooNarrow).
	g.raw = append([]int(nil), depth...)
	if maxCols >= 2 && cols > maxCols {
		g.folded = true
		for i := range depth {
			if depth[i] >= maxCols {
				depth[i] = maxCols - 1
			}
		}
		cols = maxCols
	}
	boxW := (w - gutter*(cols-1)) / cols
	if boxW > dagBoxMax {
		boxW = dagBoxMax
	}
	if boxW < dagBoxMin {
		return nil
	}

	// Column membership, preserving DFS order so parents stay above children.
	col := make([][]int, cols)
	for i := range cv.rows {
		col[depth[i]] = append(col[depth[i]], i)
	}

	// VERTICAL AXIS IS PRIORITY. A node's row is its queue priority band, so a
	// child at p2 sits ABOVE its p4 parent and a p1 grandchild above that: the
	// screen reads top-to-bottom as "what runs soonest", which is the whole
	// point of the height convention. Depth stays horizontal, so dependency
	// still reads left-to-right.
	const boxH = 3
	const vgap = 1
	const band = boxH + vgap

	minP := 0
	for i, r := range cv.rows {
		if i == 0 || r.priority < minP {
			minP = r.priority
		}
	}
	// Priorities are 0..10 (ADR 0035), so the axis is at most eleven bands —
	// bounded by design, not by the number of thoughts.
	top := make([]int, len(cv.rows))
	occupied := make(map[[2]int]bool, len(cv.rows))
	for d := range col {
		for _, i := range col[d] {
			y := (cv.rows[i].priority - minP) * band
			// Two thoughts of the same priority in one column would collide;
			// push the later one down a band until it has the row to itself.
			for occupied[[2]int{d, y}] {
				y += band
			}
			occupied[[2]int{d, y}] = true
			top[i] = y
		}
	}
	bodyH := 0
	for i := range cv.rows {
		if top[i]+boxH > bodyH {
			bodyH = top[i] + boxH
		}
	}
	g.depth = depth
	g.cols = cols
	g.boxW = boxW
	g.top = top
	g.left = make([]int, cols)
	for d := range g.left {
		g.left[d] = d * (boxW + dagGutter)
	}
	// In-column children / parents, for merge drawing and for the canvas
	// cursor's left/right movement.
	g.kids = make([]int, len(cv.rows))
	g.parents = make([][]int, len(cv.rows))
	for i, r := range cv.rows {
		for _, dep := range r.deps {
			p, ok := idx[dep]
			if !ok || p == i || depth[i] != depth[p]+1 {
				continue
			}
			g.kids[p]++
			g.parents[i] = append(g.parents[i], p)
		}
	}
	// Long edges (a parent more than one level back) each need a lane below
	// the body; the folded ones (same column after clamping) are drawn
	// vertically and need no lane.
	long := 0
	for i, r := range cv.rows {
		for _, dep := range r.deps {
			p, ok := idx[dep]
			if !ok || p == i || depth[i] <= depth[p] {
				continue
			}
			if depth[i] != depth[p]+1 {
				long++
			}
		}
	}
	g.need = bodyH + long
	_ = cols
	return g
}

func (m *tuiModel) renderDAG(cv *chainView, w, h int) []string {
	g := m.layoutChainTile(cv, w, h)
	if g == nil {
		return nil
	}
	idx := g.idx
	depth := g.depth
	cols := g.cols
	boxW := g.boxW
	top := g.top
	const boxH = 3
	left := make([]int, cols)
	for d := range left {
		left[d] = d * (boxW + dagGutter)
	}

	// A dependency whose parent sits MORE than one level back cannot be drawn
	// as a plain arrow: the horizontal run would cross the boxes in between. It
	// gets a lane below the body instead — down a gutter, along the lane, and up
	// into the child's own gutter — so a merge (a node with two parents) is
	// visible as two arrows arriving, which is the point of drawing a DAG rather
	// than a tree. A FOLDED edge (depth was clamped, so both endpoints share the
	// last column) is drawn separately, as a vertical link inside that column.
	var longEdges [][2]int
	for i, r := range cv.rows {
		for _, dep := range r.deps {
			p, ok := idx[dep]
			if !ok || p == i || depth[i] <= depth[p] {
				continue
			}
			if depth[i] != depth[p]+1 {
				longEdges = append(longEdges, [2]int{p, i})
			}
		}
	}
	bodyH := 0
	for i := range cv.rows {
		if top[i]+boxH > bodyH {
			bodyH = top[i] + boxH
		}
	}
	need := bodyH + len(longEdges)
	if need > h {
		// Too tall to draw honestly: show what fits rather than a clipped
		// fragment with edges pointing into nothing.
		need = h
	}
	canvas := newDAGCanvas(w, need)

	// Boxes.
	for i, r := range cv.rows {
		d := depth[i]
		if d >= cols || top[i]+boxH > need {
			continue
		}
		x, y := left[d], top[i]
		// The OUTLINE carries the lifecycle; the interior text is uniform, so a
		// grid of boxes can be read as colour before any label is read.
		st := m.theme.boxText
		border := m.theme.boxBorderForNext(r.status, r.next)

		canvas.text(x, y, "┌"+strings.Repeat("─", boxW-2)+"┐", border)
		canvas.text(x, y+2, "└"+strings.Repeat("─", boxW-2)+"┘", border)

		// Content: cursor marker, status glyph, prompt.
		inner := boxW - 2
		label := r.label
		glyph := chainGlyph(r.status)
		mark := " "
		if r.id == m.homeID {
			mark = "▸"
		}
		// One leading space inside the border, then the cursor marker slot, the
		// status glyph, and the label — so a selected node reads `▸ ● label`
		// rather than the run-together `▸● label`.
		// The queue priority rides the box's right edge (`p1`). Height conveys
		// priority BETWEEN tiles, so without this a thought's priority vanished
		// inside a chain — a blocked child at p1 looked equal to its p4 parent,
		// even though it jumps the queue the moment its parent finishes.
		prio := "p" + itoa(r.priority)
		prioW := displayWidth(prio)
		room := inner - 5 - prioW - 1
		if room < 1 {
			room = 1
			prio, prioW = "", 0
		}
		canvas.set(x, y+1, '│', border)
		canvas.set(x+1, y+1, []rune(mark)[0], m.theme.Marker)
		canvas.set(x+2, y+1, ' ', border)
		canvas.set(x+3, y+1, []rune(glyph)[0], st)
		canvas.set(x+4, y+1, ' ', border)
		canvas.text(x+5, y+1, fit(label, room), st)
		if prio != "" {
			canvas.text(x+boxW-1-prioW, y+1, prio, st)
		}
		canvas.set(x+boxW-1, y+1, '│', border)
	}

	// How many children each parent draws, so a linear chain gets a straight
	// arrow and only a fan-out gets a trunk.
	kids := make([]int, len(cv.rows))
	for i, r := range cv.rows {
		for _, dep := range r.deps {
			if p, ok := idx[dep]; ok && depth[i] == depth[p]+1 {
				kids[p]++
			}
		}
	}
	// A child with SEVERAL parents is a merge: the edges must arrive at distinct
	// rows and join a bar just left of the box, otherwise they lie on top of one
	// another and the extra dependency is invisible.
	parents := make([][]int, len(cv.rows))
	for i, r := range cv.rows {
		for _, dep := range r.deps {
			if p, ok := idx[dep]; ok && depth[i] == depth[p]+1 {
				parents[i] = append(parents[i], p)
			}
		}
	}

	// Edges: parent right edge → child left edge, through the gutter.
	for i := range cv.rows {
		ps := parents[i]
		if len(ps) == 0 {
			continue
		}
		cx := left[depth[i]] - 1
		cy := top[i] + 1
		if cy >= need {
			continue
		}
		if len(ps) > 1 {
			// MERGE: one arrival row per parent, a bar joining them in the
			// gutter, and a single arrow into the child.
			bar := cx - 1
			if bar <= 0 {
				continue
			}
			// Arrivals sit on the child's centre row and the rows either side of
			// it, so the merge is a small fan rather than a bar spanning the
			// whole box (which bled into the borders).
			arrivals := make([]int, 0, len(ps))
			for k := range ps {
				switch {
				case k == 0:
					arrivals = append(arrivals, cy)
				case k == 1:
					arrivals = append(arrivals, cy+1)
				case k == 2:
					arrivals = append(arrivals, cy-1)
				default:
					arrivals = append(arrivals, cy)
				}
			}
			// Horizontals from each parent, with a vertical in the parent's
			// gutter when the parent does not sit on its arrival row.
			for k, p := range ps {
				px := left[depth[p]] + boxW - 1
				py := top[p] + 1
				gy := px + 1
				if gy >= bar {
					continue
				}
				row := arrivals[k]
				if py != row {
					lo, hi := py, row
					if lo > hi {
						lo, hi = hi, lo
					}
					for y := lo; y <= hi; y++ {
						canvas.set(gy, y, '│', m.theme.border)
					}
					canvas.set(gy, (py+row)/2, '│', m.theme.border)
				}
				for x := gy; x < bar; x++ {
					canvas.set(x, row, '─', m.theme.border)
				}
			}
			// The bar joins the arrivals, spanning only their rows.
			lo, hi := arrivals[0], arrivals[0]
			for _, row := range arrivals {
				if row < lo {
					lo = row
				}
				if row > hi {
					hi = row
				}
			}
			if lo < top[i] {
				lo = top[i]
			}
			if hi > top[i]+boxH-1 {
				hi = top[i] + boxH - 1
			}
			for y := lo; y <= hi; y++ {
				canvas.set(bar, y, '│', m.theme.border)
			}
			for _, row := range arrivals {
				if row < lo || row > hi {
					continue
				}
				canvas.set(bar, row, '┤', m.theme.border)
			}
			canvas.set(cx, cy, '▶', m.theme.border)
			continue
		}
		for _, p := range ps {
			px := left[depth[p]] + boxW - 1
			py := top[p] + 1
			if py >= need {
				continue
			}
			// A parent with ONE child is a straight run: `──▶`. Drawing a
			// vertical trunk for it produced the odd `├─▶` join and cost the
			// gutter's whole width for nothing.
			if kids[p] <= 1 && cy == py {
				for x := px + 1; x < cx; x++ {
					canvas.set(x, cy, '─', m.theme.border)
				}
				if cx > px {
					canvas.set(cx, cy, '▶', m.theme.border)
				}
				continue
			}
			trunk := px + 1
			lo, hi := py, cy
			if lo > hi {
				lo, hi = hi, lo
			}
			for y := lo; y <= hi; y++ {
				canvas.set(trunk, y, '│', m.theme.border)
			}
			if cy != py {
				canvas.set(trunk, py, '├', m.theme.border)
			}
			canvas.set(trunk, cy, '├', m.theme.border)
			for x := trunk + 1; x < cx; x++ {
				canvas.set(x, cy, '─', m.theme.border)
			}
			if cx > trunk {
				canvas.set(cx, cy, '▶', m.theme.border)
			}
		}
	}

	// Folded edges (NAVI-741): when the depth was clamped, a parent and child
	// share the last column, so there is no gutter to cross — the edge runs
	// VERTICALLY inside the column's own right gutter: out of the parent's
	// right edge, down (or up) that column, and into the child's left edge
	// with an arrow. Without this the whole folded tail hung unconnected.
	if g.folded {
		for i, r := range cv.rows {
			for _, dep := range r.deps {
				p, ok := idx[dep]
				if !ok || p == i || depth[i] != depth[p] {
					continue
				}
				if g.raw[i] <= g.raw[p] {
					continue // not a parent→child fold (parent is deeper)
				}
				px, py := left[depth[p]]+boxW-1, top[p]+1
				cx, cy := left[depth[i]]-1, top[i]+1
				if px < 0 || cx < 0 || py >= need || cy >= need {
					continue
				}
				// The child is to the RIGHT of the parent's box only via the
				// gutter; in a folded column the two boxes are stacked, so
				// route down the gutter just right of the column and enter
				// the child's LEFT edge from that gutter.
				gx := left[depth[p]] + boxW + 1 // first gutter column right of the box
				if gx >= w {
					continue
				}
				lo, hi := py, cy
				if lo > hi {
					lo, hi = hi, lo
				}
				for y := lo; y <= hi; y++ {
					canvas.set(gx, y, '│', m.theme.border)
				}
				canvas.set(px+1, py, '┬', m.theme.border)
				canvas.set(gx, py, '┐', m.theme.border)
				canvas.set(gx, cy, '┘', m.theme.border)
				canvas.set(left[depth[i]]-1, cy, '▶', m.theme.border)
			}
		}
	}

	// Long edges: down the parent's gutter, along a lane, up the child's gutter.
	for k, e := range longEdges {
		p, i := e[0], e[1]
		lane := bodyH + k
		if lane >= need {
			continue
		}
		px := left[depth[p]] + boxW - 1
		py := top[p] + 1
		gx := px + 1             // gutter right of the parent
		cx := left[depth[i]] - 1 // gutter immediately left of the child
		cy := top[i] + 1
		if py >= lane || cy >= lane || cx <= gx {
			continue
		}
		// Down from the parent into the lane.
		for y := py; y < lane; y++ {
			canvas.set(gx, y, '│', m.theme.border)
		}
		canvas.set(gx, py, '┐', m.theme.border)
		canvas.set(gx, lane, '└', m.theme.border)
		// Along the lane.
		for x := gx + 1; x < cx; x++ {
			canvas.set(x, lane, '─', m.theme.border)
		}
		// Up into the child's gutter, then in.
		canvas.set(cx, lane, '┘', m.theme.border)
		for y := cy + 1; y < lane; y++ {
			canvas.set(cx, y, '│', m.theme.border)
		}
		canvas.set(cx, cy, '▶', m.theme.border)
	}

	// Anything that did not fit is COUNTED, not silently dropped: a diagram that
	// hides half a chain reads as the whole chain.
	drawn := 0
	for i := range cv.rows {
		if depth[i] < cols && top[i]+boxH <= need {
			drawn++
		}
	}
	out := make([]string, 0, need+1)
	for y := 0; y < need; y++ {
		out = append(out, canvas.line(y))
	}
	if missing := len(cv.rows) - drawn; missing > 0 {
		if len(out) > 0 {
			out[len(out)-1] = fit(strings.TrimRight(out[len(out)-1], " ")+"  +"+itoa(missing)+" more", w)
		}
	}
	return out
}
