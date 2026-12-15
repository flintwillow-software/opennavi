package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// The editable buffer (NAVI-661): the input used to be a plain string with
// append and backspace, so the cursor was pinned to the end and a typo
// mid-sentence could only be fixed by deleting back to it.

func TestInputCursorEdits(t *testing.T) {
	in := newInput("hello")
	if in.cur != 5 {
		t.Fatalf("cursor = %d, want 5 (at the end)", in.cur)
	}
	in = in.Left().Left()
	if in.cur != 3 {
		t.Fatalf("after two Left: cursor = %d, want 3", in.cur)
	}
	in = in.Insert("X")
	if got := in.String(); got != "helXlo" {
		t.Errorf("insert at cursor = %q, want helXlo", got)
	}
	// Backspace deletes BEFORE the caret — the character just typed.
	if got := in.Backspace().String(); got != "hello" {
		t.Errorf("backspace = %q, want hello", got)
	}
	// Delete removes the character AFTER the caret.
	in = newInput("hello").Home()
	if got := in.Delete().String(); got != "ello" {
		t.Errorf("delete at home = %q, want ello", got)
	}
	// Home and End jump without wrapping.
	if got := newInput("abc").End(); got.cur != 3 {
		t.Errorf("End cursor = %d, want 3", got.cur)
	}
	if got := newInput("abc").Home().Left(); got.cur != 0 {
		t.Errorf("Left at home wrapped to %d", got.cur)
	}
	if got := newInput("abc").End().Right(); got.cur != 3 {
		t.Errorf("Right at end wrapped to %d", got.cur)
	}
	// Kill-to-start is the shell's ctrl+u: everything before the caret.
	if got := newInput("abcdef").Left().Left().KillToStart().String(); got != "ef" {
		t.Errorf("kill-to-start = %q, want ef", got)
	}
	if got := newInput("abcdef").Left().Left().KillToEnd().String(); got != "abcd" {
		t.Errorf("kill-to-end = %q, want abcd", got)
	}
}

func TestInputRenderPutsTheCaretAtTheCursor(t *testing.T) {
	in := newInput("ab").Left()
	if got := in.Render("^"); got != "a^b" {
		t.Errorf("caret mid-text = %q, want a^b", got)
	}
	if got := newInput("ab").Render("^"); got != "ab^" {
		t.Errorf("caret at end = %q, want ab^", got)
	}
	if got := newInput("ab").Home().Render("^"); got != "^ab" {
		t.Errorf("caret at start = %q, want ^ab", got)
	}
}

// TestArrowKeysMoveTheCursorInTheSteerBox is the reported defect, end to end:
// left/right reach the model from a key press and the inserted rune lands where
// the caret is, not at the end.
func TestArrowKeysMoveTheCursorInTheSteerBox(t *testing.T) {
	m, _, _ := runningModel(t)
	m.theme = newThemeFor(false)
	resize(m, 80, 24)
	m.goTab(tabCurrent)

	keyRunes(t, m, "hello world")
	for i := 0; i < 2; i++ {
		_, _ = m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	}
	keyRunes(t, m, "X")
	if got := m.input.String(); got != "hello worXld" {
		t.Fatalf("text = %q, want hello worXld (the rune inserted at the caret)", got)
	}
	// And the caret is DRAWN there, not at the end.
	view := m.View()
	if !strings.Contains(view, "hello worX█ld") {
		t.Errorf("caret is not drawn at the cursor:\n%s", view)
	}
}

// TestCursorKeysReachTheEnqueueFlow: the staged `n` flow uses the same buffer, so
// the arrows work there too — the two input paths cannot diverge.
func TestCursorKeysReachTheEnqueueFlow(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	keyRunes(t, m, "n")
	keyRunes(t, m, "prio")
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyHome})
	keyRunes(t, m, ">> ")
	if got := m.input.String(); got != ">> prio" {
		t.Fatalf("input = %q, want '>> prio'", got)
	}
}
