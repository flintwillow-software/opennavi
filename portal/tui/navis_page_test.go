package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// keyEsq sends esc.
func keyEsq(m *tuiModel) { _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc}) }

// navisFleetModel builds a model on the navis tab with a mixed fleet: a busy
// favourite navi, a down navi, a relay-discovered navi, and a relay.
func navisFleetModel(t *testing.T) *tuiModel {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "bastilli", Kind: "navi", Via: "local", Endpoint: "http://10.0.0.51:8090",
				Status: "busy", Queue: "2 running · 3 pending", QueueShort: "2/3", Memory: "41%", MemNotes: "1.2k", Favourite: true},
			{Name: "tutore", Kind: "navi", Via: "local", Endpoint: "http://10.0.0.52:8090", Status: "down"},
			{Name: "keeper", Kind: "navi", Via: "relay:home", Endpoint: "keeper.tail:8090", Status: "idle",
				Queue: "0/0", QueueShort: "0/0", Memory: "12%", MemNotes: "380"},
			{Name: "home-relay", Kind: "relay", Via: "local", Endpoint: "relay.flintwillow.software",
				Status: "idle", Scopes: "team/alpha"},
		}
	}, nil)
	m.goTab(tabNavis)
	return m
}

// TestNavisTableColumnsAndRelayScopes pins the table's columns (peer, kind,
// status, queue, memory, mem, via, endpoint) and that a relay row shows its
// scopes instead of queue/memory.
func TestNavisTableColumnsAndRelayScopes(t *testing.T) {
	m := navisFleetModel(t)
	out := strings.Join(m.bodyNavis(newFrame(140, 30, m.theme)), "\n")
	for _, want := range []string{"peer", "kind", "status", "queue", "memory", "mem", "via", "endpoint",
		"bastilli", "2/3", "41%", "1.2k", "relay:home", "home-relay", "team/alpha"} {
		if !strings.Contains(out, want) {
			t.Errorf("navis table missing %q:\n%s", want, out)
		}
	}
	// The relay row carries scopes and `—` for the fields it has none of.
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "home-relay") {
			if !strings.Contains(line, "team/alpha") || !strings.Contains(line, "—") {
				t.Errorf("relay row does not show its scopes / `—`: %q", line)
			}
			if strings.Contains(line, "41%") {
				t.Errorf("relay row carries a navi's stats: %q", line)
			}
		}
	}
}

// TestNavisFilterGrammar pins the `/` filter syntax on the navis tab:
// status:, kind:, via:, name:, and free text against name and endpoint.
func TestNavisFilterGrammar(t *testing.T) {
	f, errMsg := parseNavisFilter("status: down kind: navi via: local name: tut")
	if errMsg != "" {
		t.Fatalf("parseNavisFilter error: %s", errMsg)
	}
	if !f.active() {
		t.Fatal("filter with four axes reported inactive")
	}
	if got := f.describe(); !strings.Contains(got, "status=down") || !strings.Contains(got, "kind=navi") ||
		!strings.Contains(got, "via=local") || !strings.Contains(got, "name=tut") {
		t.Errorf("describe = %q", got)
	}
	if _, msg := parseNavisFilter("kind: bogus"); msg == "" {
		t.Error("bad kind was accepted")
	}
	if _, msg := parseNavisFilter("status: onfire"); msg == "" {
		t.Error("bad status was accepted")
	}
	if _, msg := parseNavisFilter("nope: x"); msg == "" {
		t.Error("unknown key was accepted")
	}
	// `via: relay:home` keeps the whole value after the first colon.
	f, errMsg = parseNavisFilter("via: relay:home")
	if errMsg != "" {
		t.Fatalf("via relay:home: %s", errMsg)
	}
	if f.via != "relay:home" {
		t.Errorf("via = %q, want relay:home", f.via)
	}
	// Free text matches the endpoint as well as the name.
	tf, _ := parseNavisFilter("tail:8090")
	if tf.active() {
		t.Errorf("`tail:8090` parsed as a key:value filter (%q), want free text", tf.describe())
	}
	ff, msg := parseNavisFilter("8090")
	if msg != "" {
		t.Fatalf("free text: %s", msg)
	}
	if !ff.matches(PeerRow{Name: "keeper", Endpoint: "keeper.tail:8090"}) {
		t.Error("free text should match the endpoint")
	}
	if ff.matches(PeerRow{Name: "other", Endpoint: "other.tail:9000"}) {
		t.Error("free text matched an unrelated row")
	}
}

