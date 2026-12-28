package tui

import (
	"strings"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal/view"
)

// Descriptor-driven primary views (NAVI-591, ADR 0038 decision 2).
//
// `portal/view` already resolves three view kinds from a type's declared
// hints: a list (the queue table), a board (`view.BoardOf` — objects grouped
// by a declared `group_by` field), and a graph (`view.GraphOf` — objects wired
// by the type's declared relations). `view.Primary` names which one a type
// opens with. Before this, the TUI rendered the list and nothing else, so a
// type that declared `kind: board` or `kind: graph` was shown as a table —
// the descriptor said one thing and the screen did another.
//
// The routing is on `view.Primary(t)` and only on that: a new type that
// declares a board gets the board with no new screen code here (ADR 0017).

// bodyListFor renders the centered type's PRIMARY view. It is the one place the
// view kind chooses a renderer, so a board or a graph is not a special case
// bolted onto the list.
func (m *tuiModel) bodyListFor(f frame) []string {
	t, ok := m.currentType()
	if !ok {
		return m.bodyList(f)
	}
	switch view.Primary(t) {
	case object.ViewBoard:
		return m.bodyBoard(f)
	case object.ViewGraph:
		return m.bodyGraph(f)
	default:
		return m.bodyList(f)
	}
}

// bodyBoard draws a board: the type's declared groups as columns, each a
// titled stack of its rows' declared columns. It is built from `view.BoardOf`
// — the grouping and the cells are the toolkit's — so a type with a board hint
// renders as a board with no per-type code.
//
// The board is a horizontal scroll of columns; on a terminal that fits fewer
// columns than the board has, the columns keep a readable floor width and the
// overflow is counted on the header line rather than clipped silently.
func (m *tuiModel) bodyBoard(f frame) []string {
	b := m.board
	if len(b.Groups) == 0 {
		return []string{" " + m.theme.Subtle("(no objects to group)")}
	}
	var out []string
	if m.filtering {
		out = append(out, " "+m.theme.Title("/")+" "+m.filterInput+m.theme.Subtle("_"))
	}
	// Each column is at least minBoardCol wide; the remainder is shared evenly.
	const minBoardCol = 18
	avail := f.innerWidth()
	perCol := minBoardCol
	if len(b.Groups) > 0 {
		if even := avail / len(b.Groups); even > perCol {
			perCol = even
		}
	}

	// The header line: one label per column, fitted, and a count of any column
	// that does not fit. A column is only shown whole (label AND its one-column
	// gutter); the label itself is fitted so a long group name is clipped
	// rather than pushing the header past the frame.
	shown := 0
	var header string
	for _, g := range b.Groups {
		if shown > 0 && (shown+1)*(perCol-1)+1 > avail-1 {
			break
		}
		header += fit(m.theme.Title(sanitizeLine(g.Label)), perCol-1) + " "
		shown++
	}
	if shown < len(b.Groups) {
		header += m.theme.Subtle("+" + itoa(len(b.Groups)-shown) + " more")
	}
	out = append(out, " "+truncate(header, avail-1, "…"))
	out = append(out, " "+m.theme.Subtle(strings.Repeat("─", avail-1)))

	// The cells: row i of every shown column, side by side, until the body is
	// full. Each row is joined into one line and fitted, so a long cell can
	// never wrap a board row into two.
	rows := 0
	visible := b.Groups
	if shown > 0 && shown < len(b.Groups) {
		visible = b.Groups[:shown]
	}
	for _, g := range visible {
		if len(g.Rows) > rows {
			rows = len(g.Rows)
		}
	}
	for r := 0; r < rows && len(out) < f.bodyHeight(); r++ {
		var line string
		for _, g := range visible {
			cell := ""
			if r < len(g.Rows) {
				cell = boardCell(g.Rows[r])
			}
			line += fit(sanitizeLine(cell), perCol-1) + " "
		}
		out = append(out, " "+truncate(line, avail-1, "…"))
	}
	return out
}

// boardCell is one board row's summary text: its first non-empty declared
// cell. A board column is too narrow for a full table row, so the card shows
// the fact a reader scans for.
func boardCell(row view.Row) string {
	for _, c := range row.Cells {
		if c.Value != "" {
			return c.Value
		}
	}
	return row.ID
}

// bodyGraph draws a graph: the objects of the centered type as nodes, with the
// declared relations as edges. It is built from `view.GraphOf` — the nodes and
// edges are the toolkit's — so a type with relations renders as a graph.
//
// The graph is drawn as an adjacency list: one line per node, the title, then
// its outgoing edges indented beneath it. That reads at any terminal width
// (a character-coordinate drawing would not, and would not fit the body's
// height once a type has more than a handful of objects).
func (m *tuiModel) bodyGraph(f frame) []string {
	g := m.graph
	if len(g.Nodes) == 0 {
		return []string{" " + m.theme.Subtle("(no objects to draw)")}
	}
	outgoing := make(map[string][]view.Edge, len(g.Nodes))
	for _, e := range g.Edges {
		outgoing[e.From] = append(outgoing[e.From], e)
	}
	out := make([]string, 0, f.bodyHeight())
	out = append(out, " "+m.theme.Subtle(itoa(len(g.Nodes))+" node"+plural(len(g.Nodes))+
		" · "+itoa(len(g.Edges))+" edge"+plural(len(g.Edges))))
	for _, n := range g.Nodes {
		if len(out) >= f.bodyHeight() {
			break
		}
		label := n.Label
		if label == "" {
			label = n.ID
		}
		out = append(out, " "+truncate(m.theme.Title("● "+sanitizeLine(label)), f.innerWidth()-1, "…"))
		for _, e := range outgoing[n.ID] {
			if len(out) >= f.bodyHeight() {
				break
			}
			out = append(out, "   "+truncate(m.theme.Subtle("└─ "+sanitizeLine(e.Name)+" → ")+sanitizeLine(e.To), f.innerWidth()-1, "…"))
		}
	}
	return out
}

// boardOf builds the board view for a page of objects. It is called from
// refreshList alongside the list so a type's board is always current.
func boardOf(t object.Type, objs []object.Object) view.Board {
	return view.BoardOf(t, objs)
}

// graphOf builds the graph view for a page of objects.
func graphOf(t object.Type, objs []object.Object) view.Graph {
	return view.GraphOf(t, objs)
}
