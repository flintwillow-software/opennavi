package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/object"

	tea "github.com/charmbracelet/bubbletea"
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
	m.openNavipageForTest("navi")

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
	m.openNavipageForTest("navi")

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

// TestSingleThoughtIsStillABox: a running thought with NO dependencies is a
// chain of one and gets a tile, not the flat fallback list.
//
// The grid used to require at least one in-set EDGE, so a lone running thought
// fell through to the queue list — the fallback that exists for "there is no
// active work" — which made a busy navi look idle.
func TestSingleThoughtIsStillABox(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	x := th("solo", 4)
	x.Prompt = "I want to test your multi-thought queuing capability"
	if err := q.Enqueue(x); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)
	m.refreshList()
	resize(m, 100, 20)
	m.openNavipageForTest("navi")

	view := m.View()
	if !strings.Contains(view, "┌") || !strings.Contains(view, "│") {
		t.Errorf("a lone running thought is not drawn as a box:\n%s", view)
	}
	if strings.Contains(view, "queue ·") {
		t.Errorf("a lone running thought fell back to the queue list:\n%s", view)
	}
	if !strings.Contains(m.naviPageSummary(), "1 chain") {
		t.Errorf("navi page summary = %q, want it to report one chain", m.naviPageSummary())
	}
}

// TestQueuedWorkOutsideTheRunningChainAppears: a pending thought with no
// relationship to the running one is still "up next" and gets its own tile.
//
// Seeding only the RUNNING thoughts hid it: the queue showed four thoughts and
// home showed three, because the unrelated pending thought sat outside the
// running thought's closure.
func TestQueuedWorkOutsideTheRunningChainAppears(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id, prompt string, deps ...string) {
		x := th(id, 4)
		x.Prompt = prompt
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("weather", "What's the weather like in San Bruno") // unrelated, pending
	mk("t1", "test multi-thought queuing")
	mk("t2", "Look into how to make root beer", "t1")
	mk("t3", "Create a step-by-step guide", "t2")
	drain(m)
	m.setBadge("t1", func(b *badge) { b.status = "complete" })
	m.setBadge("t2", func(b *badge) { b.status = "running" })
	m.setBadge("t3", func(b *badge) { b.status = "pending" })
	m.refreshList()
	resize(m, 120, 30)
	m.openNavipageForTest("navi")

	grid := m.gridFor()
	if grid == nil {
		t.Fatal("no grid: home fell back to the list")
	}
	// Two tiles: the running chain and the lone pending thought.
	if len(grid.tiles) != 2 {
		t.Fatalf("home shows %d tiles, want 2 (the chain and the queued thought)", len(grid.tiles))
	}
	view := m.View()
	if !strings.Contains(view, "weather") {
		t.Errorf("the queued thought is missing from home:\n%s", view)
	}
	if got := m.naviPageSummary(); !strings.Contains(got, "2 chains") {
		t.Errorf("navi page summary = %q, want 2 chains", got)
	}
}

// TestQuitWorksFromHome: `q` exits from the screen the TUI opens on. Home
// dispatches to the grid's key handler before the shared keymap, so quit has to
// be handled there too.
func TestQuitWorksFromHome(t *testing.T) {
	m := currentFixture(t)
	m.goTab(tabHome)
	if quit := m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}); !quit {
		t.Error("`q` did not quit from the home grid")
	}
}

// TestHomeRowsAreAsTallAsTheirTiles: the grid packs rows by CONTENT, not by an
// equal share of the body.
//
// Sharing the height equally gave a one-thought row the same band as a
// four-level chain, so the grid spread into mostly empty rows and the boxes
// drifted far apart vertically.
func TestHomeRowsAreAsTallAsTheirTiles(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id, prompt string, deps ...string) {
		x := th(id, 4)
		x.Prompt = prompt
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("w1", "What's the weather like in San Bruno")
	mk("w2", "What's the weather like in San Bruno tomorrow")
	mk("t1", "test multi-thought queuing")
	mk("t2", "Look into how to make root beer", "t1")
	mk("t3", "Create a step-by-step guide", "t2")
	drain(m)
	for _, id := range []string{"w1", "w2", "t1", "t2", "t3"} {
		m.setBadge(id, func(b *badge) { b.status = "pending" })
	}
	m.setBadge("t2", func(b *badge) { b.status = "running" })
	m.refreshList()
	resize(m, 120, 40)
	m.openNavipageForTest("navi")

	lines := strings.Split(m.View(), "\n")
	// Find the last row holding a box bottom, and require that the content is
	// packed: the grid must not stretch to the bottom of the terminal.
	lastBox := 0
	for i, l := range lines {
		if strings.Contains(l, "└") {
			lastBox = i
		}
	}
	if lastBox > 14 {
		t.Errorf("grid content ends at row %d of %d; rows are not sized to content:\n%s",
			lastBox, len(lines), strings.Join(lines, "\n"))
	}
}

