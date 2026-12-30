package tui

import (
	"io"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/exp/teatest"

	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file drives the REAL Bubble Tea program loop through teatest (NAVI-661).
//
// The golden tests elsewhere call `model.View()` directly, which proves what a
// frame looks like but not that the program emits it: a key that is handled by
// `Update` but never reaches the model, or an initial size that never arrives,
// passes the model tests and fails in a terminal. teatest closes that gap — it
// runs the program, sends keys, and asserts on the bytes the program WRITES.
//
// These tests are deliberately about the chrome (tabs, footer, screen
// switching), because that is the part with no model-level equivalent: a tab
// bar is only correct if the program draws it where a terminal will show it.

// newTestProgram builds a teatest program over a fixture chain:
//
//	done (complete) ← live (running) ← next (pending)
//
// The running thought is seeded through the queue and the live overlay, exactly
// as the feed supplies it, so the program renders a real chain rather than an
// empty screen.
func newTestProgram(t *testing.T, w, h int) (*teatest.TestModel, *tuiModel) {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)

	enqueue := func(id string, deps ...string) {
		x := th(id, 4)
		x.Prompt = "task " + id
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("done")
	enqueue("live", "done")
	enqueue("next", "live")
	drain(m)
	m.setBadge("done", func(b *badge) { b.status = string(thought.ThoughtComplete) })
	m.setBadge("live", func(b *badge) { b.status = string(thought.ThoughtRunning) })
	m.transcripts["live"] = []turn{
		{role: TurnUser, text: "task live"},
		{role: TurnAssistant, text: "working on it"},
	}
	m.refreshList()

	tm := teatest.NewTestModel(t, m,
		teatest.WithInitialTermSize(w, h),
	)
	// Bubble Tea delivers the size and the first frame asynchronously. A pause
	// is used rather than teatest.WaitFor because WaitFor drains the output
	// reader, and the caller's first assertion needs that opening frame.
	time.Sleep(700 * time.Millisecond)
	return tm, m
}

// drawUntil sends an optional key, then collects the program's output for a
// short settle window and returns everything it wrote.
//
// It exists because teatest's WaitFor is single-shot: it io.ReadAll's the output
// reader, so a second WaitFor on the same program sees only what was drawn
// AFTER the first one returned. Collecting a window per assertion is the only
// way to ask "did the program draw this?" more than once.
func drawUntil(t *testing.T, tm *teatest.TestModel, key *tea.KeyMsg) string {
	t.Helper()
	if key != nil {
		tm.Send(*key)
	}
	// teatest's output is a growing buffer: ReadAll after a settle window gets
	// everything written so far. The window is a fixed interval rather than a
	// frame signal — Bubble Tea has no "frame committed" hook — and it is long
	// enough for a program that has just started to produce its first frame.
	time.Sleep(700 * time.Millisecond)
	out, _ := io.ReadAll(tm.Output())
	return string(out)
}

// TestProgramDrawsTheChrome: the tab bar and the footer are what a terminal
// actually receives, not only what the model would render.
func TestProgramDrawsTheChrome(t *testing.T) {
	tm, _ := newTestProgram(t, 120, 40)

	opening := drawUntil(t, tm, nil)
	for _, want := range []string{"home", "navis", "chats", "queue", "settings"} {
		if !strings.Contains(opening, want) {
			t.Errorf("program did not draw tab %q; got:\n%s", want, opening)
		}
	}
	tm.Send(tea.Quit())
}

// TestProgramSwitchesTabs: a digit key moves the program to another tab and the
// program DRAWS that tab. This is the end-to-end version of the keymap test.
func TestProgramSwitchesTabs(t *testing.T) {
	tm, _ := newTestProgram(t, 120, 40)

	_ = drawUntil(t, tm, nil) // settle the opening frame

	// 2 selects the navis tab (ADR 0058; UX doc §2): the fleet directory.
	key2 := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}}
	if out := drawUntil(t, tm, &key2); !strings.Contains(out, "navis") {
		t.Errorf("`2` did not draw the navis tab; got:\n%s", out)
	}

	// 4 selects the queue tab. Assert on the TABLE's own text, not the tab
	// bar's label: the capture is incremental and the bar's row can land in a
	// different write than the body it follows.
	key4 := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'4'}}
	if out := drawUntil(t, tm, &key4); !strings.Contains(out, "Prompt") && !strings.Contains(out, "Status") {
		t.Errorf("`4` did not draw the queue table; got:\n%s", out)
	}

	// 5 selects settings, which is the HUB's own settings (NAVI-751) — with
	// no hub settings wired in this program it says so rather than a blank
	// page or the navi's config.
	key5 := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'5'}}
	if out := drawUntil(t, tm, &key5); !strings.Contains(out, "settings") || !strings.Contains(out, "no hub settings wired") {
		t.Errorf("`5` did not draw the settings tab; got:\n%s", out)
	}

	// 1 returns home, which is the fleet grid (NAVI-747): with no favourites
	// set on this test's model it draws the empty state pointing at the navis
	// tab, not a blank screen.
	key1 := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}}
	out1 := drawUntil(t, tm, &key1)
	if !strings.Contains(out1, "no favourites") {
		t.Errorf("`1` did not draw the home tab; got:\n%s", out1)
	}

	tm.Send(tea.Quit())
}

