package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/portal"
)

// ── scrolling (NAVI-713) ────────────────────────────────────────────────
//
// Three ways the TUI could not scroll a screen taller than the body region:
// the queue rendered every row and let the frame clip them, a streamed agent
// event reset the conversation's follow state (yanking a scrolled-back reader
// to the tail), and home's chain grid dropped tiles below the fold while the
// cursor still walked onto them. All three are reproduced below.

// TestQueueScrollsTheWindowToTheSelection: the queue page draws a WINDOW of
// rows that follows the selection, rather than appending all of them for the
// frame to clip.
func TestQueueScrollsTheWindowToTheSelection(t *testing.T) {
	m, q, _ := runningModel(t)
	for i := 0; i < 40; i++ {
		if err := q.Enqueue(th("t"+itoa(i), 4)); err != nil {
			t.Fatal(err)
		}
	}
	resize(m, 120, 20)
	m.refreshList()
	m.mode = ModeList
	if len(m.list.Rows) < 30 {
		t.Fatalf("precondition: only %d rows on the page", len(m.list.Rows))
	}

	// With the selection on the FIRST row the top of the table is visible and
	// the tail is not.
	m.sel = 0
	top := m.View()
	if !strings.Contains(top, "task t0") {
		t.Fatalf("first row missing from the top of the table:\n%s", top)
	}
	firstSel := m.list.Rows[0].ID

	// Walk the selection to the LAST row: the window must move with it.
	m.sel = len(m.list.Rows) - 1
	lastSel := m.list.Rows[m.sel].ID
	view := m.View()
	lines := strings.Split(view, "\n")
	marker := ""
	for _, l := range lines {
		if strings.Contains(l, "▸") {
			marker = l
		}
	}
	if marker == "" {
		t.Fatalf("the selection walked off the screen (no marker in the view):\n%s", view)
	}
	if !strings.Contains(marker, lastSel) {
		t.Errorf("the marker is on the wrong row: want %q, got %q", lastSel, marker)
	}
	if strings.Contains(marker, firstSel) && firstSel != lastSel {
		t.Errorf("the marker is still on the first row %q", firstSel)
	}
	// The reader is told the page is cut and which slice they see.
	if !strings.Contains(view, "rows ") || !strings.Contains(view, " of "+itoa(len(m.list.Rows))) {
		t.Errorf("no position hint for a windowed table:\n%s", view)
	}

	// Moving back to the top brings the first row back.
	m.sel = 0
	if got := m.View(); !strings.Contains(got, "task t0") {
		t.Errorf("scrolling back to the top did not restore the first row:\n%s", got)
	}
}

// TestChatKeepsScrollPositionAcrossStreamedEvents: a streamed delta must not
// resume tail-follow — only opening a conversation (or ctrl+f) does that.
func TestChatKeepsScrollPositionAcrossStreamedEvents(t *testing.T) {
	m, _, _ := runningModel(t)
	resize(m, 100, 24)
	for i := 0; i < 30; i++ {
		m.chat.append(turn{role: TurnAssistant, text: "line " + itoa(i)})
	}
	m.chat.dirty = true
	m.View() // establishes content and the tail position

	m.Update(tea.KeyMsg{Type: tea.KeyUp})
	if m.chat.following {
		t.Fatal("precondition: scrolling up did not suspend follow")
	}
	before := m.View()

	// The thought streams: a content delta arrives for the open conversation.
	m.chatAgentEvent(portal.Event{ThoughtID: "r1", Kind: "content_delta", Detail: "more text"})
	if m.chat.following {
		t.Error("a streamed delta resumed tail-follow and yanked the reader to the bottom")
	}
	after := m.View()
	if at := strings.Index(after, "line "); at >= 0 {
		beforeAt := strings.Index(before, "line ")
		if after[at:at+20] != before[beforeAt:beforeAt+20] {
			t.Errorf("the visible window moved on a streamed delta:\nbefore:\n%s\nafter:\n%s", before, after)
		}
	}

	// ctrl+f is still the explicit way back to the tail.
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlF})
	if !m.chat.following {
		t.Error("ctrl+f did not resume following")
	}
	if tail := m.View(); !strings.Contains(tail, "more text") {
		t.Errorf("jump-to-tail did not reach the newest turn:\n%s", tail)
	}
}

// TestHomeGridScrollsToTheSelectedTile: the chain grid keeps the cursor's
// chain on screen even when the tiles overflow the body region.
func TestHomeGridScrollsToTheSelectedTile(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	for i := 0; i < 24; i++ {
		x := th("p"+itoa(i), 4)
		x.Prompt = "task p" + itoa(i)
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	drain(m)
	resize(m, 100, 20)
	m.refreshList()
	m.openNavipageForTest("navi")

	grid := m.gridFor()
	if grid == nil {
		t.Fatal("no chain grid")
	}
	if len(grid.ids) < 20 {
		t.Fatalf("precondition: only %d grid nodes", len(grid.ids))
	}
	// With the cursor on the first node, the top of the grid is in view.
	first := grid.ids[0]
	if !strings.Contains(m.View(), first) {
		t.Errorf("the first chain %q is not on screen", first)
	}

	// Walk the cursor to the last node: the grid must scroll so that tile is
	// visible (previously the rows below the fold were dropped while the
	// cursor still moved onto them).
	for i := 0; i < len(grid.ids); i++ {
		m.Update(tea.KeyMsg{Type: tea.KeyDown})
	}
	sel, ok := m.chainSelected(m.gridFor())
	if !ok {
		t.Fatal("no chain selected after walking the grid")
	}
	if sel == first {
		t.Fatal("the cursor did not move down the grid")
	}
	view := m.View()
	if !strings.Contains(view, "task "+sel) {
		t.Errorf("the selected chain %q was not scrolled into view:\n%s", sel, view)
	}
}