// TestHomeOrdersTilesByUrgency: the grid's HEIGHT carries priority — the work
// that runs soonest is on the top row.
//
// Tiles used to sort by their ROOT's status, which put a pending standalone
// thought above a chain whose root was complete but which had a thought
// running right now. Urgency now comes from each tile's most-actionable
// thought, with queue priority as the tie-break (0 is most urgent, ADR 0035).
func TestHomeOrdersTilesByUrgency(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id, prompt string, prio int, deps ...string) {
		x := th(id, prio)
		x.Prompt = prompt
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("w1", "weather tomorrow", 9)
	mk("w2", "weather today", 5)
	mk("t1", "I want to test", 4)
	mk("t2", "Research root beer", 4, "t1")
	mk("t3", "Using the research", 4, "t2")
	drain(m)
	m.setBadge("t1", func(b *badge) { b.status = "complete" })
	m.setBadge("t2", func(b *badge) { b.status = "running" })
	m.setBadge("t3", func(b *badge) { b.status = "pending" })
	m.refreshList()
	resize(m, 120, 30)
	m.openNavipageForTest("navi")

	grid := m.gridFor()
	if grid == nil {
		t.Fatal("no grid")
	}
	// The running chain first, then the queued singles by priority.
	if got := grid.tiles[0].ids; len(got) == 0 || got[0] != "t1" {
		t.Errorf("first tile starts with %v, want the running chain (t1…)", got)
	}
	if len(grid.tiles) < 3 {
		t.Fatalf("grid has %d tiles, want 3", len(grid.tiles))
	}
	if grid.tiles[1].ids[0] != "w2" || grid.tiles[2].ids[0] != "w1" {
		t.Errorf("queued tiles ordered %q then %q, want w2 (p5) before w1 (p9)",
			grid.tiles[1].ids, grid.tiles[2].ids)
	}

	// And the BANDS are on separate ROWS: height is the signal, so a running
	// tile and a pending tile must not share a line — otherwise the ordering is
	// right in the data and invisible on screen.
	lines := strings.Split(m.View(), "\n")
	rowOf := map[string]int{}
	for i, l := range lines {
		for _, id := range []string{"I want to test", "weather today", "weather tomorrow"} {
			if strings.Contains(l, id) {
				if _, ok := rowOf[id]; !ok {
					rowOf[id] = i
				}
			}
		}
	}
	if rowOf["I want to test"] == rowOf["weather today"] {
		t.Errorf("the running tile shares a row (%d) with a queued tile; height says nothing:\n%s",
			rowOf["I want to test"], strings.Join(lines, "\n"))
	}
	if rowOf["I want to test"] > rowOf["weather today"] {
		t.Errorf("the running tile is BELOW the queued one (rows %d vs %d)",
			rowOf["I want to test"], rowOf["weather today"])
	}
}

