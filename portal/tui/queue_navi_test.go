package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/object"
)

// queueNaviModel builds a model on the queue tab with the attached navi
// labelled `bastilli` and two thoughts.
func queueNaviModel(t *testing.T) *tuiModel {
	t.Helper()
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	m.naviLabel = "bastilli"
	if err := q.Enqueue(th("q1", 2)); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(th("q2", 4)); err != nil {
		t.Fatal(err)
	}
	drain(m)
	m.refreshList()
	showList(m)
	resize(m, 140, 30)
	return m
}

// TestQueueNaviColumnIsPrepended: the thought queue table gains a **navi**
// column as its FIRST column (UX doc §4), carrying the attached navi's name.
func TestQueueNaviColumnIsPrepended(t *testing.T) {
	m := queueNaviModel(t)
	view := m.View()
	lines := strings.Split(view, "\n")
	var header string
	for _, l := range lines {
		if strings.Contains(l, "navi") && strings.Contains(l, "Prompt") {
			header = l
			break
		}
	}
	if header == "" {
		t.Fatalf("queue header has no navi column:\n%s", view)
	}
	// navi comes before Id in the header.
	if strings.Index(header, "navi") > strings.Index(header, "Id") {
		t.Errorf("navi column is not first: %q", header)
	}
	// And the rows carry the navi name.
	for _, r := range []string{"q1", "q2"} {
		found := false
		for _, l := range lines {
			if strings.Contains(l, "bastilli") && strings.Contains(l, r) {
				found = true
			}
		}
		if !found {
			t.Errorf("row %s has no navi cell:\n%s", r, view)
		}
	}
}

// TestQueueNaviColumnFallsBackToLocal: with no navi label (an unattached
// transport) the navi cell reads `local` rather than blank.
func TestQueueNaviColumnFallsBackToLocal(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	if err := q.Enqueue(th("x1", 4)); err != nil {
		t.Fatal(err)
	}
	drain(m)
	m.refreshList()
	showList(m)
	resize(m, 120, 30)
	if !strings.Contains(m.View(), "local") {
		t.Errorf("navi column is blank without a label:\n%s", m.View())
	}
}

// TestQueueFilterNaviAxis: `navi:` joins the queue filter grammar alongside
// status:/prio:/free text, and a non-matching navi empties the table naming
// the filter.
func TestQueueFilterNaviAxis(t *testing.T) {
	f, msg := parseFilter("navi: bast status: pending")
	if msg != "" {
		t.Fatalf("parseFilter: %s", msg)
	}
	if f.navi != "bast" {
		t.Errorf("navi axis = %q, want bast", f.navi)
	}
	if !strings.Contains(f.describe(), "navi=bast") {
		t.Errorf("describe = %q, want navi=bast", f.describe())
	}
	if !f.active() {
		t.Error("navi filter reported inactive")
	}

	m := queueNaviModel(t)
	if n := len(m.list.Rows); n != 2 {
		t.Fatalf("precondition: %d rows", n)
	}
	// Filter to the attached navi: rows pass.
	m.filter.navi = "bast"
	m.refreshList()
	if n := len(m.list.Rows); n != 2 {
		t.Errorf("navi:bast kept %d rows, want 2", n)
	}
	// Filter to a navi that is not here: no rows, and the empty state names
	// the filter.
	m.filter.navi = "elsewhere"
	m.refreshList()
	if n := len(m.list.Rows); n != 0 {
		t.Errorf("navi:elsewhere kept %d rows, want 0", n)
	}
	view := m.View()
	if !strings.Contains(view, "no match for") || !strings.Contains(view, "navi=elsewhere") {
		t.Errorf("empty filtered queue does not name the filter:\n%s", view)
	}
}

// TestQueueGlobalOrderAcrossNavis: the cross-navi order is ONE client-side
// order — navi first, then the queue's own key (status group, then priority) —
// so rows are grouped by navi rather than interleaved by each navi's own
// derived rank (ADR 0055).
func TestQueueGlobalOrderAcrossNavis(t *testing.T) {
	m := queueNaviModel(t)
	mk := func(id, status string, prio int) object.Object {
		return object.Object{Type: "thought", ID: id, Fields: map[string]any{
			"id": id, "status": status, "priority": prio,
			"created_at": time.Now(), "updated_at": time.Now(),
		}}
	}
	objs := []object.Object{mk("a", "pending", 4), mk("b", "running", 9), mk("c", "pending", 1)}
	got := m.globalOrder(objs)
	// One navi: the order is the queue's own (running first, then priority).
	if got[0].ID != "b" {
		t.Errorf("global order put %q first, want the running thought b", got[0].ID)
	}
	if len(got) != 3 {
		t.Fatalf("globalOrder returned %d objects, want 3", len(got))
	}
}

// TestQueueStaleRowsKeptForDisconnectedPeer: a row whose peer is down is kept
// and marked stale in the navi cell (with the age when known) rather than
// vanishing.
func TestQueueStaleRowsKeptForDisconnectedPeer(t *testing.T) {
	m := queueNaviModel(t)
	now := time.Date(2026, 12, 23, 12, 10, 0, 0, time.UTC)
	m.nowFn = func() time.Time { return now }
	m.SetPeers(func() []PeerRow {
		return []PeerRow{{Name: "bastilli", Kind: "navi", Status: "down", Stale: true,
			LastSeen: now.Add(-4 * time.Minute)}}
	}, nil)
	m.refreshList()
	if n := len(m.list.Rows); n != 2 {
		t.Errorf("disconnected peer dropped rows: %d left", n)
	}
	view := m.View()
	if !strings.Contains(view, "bastilli ·4m") {
		t.Errorf("stale navi cell missing the age mark:\n%s", view)
	}
	if !strings.Contains(view, "q1") {
		t.Errorf("stale row vanished:\n%s", view)
	}
}

// TestQueueNEnqueuesOnSelectedRowsNavi: `n` on the queue table enqueues on the
// selected row's navi — the prompt names it and the confirmation says so.
func TestQueueNEnqueuesOnSelectedRowsNavi(t *testing.T) {
	m := queueNaviModel(t)
	keyRunes(t, m, "n")
	if m.mode != ModeInput {
		t.Fatalf("n opened mode %q, want the enqueue input", m.mode)
	}
	if m.enqNavi != "bastilli" {
		t.Errorf("enqNavi = %q, want bastilli (the selected row's navi)", m.enqNavi)
	}
	if !strings.Contains(m.View(), "new on bastilli ›") {
		t.Errorf("enqueue prompt does not name the navi:\n%s", m.View())
	}
	keyRunes(t, m, "do the thing")
	keyEnter(m)
	keyEnter(m) // default priority
	keyEnter(m) // due now
	if !strings.Contains(m.status, "on bastilli") {
		t.Errorf("enqueue status does not name the navi: %q", m.status)
	}
}
