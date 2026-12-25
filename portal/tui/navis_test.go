package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// TestFiveTabsInOrder pins the five-tab bar (ADR 0058; UX doc "The five tabs"):
// home · navis · chats · queue · settings, selected by 1-5, home = index 0.
func TestFiveTabsInOrder(t *testing.T) {
	want := []string{"home", "navis", "chats", "queue", "settings"}
	if len(tabLabels) != len(want) {
		t.Fatalf("tabLabels = %v, want %v", tabLabels, want)
	}
	for i, w := range want {
		if tabLabels[i] != w {
			t.Errorf("tab %d = %q, want %q", i, tabLabels[i], w)
		}
	}
	if tabHome != 0 {
		t.Errorf("tabHome = %d, want 0 (so 1 is always home)", tabHome)
	}
}

// TestNavisTabEmptyState: with no peers, the navis tab says the peer list is
// empty and names the file it reads — not a blank panel.
func TestNavisTabEmptyState(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.goTab(tabNavis)
	out := strings.Join(m.bodyNavis(newFrame(100, 30, m.theme)), "\n")
	if !strings.Contains(out, "no peers configured") {
		t.Errorf("empty navis tab does not say the list is empty:\n%s", out)
	}
	if !strings.Contains(out, "peers.yaml") {
		t.Errorf("empty navis tab does not name the peer file:\n%s", out)
	}
}

// TestNavisTabRendersPeers pins the fleet table: a navi row and a relay row,
// the favourite star, and the honest status word.
func TestNavisTabRendersPeers(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "bastilli", Kind: "navi", Via: "local", Endpoint: "http://10.0.0.51:8090",
				Status: "busy", Queue: "2/3", Memory: "41%", MemNotes: "1.2k", Favourite: true},
			{Name: "home-relay", Kind: "relay", Via: "local", Endpoint: "https://relay.example", Status: "idle"},
		}
	}, nil)
	m.goTab(tabNavis)
	out := strings.Join(m.bodyNavis(newFrame(100, 30, m.theme)), "\n")
	for _, want := range []string{"bastilli", "home-relay", "navi", "relay", "busy", "idle", "★", "10.0.0.51:8090"} {
		if !strings.Contains(out, want) {
			t.Errorf("navis tab missing %q:\n%s", want, out)
		}
	}
}

// TestNavisTabKeys pins the tab's own keys: arrows/jk walk the rows, `f`
// toggles the favourite, `r` invokes the refresh callback.
func TestNavisTabKeys(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	peers := []PeerRow{
		{Name: "a", Kind: "navi", Status: "idle"},
		{Name: "b", Kind: "navi", Status: "idle"},
	}
	refreshed := 0
	m.SetPeers(func() []PeerRow { return peers }, func() { refreshed++ })
	m.goTab(tabNavis)

	keyRunes(t, m, "j")
	if m.navisSel != 1 {
		t.Fatalf("after j navisSel = %d, want 1", m.navisSel)
	}
	keyRunes(t, m, "k")
	if m.navisSel != 0 {
		t.Fatalf("after k navisSel = %d, want 0", m.navisSel)
	}
	keyRunes(t, m, "f")
	if !m.peers[0].Favourite {
		t.Fatal("f did not toggle the favourite pin")
	}
	keyRunes(t, m, "r")
	if refreshed != 1 {
		t.Fatalf("refresh callback called %d times, want 1", refreshed)
	}
	_ = tea.KeyMsg{}
}