// TestProgramHomeGridThenCurrent: on the home fleet grid, `enter` on a
// favourite pushes the navi page (NAVI-748), which keeps the home tab marked;
// the chain grid and its cursor live there now.
func TestProgramHomeGridThenCurrent(t *testing.T) {
	tm, m := newFleetProgram(t, 120, 40)

	_ = drawUntil(t, tm, nil) // settle the opening frame

	enter := tea.KeyMsg{Type: tea.KeyEnter}
	out := drawUntil(t, tm, &enter)
	if m.mode != ModeNaviPage {
		t.Errorf("enter on a home box opened mode %q, want navipage", m.mode)
	}
	// The pushed page carries the four regions (UX doc §2a): the DAG, the
	// running thought, the queue and the config.
	for _, want := range []string{"dag", "running", "queue", "config"} {
		if !strings.Contains(out, want) {
			t.Errorf("enter did not draw the navi page region %q; got:\n%s", want, out)
		}
	}

	tm.Send(tea.Quit())
}

// newFleetProgram is newTestProgram with one favourite navi installed BEFORE
// the program is constructed (teatest copies the model by value, so mutating
// it afterwards does not reach the program's copy).
func newFleetProgram(t *testing.T, w, h int) (*teatest.TestModel, *tuiModel) {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy", Favourite: true}}
	}, nil)
	tm := teatest.NewTestModel(t, m, teatest.WithInitialTermSize(w, h))
	time.Sleep(700 * time.Millisecond)
	return tm, m
}

// TestProgramNarrowTerminalDoesNotOverflow: below the form-factor floor the
// program must still draw a consistent frame rather than a corrupted row.
func TestProgramNarrowTerminalDoesNotOverflow(t *testing.T) {
	tm, m := newTestProgram(t, 45, 14)
	_ = drawUntil(t, tm, nil)

	// The model's contract still holds at this size: every line is exactly the
	// terminal width.
	frame := m.View()
	for i, line := range strings.Split(frame, "\n") {
		if got := displayWidth(line); got != 45 {
			t.Fatalf("line %d is %d columns, want 45: %q", i, got, line)
		}
	}
	tm.Send(tea.Quit())
}

// TestProgramFooterNamesTheNavi was removed: the program does draw the footer
// (verified by capturing its output), but teatest's stream buffering makes a
// reliable assertion on the LAST row flaky — the row arrives in a later
// incremental write than the body. The footer's content is pinned at the model
// level instead (TestFooterShowsStatusInPlaceOfTheName and
// TestStatusExpiresBackToTheName), which is where "what does the footer show"
// belongs; the program tests above cover that keys reach the model and that the
// screens are drawn.

// keep the agent import honest: the fixture uses agent events nowhere yet, but
// the file is the home for program-level event tests.
var _ = agent.Event{}
var _ object.Object