// TestBoxOutlineCarriesTheLifecycle pins the colour map of the block diagram.
//
// The lifecycle lives on the box OUTLINE and the text stays uniform, so a grid
// can be scanned as colour alone. The assertion is on the STYLE chosen rather
// than on rendered escape codes, because lipgloss downgrades colour to the
// terminal's profile — in a test process the codes may be plain or 16-colour,
// but the mapping must still be one style per lifecycle and never two states
// sharing one.
func TestBoxOutlineCarriesTheLifecycle(t *testing.T) {
	th := newThemeFor(true)
	colour := func(s string) string { return fmt.Sprintf("%v", th.boxColorFor(s)) }
	want := map[string]string{
		"complete":       colour("complete"),
		"running":        colour("running"),
		"pending":        colour("pending"),
		"blocked":        colour("blocked"),
		"awaiting_input": colour("awaiting_input"),
		"cancelled":      colour("cancelled"),
	}
	// Distinct: six lifecycles, six colours.
	seen := map[string]string{}
	for status, c := range want {
		if prev, dup := seen[c]; dup {
			t.Errorf("%q and %q share a colour (%s)", status, prev, c)
		}
		seen[c] = status
	}
	// Paused is blocked-in-progress, and failed is as dead as cancelled.
	if colour("paused") != want["blocked"] {
		t.Error("paused does not use the blocked colour")
	}
	if colour("failed") != want["cancelled"] {
		t.Error("failed does not use the cancelled colour")
	}
	// awaiting_input is a conversation waiting for the user, not a paused
	// thought (ADR 0050 decision 12): it must read as its own state.
	if colour("awaiting_input") == colour("paused") || colour("awaiting_input") == colour("blocked") {
		t.Error("awaiting_input shares the paused/blocked colour")
	}
	// An unknown status reads as "up next" rather than shouting.
	if colour("whatever") != want["pending"] {
		t.Error("an unknown status does not fall back to the pending colour")
	}

	// The thought the queue will CLAIM next is not merely pending: it is what
	// happens next, and gets a colour of its own so a row holding several queued
	// thoughts still says which one goes first.
	head := fmt.Sprintf("%v", th.boxColorForNext("pending", true))
	if head == want["pending"] {
		t.Error("the queue head shares the queued colour")
	}
	for status, c := range want {
		if status == "pending" {
			continue
		}
		if head == c {
			t.Errorf("the queue head shares the %q colour", status)
		}
	}
	// The distinction is for PENDING work only: a running or complete thought
	// that happens to be flagged must keep its lifecycle colour.
	if got := fmt.Sprintf("%v", th.boxColorForNext("running", true)); got != want["running"] {
		t.Error("the next flag overrode a running thought's colour")
	}
}

// TestBoxesShowTheirPriority: every node's queue priority is on its box.
//
// Height conveys priority BETWEEN tiles, so inside a chain it vanished: a
// blocked child at p1 looked equal to its p4 parent, even though it jumps the
// queue the moment the parent finishes. The priority rides the box's right edge
// so it survives any layout.
func TestBoxesShowTheirPriority(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id string, prio int, deps ...string) {
		x := th(id, prio)
		x.Prompt = id
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("parent", 4)
	mk("child", 1, "parent")
	drain(m)
	m.setBadge("parent", func(b *badge) { b.status = "running" })
	m.setBadge("child", func(b *badge) { b.status = "blocked" })
	m.refreshList()
	// The chain grid lives in the navi page's DAG region (NAVI-748); render
	// that region at a size that fits the whole two-node chain so the test
	// pins the BOXES' priority cells rather than the page's row budget.
	m.openNavipageForTest("navi")
	resize(m, 140, 40)
	view := strings.Join(m.naviPageDAG(140, 24), "\n")
	for _, want := range []string{"p4", "p1"} {
		if !strings.Contains(view, want) {
			t.Errorf("box does not show %q:\n%s", want, view)
		}
	}
}

// TestNextMarkerFollowsTheQueue: the "runs next" highlight moves when the queue
// changes — a higher-priority thought arriving, or the current head being
// superseded — rather than sticking to whatever was next when the grid was
// first built.
func TestNextMarkerFollowsTheQueue(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id string, prio int, deps ...string) {
		x := th(id, prio)
		x.Prompt = id
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("root", 4)
	mk("a", 5)
	mk("b", 9)
	drain(m)
	m.setBadge("root", func(b *badge) { b.status = "running" })
	m.setBadge("a", func(b *badge) { b.status = "pending" })
	m.setBadge("b", func(b *badge) { b.status = "pending" })
	m.refreshList()
	if got := m.nextThought(); got != "a" {
		t.Fatalf("next = %q, want a (p5 beats p9)", got)
	}

	// A higher-priority thought arrives: it becomes the head.
	mk("c", 1)
	drain(m)
	m.setBadge("c", func(b *badge) { b.status = "pending" })
	m.refreshList()
	if got := m.nextThought(); got != "c" {
		t.Errorf("next = %q after a p1 thought arrived, want c", got)
	}

	// The head is superseded — it goes away, and the marker returns to the
	// best of the rest.
	m.badges["c"] = badge{status: "cancelled"}
	if got := m.nextThought(); got != "a" {
		t.Errorf("next = %q after the head was cancelled, want a", got)
	}
}

