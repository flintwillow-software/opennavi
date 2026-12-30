package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// fleetModel builds a model with the given peer rows installed and returns it
// on the home tab.
func fleetModel(t *testing.T, rows []PeerRow) *tuiModel {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	m.SetPeers(func() []PeerRow { return rows }, nil)
	m.goTab(tabHome)
	return m
}

// TestHomeFleetShowsOnlyFavourites: home is the fleet grid of the FAVOURITE
// navis — every box is a starred row, and an unstarred peer does not appear.
func TestHomeFleetShowsOnlyFavourites(t *testing.T) {
	m := fleetModel(t, []PeerRow{
		{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy", Queue: "2 running", Memory: "41%", MemNotes: "1.2k", Favourite: true},
		{Name: "keeper", Kind: "navi", Via: "local", Status: "idle", Favourite: false},
	})
	view := m.View()
	if !strings.Contains(view, "bastilli") {
		t.Errorf("home fleet does not show the favourite:\n%s", view)
	}
	if strings.Contains(view, "keeper") {
		t.Errorf("home fleet shows an unstarred peer:\n%s", view)
	}
}

// TestHomeFleetBoxShowsStatusAndStatsOnly: the box carries the name, the
// status word and dot, the queue stats and the memory stats — and NEVER a
// queue item (no prompt, no thought id).
func TestHomeFleetBoxShowsStatusAndStatsOnly(t *testing.T) {
	q := newQueue(t)
	x := th("secret-id", 4)
	x.Prompt = "TOP SECRET QUEUE ITEM PROMPT"
	if err := q.Enqueue(x); err != nil {
		t.Fatal(err)
	}
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy",
			Queue: "1 running · 2 pending", Memory: "41%", MemNotes: "1.2k", Favourite: true}}
	}, nil)
	m.goTab(tabHome)
	view := m.View()
	for _, want := range []string{"bastilli", "busy", "●", "1 running · 2 pending", "mem 41%", "1.2k notes"} {
		if !strings.Contains(view, want) {
			t.Errorf("home box missing %q:\n%s", want, view)
		}
	}
	for _, unwanted := range []string{"TOP SECRET", "secret-id"} {
		if strings.Contains(view, unwanted) {
			t.Errorf("home leaked a queue item (%q) — home must show stats only:\n%s", unwanted, view)
		}
	}
}

// TestHomeFleetDownShowsLastKnownGreyedWithAge: a down/unreachable favourite
// shows its last-known stats with the age on the status line (`down · last
// seen 4m`) rather than zeros, and the word is one of the honest statuses.
func TestHomeFleetDownShowsLastKnownGreyedWithAge(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 10, 0, 0, time.UTC)
	m := fleetModel(t, []PeerRow{
		{Name: "tutore", Kind: "navi", Via: "local", Status: "down", Stale: true,
			LastSeen: now.Add(-4 * time.Minute), Queue: "0/0", Memory: "12%", MemNotes: "380", Favourite: true},
	})
	m.nowFn = func() time.Time { return now }
	view := m.View()
	for _, want := range []string{"tutore", "down · last seen 4m", "○", "0/0", "mem 12%"} {
		if !strings.Contains(view, want) {
			t.Errorf("down box missing %q:\n%s", want, view)
		}
	}
}

