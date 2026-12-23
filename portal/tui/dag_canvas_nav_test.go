package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// TestCanvasArrowsWalkDependencyEdges: on a two-branch chain the cursor moves
// left to the parent and right to a child rather than walking a flat list.
func TestCanvasArrowsWalkDependencyEdges(t *testing.T) {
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
	mk("root")
	mk("left", "root")
	mk("right", "root")
	mk("leaf", "left")
	drain(m)
	for _, id := range []string{"root", "left"} {
		m.setBadge(id, func(b *badge) { b.status = "complete" })
	}
	m.setBadge("right", func(b *badge) { b.status = "pending" })
	m.setBadge("leaf", func(b *badge) { b.status = "pending" })
	resize(m, 160, 40)
	m.refreshList()
	m.mode = ModeHome
	m.dagSelID = "leaf"

	// left: leaf -> its parent (left)
	m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if sel, _ := m.chainSelected(m.gridFor()); sel != "left" {
		t.Fatalf("left from leaf = %q, want left (its parent)", sel)
	}
	// left again: left -> root
	m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if sel, _ := m.chainSelected(m.gridFor()); sel != "root" {
		t.Fatalf("left from left = %q, want root", sel)
	}
	// right: root -> a child (left or right, whichever the layout puts nearest)
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if sel, _ := m.chainSelected(m.gridFor()); sel != "left" && sel != "right" {
		t.Fatalf("right from root = %q, want a child of root", sel)
	}
}

// TestFoldedChainDrawsEdgesBetweenFoldedBoxes: a chain deeper than the terminal
// is wide folds onto the last column, and the folded parent→child edges are
// drawn — the earlier fold left the folded boxes unconnected (NAVI-741).
func TestFoldedChainDrawsEdgesBetweenFoldedBoxes(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	prev := ""
	for i := 0; i < 15; i++ {
		id := "d" + itoa(i)
		x := th(id, 4)
		x.Prompt = id + " task"
		if prev != "" {
			x.DependsOn = []string{prev}
		}
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
		prev = id
	}
	drain(m)
	for i := 0; i < 15; i++ {
		id := "d" + itoa(i)
		if i < 14 {
			m.setBadge(id, func(b *badge) { b.status = "complete" })
		} else {
			m.setBadge(id, func(b *badge) { b.status = "pending" })
		}
	}
	resize(m, 200, 50)
	m.refreshList()
	v := m.View()
	if strings.Contains(v, "└─ ") {
		t.Errorf("the folded chain fell back to the tree connector")
	}
	// The last column holds a vertical folded edge: a corner glyph in the
	// gutter right of the box (`┐` / `┘`), proving the folded child is linked.
	if !strings.Contains(v, "┐") || !strings.Contains(v, "┘") {
		t.Errorf("no folded edge glyphs (`┐`/`┘`) drawn for the clamped column:\n%s", v)
	}
}