// TestNavisFilterBarAppliesAndClears: `/` opens the bar, typing + enter
// applies the filter (emptying the table to matches only), esc clears it.
func TestNavisFilterBarAppliesAndClears(t *testing.T) {
	m := navisFleetModel(t)
	if len(m.navisRows()) != 4 {
		t.Fatalf("precondition: %d rows", len(m.navisRows()))
	}
	keyRunes(t, m, "/")
	if !m.filtering {
		t.Fatal("/ did not open the filter bar")
	}
	keyRunes(t, m, "kind: relay")
	keyEnter(m)
	if m.filtering {
		t.Fatal("enter did not close the filter bar")
	}
	rows := m.navisRows()
	if len(rows) != 1 || rows[0].Name != "home-relay" {
		t.Fatalf("kind: relay kept %+v, want just home-relay", rows)
	}
	view := m.View()
	if !strings.Contains(view, "home-relay") || strings.Contains(view, "bastilli") {
		t.Errorf("filtered view wrong:\n%s", view)
	}
	// esc with an active filter clears it.
	keyEsq(m)
	if m.navisFilter.active() {
		t.Error("esc did not clear the filter")
	}
	if len(m.navisRows()) != 4 {
		t.Errorf("after clear: %d rows, want 4", len(m.navisRows()))
	}
}

// TestNavisFilterEmptyNamesTheFilter: a filter that empties the table says
// which filter emptied it rather than pretending there are no peers.
func TestNavisFilterEmptyNamesTheFilter(t *testing.T) {
	m := navisFleetModel(t)
	m.filtering = true
	m.filterInput = "name: zzz"
	keyEnter(m)
	out := strings.Join(m.bodyNavis(newFrame(120, 30, m.theme)), "\n")
	if !strings.Contains(out, "no match for") || !strings.Contains(out, "name=zzz") {
		t.Errorf("empty filtered table does not name the filter:\n%s", out)
	}
}

// TestNavisEnterOpensNaviPage: `enter` on a navis row pushes the navi page for
// that peer and keeps the navis tab marked; esc returns to navis.
func TestNavisEnterOpensNaviPage(t *testing.T) {
	m := navisFleetModel(t)
	keyRunes(t, m, "j") // bastilli -> tutore
	keyEnter(m)
	if m.mode != ModeNaviPage {
		t.Fatalf("enter on a navis row opened mode %q, want navipage", m.mode)
	}
	if m.naviPage.Name != "tutore" {
		t.Errorf("navi page shows %q, want tutore", m.naviPage.Name)
	}
	if got := m.activeTab(); got != tabNavis {
		t.Errorf("tab bar marks %d, want navis", got)
	}
	keyEsq(m)
	if m.mode != ModeNavis {
		t.Errorf("esc returned to %q, want navis", m.mode)
	}
}

// TestNavisCopyConnectCommand: `c` copies the connect command for a navi peer
// (through the installed clipper) and refuses honestly for a relay.
func TestNavisCopyConnectCommand(t *testing.T) {
	m := navisFleetModel(t)
	var copied string
	m.SetClipper(func(s string) { copied = s })
	keyRunes(t, m, "c")
	if copied != "opennavi portal tui --peer bastilli" {
		t.Errorf("copied %q, want the portal tui --peer command", copied)
	}
	// Move to the relay row (last) and press c: nothing copied, status says why.
	for i := 0; i < 3; i++ {
		keyRunes(t, m, "j")
	}
	copied = ""
	keyRunes(t, m, "c")
	if copied != "" {
		t.Errorf("relay row copied %q, want nothing", copied)
	}
	if !strings.Contains(m.status, "relay") {
		t.Errorf("relay copy status = %q, want an explanation", m.status)
	}
}