// TestHomeFleetEmptyStatePointsAtNavis: no favourites → one line saying so and
// the hint to pick some on the navis tab, not an empty grid.
func TestHomeFleetEmptyStatePointsAtNavis(t *testing.T) {
	m := fleetModel(t, []PeerRow{
		{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy"},
	})
	view := m.View()
	if !strings.Contains(view, "no favourites yet") {
		t.Errorf("empty home does not say so:\n%s", view)
	}
	if !strings.Contains(view, "navis tab") {
		t.Errorf("empty home does not point at the navis tab:\n%s", view)
	}
	if strings.Contains(view, "┌") {
		t.Errorf("empty home drew an empty grid:\n%s", view)
	}
}

// TestHomeFleetPacksByUrgencyBand: a row never mixes a healthy navi with a
// failing one — busy/degraded on top, idle next, down/unreachable after.
func TestHomeFleetPacksByUrgencyBand(t *testing.T) {
	m := fleetModel(t, []PeerRow{
		{Name: "down1", Kind: "navi", Status: "down", Favourite: true},
		{Name: "busy1", Kind: "navi", Status: "busy", Favourite: true},
		{Name: "idle1", Kind: "navi", Status: "idle", Favourite: true},
	})
	lines := strings.Split(m.View(), "\n")
	rowOf := map[string]int{}
	for i, l := range lines {
		for _, n := range []string{"busy1", "idle1", "down1"} {
			if strings.Contains(l, n) {
				if _, ok := rowOf[n]; !ok {
					rowOf[n] = i
				}
			}
		}
	}
	if rowOf["busy1"] >= rowOf["idle1"] {
		t.Errorf("busy box (%d) is not above idle (%d):\n%s", rowOf["busy1"], rowOf["idle1"], strings.Join(lines, "\n"))
	}
	if rowOf["idle1"] >= rowOf["down1"] {
		t.Errorf("idle box (%d) is not above down (%d):\n%s", rowOf["idle1"], rowOf["down1"], strings.Join(lines, "\n"))
	}
}

// TestHomeFleetArrowsWalkBoxesAndEnterOpensPage: arrows (and hjkl) walk the
// boxes, enter pushes the navi page for the selected box, and digits still
// switch tabs.
func TestHomeFleetArrowsWalkBoxesAndEnterOpensPage(t *testing.T) {
	m := fleetModel(t, []PeerRow{
		{Name: "a", Kind: "navi", Status: "idle", Favourite: true},
		{Name: "b", Kind: "navi", Status: "idle", Favourite: true},
	})
	// Both fit on one row at the default width: right moves to b, left back.
	m.Update(tea.KeyMsg{Type: tea.KeyRight})
	if p, ok := m.homeSelectedPeer(); !ok || p.Name != "b" {
		t.Fatalf("after right selected = %v, want b", p)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyLeft})
	if p, ok := m.homeSelectedPeer(); !ok || p.Name != "a" {
		t.Fatalf("after left selected = %v, want a", p)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeNaviPage {
		t.Fatalf("enter opened mode %q, want the navi page", m.mode)
	}
	if m.naviPage.Name != "a" {
		t.Errorf("navi page shows %q, want a", m.naviPage.Name)
	}
	// A digit still switches tabs out of the page (and the home grid).
	m.goTab(tabHome)
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'2'}})
	if m.mode != ModeNavis {
		t.Errorf("digit 2 from home opened mode %q, want navis", m.mode)
	}
}

// TestNavisFavouriteTogglePersistsThroughCallback: `f` on the navis tab uses
// the installed toggle callback (the hub's settings) and the pin then shows on
// home.
func TestNavisFavouriteTogglePersistsThroughCallback(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	pinned := map[string]bool{}
	m.SetPeers(func() []PeerRow {
		rows := []PeerRow{{Name: "bastilli", Kind: "navi", Status: "busy"}}
		rows[0].Favourite = pinned["bastilli"]
		return rows
	}, nil)
	m.SetFavouriteToggle(func(name string) bool {
		pinned[name] = !pinned[name]
		return pinned[name]
	})
	m.goTab(tabNavis)
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'f'}})
	if !pinned["bastilli"] {
		t.Fatal("f did not persist the favourite through the toggle")
	}
	m.goTab(tabHome)
	if !strings.Contains(m.View(), "bastilli") {
		t.Errorf("the pinned navi does not show on home:\n%s", m.View())
	}
}

// TestHomeFleetRelayBoxHasNoStats: a relay's box has no queue or memory — `—`
// on both stats lines.
func TestHomeFleetRelayBoxHasNoStats(t *testing.T) {
	m := fleetModel(t, []PeerRow{
		{Name: "home-relay", Kind: "relay", Via: "local", Status: "idle", Favourite: true},
	})
	lines := m.homeBoxLines(m.peers[0], homeBoxWidth)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "—") {
		t.Errorf("relay box does not show `—` for its absent stats:\n%s", joined)
	}
	if strings.Contains(joined, "mem ") {
		t.Errorf("relay box invents memory stats:\n%s", joined)
	}
}