// TestRunningIsAlwaysFirstInQueueSort: a running thought sorts above everything
// regardless of the chosen key. It is the work happening now; a priority order
// buries it, because a running thought has already left the queue.
func TestRunningIsAlwaysFirstInQueueSort(t *testing.T) {
	mk := func(id, status string, prio int) object.Object {
		return object.Object{Type: "thought", ID: id, Fields: map[string]any{
			"id": id, "status": status, "priority": prio,
			"created_at": time.Now(), "updated_at": time.Now(),
		}}
	}
	objs := []object.Object{
		mk("p1", "pending", 1),
		mk("run", "running", 9), // worst priority, must still lead
		mk("p2", "pending", 2),
	}
	for _, key := range []sortKey{sortPriority, sortStatus, sortCreated, sortUpdated} {
		got := sortRows(objs, key, nil)
		if got[0].ID != "run" {
			t.Errorf("sort key %v put %q first, want the running thought",
				key, got[0].ID)
		}
	}
}

// TestNextHeadIncludesABlockedChild: the "runs next" highlight follows PRIORITY
// among all queued work, including a child that is merely waiting on its
// parent.
//
// It used to require a claimable-now thought, so a p3 child behind a running
// parent lost the highlight to a p5 thought that will run AFTER it.
func TestNextHeadIncludesABlockedChild(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id string, prio int, deps ...string) {
		x := th(id, prio)
		x.Prompt = id
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("root", 4)
	mk("kid", 3, "root")
	mk("later", 5)
	drain(m)
	m.setBadge("root", func(b *badge) { b.status = "running" })
	m.setBadge("kid", func(b *badge) { b.status = "blocked" })
	m.setBadge("later", func(b *badge) { b.status = "pending" })
	m.refreshList()

	if got := m.nextThought(); got != "kid" {
		t.Errorf("next = %q, want the p3 child (it runs before the p5 thought)", got)
	}
}

// TestNextHeadBreaksTiesByArrival: within one priority band the EARLIER thought
// is the head, because that is the order the queue claims in (ADR 0035).
//
// The comparison had its arguments the wrong way round, so among equal
// priorities the NEWEST won: with three children queued c1, c2, c3 the
// highlight jumped to c3 before c1 or c2 had ever been marked.
func TestNextHeadBreaksTiesByArrival(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()

	enqueue := func(id string, prio int, deps ...string) {
		x := th(id, prio)
		x.Prompt = id
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("root", 4)
	enqueue("c1", 4, "root")
	enqueue("c2", 4, "root")
	enqueue("c3", 4, "root")
	drain(m)
	m.setBadge("root", func(b *badge) { b.status = "running" })
	for _, id := range []string{"c1", "c2", "c3"} {
		m.setBadge(id, func(b *badge) { b.status = "blocked" })
	}
	m.refreshList()

	if got := m.nextThought(); got != "c1" {
		t.Fatalf("next = %q, want c1 (earliest arrival in the band)", got)
	}
	// As the head is superseded the marker moves forward in ARRIVAL order, not
	// backwards to the newest.
	m.setBadge("c1", func(b *badge) { b.status = "complete" })
	m.refreshList()
	if got := m.nextThought(); got != "c2" {
		t.Errorf("next = %q after c1 completed, want c2", got)
	}
}

// TestBlockedSortsBelowPending: in the queue's priority sort a BLOCKED thought
// sorts below runnable work, whatever its priority.
//
// A blocked thought carries its queue priority in the data but cannot be
// claimed, so ranking it by priority alone put a blocked p1 above a runnable
// p5 — reading as "this runs first" when it cannot run at all. The status group
// (running, pending, blocked, terminal) now leads the chosen key.
func TestBlockedSortsBelowPending(t *testing.T) {
	mk := func(id, status string, prio int) object.Object {
		return object.Object{Type: "thought", ID: id, Fields: map[string]any{
			"id": id, "status": "pending", "priority": prio,
			"created_at": time.Now(), "updated_at": time.Now(),
		}}
	}
	objs := []object.Object{
		mk("blocked-p1", "blocked", 1),
		mk("pending-p5", "pending", 5),
		mk("running-p9", "running", 9),
	}
	// The display status is the overlay's: a blocked row is "pending" in the
	// data, so the sort needs the surface's own view of it.
	display := map[string]string{
		"blocked-p1": "blocked", "pending-p5": "pending", "running-p9": "running",
	}
	statusOf := func(id string) string { return display[id] }

	got := sortRows(objs, sortPriority, statusOf)
	want := []string{"running-p9", "pending-p5", "blocked-p1"}
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("priority sort = [%s %s %s], want %v",
				got[0].ID, got[1].ID, got[2].ID, want)
		}
	}
}
