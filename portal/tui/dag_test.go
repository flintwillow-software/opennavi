package tui

import (
	"strings"
	"testing"
)

// TestBlockDiagramOfAMultiLevelChain pins the block-diagram layout: nodes are
// BOXES arranged in one column per dependency level, with edges between them.
//
// The structure under test is the one the operator asked for explicitly:
//
//	t01 ─┬─ t11 ─── t1111
//	     └─ t12 ─┬─ t1211 ─── t121111
//	             └─ t1212
func TestBlockDiagramOfAMultiLevelChain(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id string, deps ...string) {
		x := th(id, 4)
		x.Prompt = id + " task"
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("t01")
	mk("t11", "t01")
	mk("t1111", "t11")
	mk("t12", "t01")
	mk("t1211", "t12")
	mk("t121111", "t1211")
	mk("t1212", "t12")
	drain(m)
	// Keep the whole tree ACTIVE: t11's branch stays because t1111 is running,
	// and t12's because its descendants are queued.
	m.setBadge("t01", func(b *badge) { b.status = "complete" })
	m.setBadge("t11", func(b *badge) { b.status = "complete" })
	m.setBadge("t1111", func(b *badge) { b.status = "running" })
	m.setBadge("t12", func(b *badge) { b.status = "pending" })
	m.setBadge("t1211", func(b *badge) { b.status = "pending" })
	m.setBadge("t121111", func(b *badge) { b.status = "pending" })
	m.setBadge("t1212", func(b *badge) { b.status = "pending" })
	m.refreshList()
	resize(m, 160, 40)

	view := m.View()
	// Boxes, not an indented list.
	for _, want := range []string{"┌", "┐", "└", "┘", "│"} {
		if !strings.Contains(view, want) {
			t.Errorf("diagram is not boxed (missing %q):\n%s", want, view)
		}
	}
	// ... and no leftover tree connectors from the old renderer.
	for _, unwanted := range []string{"├─ ", "└─ "} {
		if strings.Contains(view, unwanted) {
			t.Errorf("diagram still draws tree connectors (%q):\n%s", unwanted, view)
		}
	}
	// Every level of the requested structure is present, across four depths.
	for _, id := range []string{"t01", "t11", "t1111", "t12", "t1211", "t121111", "t1212"} {
		if !strings.Contains(view, id) {
			t.Errorf("node %q is missing from the diagram:\n%s", id, view)
		}
	}
	// Edges: at least one arrow between levels.
	if !strings.Contains(view, "▶") {
		t.Errorf("no edges are drawn between nodes:\n%s", view)
	}
}

// TestBlockDiagramWidthsGrowWithDepth: a deeper chain needs MORE columns, so
// each level sits further right than the one above it.
func TestBlockDiagramWidthsGrowWithDepth(t *testing.T) {
	cv := &chainView{
		rows: []chainRow{
			{id: "a", label: "root", status: "complete"},
			{id: "b", label: "child", status: "running", deps: []string{"a"}},
			{id: "c", label: "grandchild", status: "pending", deps: []string{"b"}},
		},
		ids:   []string{"a", "b", "c"},
		total: 3,
	}
	m := &tuiModel{theme: newThemeFor(false)}

	lines := m.renderDAG(cv, 100, 20)
	if lines == nil {
		t.Fatal("renderDAG returned nil for a three-level chain at 100 columns")
	}
	// Every box top, in reading order. A linear chain puts all three on the SAME
	// row, so this scans across each line rather than taking one per line.
	var starts []int
	for _, l := range lines {
		for i, r := range []rune(l) {
			if r == '┌' {
				starts = append(starts, i)
			}
		}
	}
	if len(starts) < 3 {
		t.Fatalf("expected three box tops, got %d:\n%s", len(starts), strings.Join(lines, "\n"))
	}
	for i := 1; i < len(starts); i++ {
		if starts[i] <= starts[i-1] {
			t.Errorf("column %d starts at %d, not right of %d: %s", i, starts[i], starts[i-1],
				strings.Join(lines, "\n"))
		}
	}
}

// TestBlockDiagramFallsBackWhenTooNarrow: below the box minimum the caller
// keeps the compact row list rather than drawing fragments of borders.
func TestBlockDiagramFallsBackWhenTooNarrow(t *testing.T) {
	cv := &chainView{
		rows: []chainRow{
			{id: "a", label: "root", status: "running"},
			{id: "b", label: "child", status: "pending", deps: []string{"a"}},
			{id: "c", label: "child2", status: "pending", deps: []string{"b"}},
			{id: "d", label: "child3", status: "pending", deps: []string{"c"}},
		},
		ids:   []string{"a", "b", "c", "d"},
		total: 4,
	}
	m := &tuiModel{theme: newThemeFor(false)}
	if got := m.renderDAG(cv, 24, 20); got != nil {
		t.Errorf("renderDAG drew boxes in 24 columns (want nil for the fallback):\n%s",
			strings.Join(got, "\n"))
	}
}

// TestBlockDiagramDrawsAMerge: a node with TWO dependencies shows two arrivals,
// not one.
//
// The first cut drew edges only for adjacent levels and let both horizontals
// land on the child's centre row, so a merge looked identical to a chain with a
// single parent — the extra dependency was invisible. This is the diamond the
// operator asked for:
//
//	t01 ─┬─ t11 ─┐
//	     └─ t12 ─┴─ t1111
func TestBlockDiagramDrawsAMerge(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id string, deps ...string) {
		x := th(id, 4)
		x.Prompt = id
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("t01")
	mk("t11", "t01")
	mk("t12", "t01")
	mk("t1111", "t11", "t12")
	drain(m)
	m.setBadge("t01", func(b *badge) { b.status = "complete" })
	m.setBadge("t11", func(b *badge) { b.status = "complete" })
	m.setBadge("t12", func(b *badge) { b.status = "running" })
	m.setBadge("t1111", func(b *badge) { b.status = "pending" })
	m.refreshList()
	resize(m, 120, 30)

	// The merge is drawn in the gutter immediately left of its box: a bar with
	// two joins and one arrow.
	lines := strings.Split(m.View(), "\n")
	joins := 0
	for _, l := range lines {
		joins += strings.Count(l, "┤")
	}
	if joins < 2 {
		t.Errorf("merge has %d joins, want at least 2 (one per dependency):\n%s",
			joins, strings.Join(lines, "\n"))
	}
	// And every node of the diamond is present.
	for _, id := range []string{"t01", "t11", "t12", "t1111"} {
		if !strings.Contains(m.View(), id) {
			t.Errorf("node %q missing:\n%s", id, m.View())
		}
	}
}