// TestNaviPageFourRegions: the pushed page draws the four regions stacked (dag,
// running, queue, config) and its own title line.
func TestNaviPageFourRegions(t *testing.T) {
	m := navisFleetModel(t)
	m.goTab(tabNavis)
	keyEnter(m) // bastilli
	out := strings.Join(m.bodyNaviPage(newFrame(120, 40, m.theme)), "\n")
	for _, want := range []string{"bastilli · busy", "dag", "running", "queue", "config"} {
		if !strings.Contains(out, want) {
			t.Errorf("navi page missing %q:\n%s", want, out)
		}
	}
}

// TestNaviPageDownDrawsDashedNotConnected: a down navi draws every data region
// as a dashed `not connected` box (with the age when known) rather than hiding
// them.
func TestNaviPageDownDrawsDashedNotConnected(t *testing.T) {
	m := navisFleetModel(t)
	now := time.Date(2026, 12, 23, 12, 10, 0, 0, time.UTC)
	m.nowFn = func() time.Time { return now }
	// tutore is down, with its last-known stats cached from 4 minutes ago.
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "tutore", Kind: "navi", Via: "local", Status: "down",
				Stale: true, LastSeen: now.Add(-4 * time.Minute), Queue: "0/0"},
		}
	}, nil)
	m.naviPage = PeerRow{Name: "tutore", Kind: "navi", Via: "local", Status: "down"}
	m.mode = ModeNaviPage
	out := strings.Join(m.bodyNaviPage(newFrame(120, 40, m.theme)), "\n")
	if !strings.Contains(out, "not connected") {
		t.Errorf("down page does not say not connected:\n%s", out)
	}
	if !strings.Contains(out, "last seen 4m") {
		t.Errorf("down page does not show the age:\n%s", out)
	}
	if !strings.Contains(out, "┄") {
		t.Errorf("down page does not draw the dashed box:\n%s", out)
	}
	for _, region := range []string{"dag", "running", "queue", "config"} {
		if !strings.Contains(out, region) {
			t.Errorf("down page hid the %q region label:\n%s", region, out)
		}
	}
}

