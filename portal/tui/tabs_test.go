package tui

import (
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// The `current` tab's two contracts, both reported as bugs against the tabbed
// client (NAVI-661):
//
//  1. it shows the thought that is RUNNING, not whichever thought it happened
//     to be showing before — it pinned itself to a completed conversation while
//     new work ran unattended;
//  2. opening a row PUSHES a page and keeps the origin tab marked, rather than
//     looking like navigation to `current`.

// currentFixture builds three thoughts in a chain: done (complete), live
// (running), next (pending).
func currentFixture(t *testing.T) *tuiModel {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	mk := func(id string, deps ...string) {
		x := th(id, 4)
		x.DependsOn = deps
		if err := q.Enqueue(x); err != nil {
			t.Fatal(err)
		}
	}
	mk("done")
	mk("live", "done")
	mk("next", "done")
	drain(m)
	m.setBadge("done", func(b *badge) { b.status = "complete" })
	m.setBadge("live", func(b *badge) { b.status = "running" })
	m.setBadge("next", func(b *badge) { b.status = "pending" })
	m.refreshList()
	return m
}

// TestCurrentTabShowsTheRunningThought: entering `current` shows what is
// running, not a stale selection.
func TestCurrentTabShowsTheRunningThought(t *testing.T) {
	m := currentFixture(t)
	m.currentID = "done" // pretending the tab had been left on a finished thought
	m.goTab(tabChats)
	if m.currentID != "live" {
		t.Fatalf("current shows %q, want the running thought live", m.currentID)
	}
}

// TestCurrentTabFollowsTurnover: while the reader is ON the tab, the finished
// thought hands over to the next runner.
func TestCurrentTabFollowsTurnover(t *testing.T) {
	m := currentFixture(t)
	m.goTab(tabChats)
	if m.currentID != "live" {
		t.Fatalf("precondition: current shows %q, want live", m.currentID)
	}

	m.setBadge("live", func(b *badge) { b.status = "complete" })
	m.setBadge("next", func(b *badge) { b.status = "running" })
	m.refreshList()
	m.trackRunning("live")

	if m.currentID != "next" {
		t.Fatalf("current still shows %q after turnover, want next", m.currentID)
	}
}

// TestCurrentTabKeepsTheLastThoughtWhenIdle: with nothing running the finished
// conversation stays readable rather than blanking to an empty state.
func TestCurrentTabKeepsTheLastThoughtWhenIdle(t *testing.T) {
	m := currentFixture(t)
	m.goTab(tabChats)
	m.setBadge("live", func(b *badge) { b.status = "complete" })
	m.refreshList()
	m.trackRunning("live")
	if m.currentID != "live" {
		t.Fatalf("current dropped to %q; a finished conversation should stay", m.currentID)
	}
}

// TestOpeningAQueueRowPushesAPage: enter on a queue row opens the thought as a
// pushed page and leaves the QUEUE tab marked.
func TestOpeningAQueueRowPushesAPage(t *testing.T) {
	m := currentFixture(t)
	m.goTab(tabQueue)
	if got := m.activeTab(); got != tabQueue {
		t.Fatalf("precondition: active tab = %d, want queue", got)
	}
	m.sel = 1 // the running thought's row
	keyEnter(m)
	if m.mode != ModeLive {
		t.Fatalf("enter opened mode %q, want a pushed conversation", m.mode)
	}
	if got := m.activeTab(); got != tabQueue {
		t.Errorf("tab bar marks tab %d after opening a row, want the queue", got)
	}
}

// TestOpeningFromHomeKeepsHomeMarked: the same rule for a home box — `enter`
// pushes the navi page and keeps the home tab marked.
func TestOpeningFromHomeKeepsHomeMarked(t *testing.T) {
	m := currentFixture(t)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy", Favourite: true}}
	}, nil)
	m.goTab(tabHome)
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeNaviPage {
		t.Fatalf("enter opened mode %q, want the pushed navi page", m.mode)
	}
	if got := m.activeTab(); got != tabHome {
		t.Errorf("tab bar marks tab %d after opening from home, want home", got)
	}
	// esc returns to the tab the page was opened from.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.mode != ModeHome {
		t.Errorf("esc returned to mode %q, want home", m.mode)
	}
}