// TestNaviPageRegionsFocusAndSteer: tab moves focus between regions; focusing
// the running region offers the steer box for an active thought and typing
// steers it.
func TestNaviPageRegionsFocusAndSteer(t *testing.T) {
	q := newQueue(t)
	s := &multiSurface{q: q}
	m := newMultiModel(t, q, s)
	if err := q.Enqueue(th("r1", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	m.refreshList()
	m.trackRunning("r1")
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy"}}
	}, nil)
	m.goTab(tabNavis)
	keyEnter(m)
	if m.mode != ModeNaviPage {
		t.Fatalf("mode = %q", m.mode)
	}
	if naviRegion(m.naviRegion) != naviRegionDAG {
		t.Fatalf("navi page opened on region %d, want dag", m.naviRegion)
	}
	// tab -> running
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if naviRegion(m.naviRegion) != naviRegionRunning {
		t.Fatalf("tab moved to region %d, want running", m.naviRegion)
	}
	resize(m, 120, 40)
	view := m.View()
	if !strings.Contains(view, "steer ›") {
		t.Errorf("running region focused shows no steer box:\n%s", view)
	}
	// Typing enters the steer box and enter steers the running thought.
	_ = steerLog()
	keyRunes(t, m, "hurry up")
	keyEnter(m)
	got := steerLog()
	if len(got) != 1 || got[0] != "r1|hurry up" {
		t.Errorf("steer log = %v, want [r1|hurry up]", got)
	}
	// Blur the steer box (the send cleared the buffer, so one esc blurs), then
	// tab walks the regions: running -> queue -> config -> dag (wraps).
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.inputFocused {
		t.Fatal("input still focused after esc")
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if naviRegion(m.naviRegion) != naviRegionQueue {
		t.Errorf("tab moved to %d, want queue", m.naviRegion)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if naviRegion(m.naviRegion) != naviRegionConfig {
		t.Errorf("tab moved to %d, want config", m.naviRegion)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyTab})
	if naviRegion(m.naviRegion) != naviRegionDAG {
		t.Errorf("tab did not wrap to dag (got %d)", m.naviRegion)
	}
}

// TestNaviPageNoSteerBoxForFinishedThought: a finished thought is readable in
// the running region but offers no steer box (ADR 0049 decision 3).
func TestNaviPageNoSteerBoxForFinishedThought(t *testing.T) {
	m := navisFleetModel(t)
	m.naviRegion = int(naviRegionRunning)
	m.mode = ModeNaviPage
	m.naviPage = PeerRow{Name: "bastilli", Kind: "navi", Status: "busy"}
	m.currentID = ""
	if m.naviRunningSteerable() {
		t.Error("a model with no steerable thought reports steerable")
	}
	view := m.View()
	if strings.Contains(view, "steer ›") {
		t.Errorf("finished/absent thought has a steer box:\n%s", view)
	}
}

// TestNaviPageEnqueueKeyStartsFlow: `n` on the navi page starts the staged
// enqueue flow (prompt → priority → defer).
func TestNaviPageEnqueueKeyStartsFlow(t *testing.T) {
	m := navisFleetModel(t)
	m.mode = ModeNaviPage
	m.naviPage = PeerRow{Name: "bastilli", Kind: "navi", Status: "busy"}
	keyRunes(t, m, "n")
	if m.mode != ModeInput {
		t.Fatalf("n moved to mode %q, want the enqueue input", m.mode)
	}
	if m.stage != 0 {
		t.Errorf("enqueue stage = %d, want 0", m.stage)
	}
}

// TestNavisRefreshAndFilterKeepSelectionInRange: filtering to fewer rows
// clamps the cursor so enter/c/f never act on a stale index.
func TestNavisFilterClampsSelection(t *testing.T) {
	m := navisFleetModel(t)
	for i := 0; i < 3; i++ {
		keyRunes(t, m, "j")
	}
	if m.navisSel != 3 {
		t.Fatalf("precondition: navisSel = %d", m.navisSel)
	}
	m.filtering = true
	m.filterInput = "kind: relay"
	keyEnter(m)
	if rows := m.navisRows(); len(rows) != 1 {
		t.Fatalf("filter kept %d rows", len(rows))
	}
	// Rendering clamps the selection.
	_ = m.bodyNavis(newFrame(120, 30, m.theme))
	if m.navisSel != 0 {
		t.Errorf("navisSel = %d after filtering to one row, want 0", m.navisSel)
	}
}

// TestNavisQuitWorks: `q` on the navis tab quits (the tab dispatches to its own
// handler before the shared keymap switch, so the handler must answer quit).
func TestNavisQuitWorks(t *testing.T) {
	m := navisFleetModel(t)
	if quit := m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}); !quit {
		t.Error("`q` did not quit from the navis tab")
	}
}

// TestNaviPageEnterOnDAGNodeOpensConversation: in the DAG region, enter on the
// selected node opens that thought's conversation as a pushed page (keeping
// the navi page's origin tab marked).
func TestNaviPageEnterOnDAGNodeOpensConversation(t *testing.T) {
	m := newGoldenModel(t)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy"}}
	}, nil)
	m.goTab(tabNavis)
	keyEnter(m)
	resize(m, 120, 40)
	m.refreshList()
	m.trackRunning("")
	grid := m.gridFor()
	if grid == nil || len(grid.ids) == 0 {
		t.Fatal("precondition: no chain grid on the page")
	}
	want, _ := m.chainSelected(grid)
	keyEnter(m)
	if m.mode != ModeLive {
		t.Fatalf("enter on a DAG node opened mode %q, want the pushed conversation", m.mode)
	}
	if m.liveID != want {
		t.Errorf("opened %q, want the selected node %q", m.liveID, want)
	}
	if got := m.activeTab(); got != tabNavis {
		t.Errorf("tab bar marks %d after opening from the navi page, want navis", got)
	}
}
