package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/view"
	"github.com/flintwillow-software/opennavi/thought"
)

// The multi-peer hub model tests (NAVI-1046, ADR 0077): the model holds a FLEET
// of peer streams with one attached; the cross-navi tables merge every peer's
// page; an attach switch re-reads that peer's pages; and each peer's feed is
// tagged with its own name and cursor so one stream's sequence numbers never
// compare with another's.

// hubPeerStream is one fake navi in the fleet: its own surface and its own
// push mailbox (a portal.Mailbox with a Waker), so a test can push an event
// into one peer's feed and fold it with a PeerFeedMsg tagged with that peer.
type hubPeerStream struct {
	name  string
	surf  *recordingSurface
	feed  *portal.Mailbox
	enuqd []string
}

func newHubPeerStream(name string, types []object.Type, objs map[string]object.Object) *hubPeerStream {
	return &hubPeerStream{
		name: name,
		surf: &recordingSurface{types: types, objs: objs},
		feed: portal.NewMailbox(64),
	}
}

func (p *hubPeerStream) Objects() object.Surface   { return p.surf }
func (p *hubPeerStream) Feed() portal.Subscription { return p.feed }
func (p *hubPeerStream) Enqueue(prompt string, _ int, _ time.Time) error {
	p.enuqd = append(p.enuqd, prompt)
	return nil
}
func (p *hubPeerStream) Close() error { return nil }

// thoughtType is the minimal thought descriptor the model lists over.
func thoughtType() object.Type {
	return object.Type{
		Name:  "thought",
		Label: "Thought",
		Fields: []object.Field{
			{Name: "id", Kind: object.KindString, Label: "Id"},
			{Name: "prompt", Kind: object.KindString, Label: "Prompt"},
			{Name: "status", Kind: object.KindString, Label: "Status"},
			{Name: "priority", Kind: object.KindInt, Label: "Priority"},
			{Name: "foreground", Kind: object.KindBool, Label: "Foreground"},
		},
		Views: []object.View{{Kind: object.ViewChat, Detail: "transcript"}},
	}
}

func thoughtObj(id, prompt, status string, fg bool) object.Object {
	return object.Object{ID: id, Type: "thought", Fields: map[string]any{
		"id": id, "prompt": prompt, "status": status, "priority": 4, "foreground": fg,
		"created_at": time.Now().UTC(), "updated_at": time.Now().UTC(),
	}}
}

// fleetModel builds the model over TWO peers: bastilli (a busy navi with a
// running thought and a foreground conversation) and tutore (an idle navi with
// a pending thought and its own conversation).
func hubFleetModel(t *testing.T) (*tuiModel, *hubPeerStream, *hubPeerStream) {
	t.Helper()
	bastilli := newHubPeerStream("bastilli", []object.Type{thoughtType()}, map[string]object.Object{
		"b-run":  thoughtObj("b-run", "bastilli run", "running", true),
		"b-wait": thoughtObj("b-wait", "bastilli wait", "pending", false),
		"b-same": thoughtObj("b-same", "shared id on bastilli", "pending", false),
	})
	tutore := newHubPeerStream("tutore", []object.Type{thoughtType()}, map[string]object.Object{
		"t-run":  thoughtObj("t-run", "tutore run", "awaiting_input", true),
		"t-done": thoughtObj("t-done", "tutore done", "complete", false),
		"t-same": thoughtObj("t-same", "shared id on tutore", "pending", false),
	})
	m := NewModel(bastilli)
	m.theme = newThemeFor(false)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy", Queue: "1 running", QueueShort: "1/1", Favourite: true},
			{Name: "tutore", Kind: "navi", Via: "local", Status: "idle", Queue: "0/1", QueueShort: "0/1"},
		}
	}, nil)
	m.SetPeerStreams([]PeerStream{
		{Name: "bastilli", Status: "busy", Stream: bastilli},
		{Name: "tutore", Status: "idle", Stream: tutore},
	})
	_ = m.Init()
	m.refreshList()
	return m, bastilli, tutore
}

// TestHubFleetAttachesTheFirstPeer: with two fleet streams the model attaches
// one of them (the first reachable navi) and its focused queue is that peer's.
func TestHubFleetAttachesTheFirstPeer(t *testing.T) {
	m, _, _ := hubFleetModel(t)
	if m.AttachedPeer() != "bastilli" {
		t.Fatalf("attached peer = %q, want bastilli", m.AttachedPeer())
	}
	// The navi page for the attached peer is ITS page: the queue region shows
	// bastilli's rows only, never tutore's (ADR 0077 decision 1).
	m.openNavipage(PeerRow{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy"})
	m.refreshList()
	rows := m.list.Rows
	if len(rows) != 3 {
		t.Fatalf("navi page queue rows = %d, want bastilli's 3", len(rows))
	}
	for _, r := range rows {
		if strings.HasPrefix(r.ID, "t-") {
			t.Errorf("bastilli's navi page queue shows another peer's row %q", r.ID)
		}
	}
}

// TestHubQueueMergesEveryPeersPage: the queue tab is the cross-navi merge —
// every peer's loaded page in one table, each row tagged with its own navi
// column.
func TestHubQueueMergesEveryPeersPage(t *testing.T) {
	m, _, _ := hubFleetModel(t)
	// The attached peer's refresh merged the fleet rather than only bastilli's
	// page.
	got := map[string]string{}
	for _, r := range m.list.Rows {
		got[r.ID] = m.queueNaviOf(r.ID)
	}
	want := map[string]string{
		"b-run": "bastilli", "b-wait": "bastilli", "b-same": "bastilli",
		"t-run": "tutore", "t-done": "tutore", "t-same": "tutore",
	}
	for id, navi := range want {
		if got[id] != navi {
			t.Errorf("queue row %s navi = %q, want %q (all rows: %v)", id, got[id], navi, got)
		}
	}
	if len(m.list.Rows) != len(want) {
		t.Fatalf("merged queue rows = %d, want %d", len(m.list.Rows), len(want))
	}
}

// TestHubQueueNaviFilterSelectsOnePeer: `navi: tutore` narrows the merged
// queue to one peer, and the row's `n` enqueues on THAT peer's stream.
func TestHubQueueNaviFilterSelectsOnePeer(t *testing.T) {
	m, bastilli, tutore := hubFleetModel(t)
	m.filter.navi = "tutore"
	m.refreshList()
	if len(m.list.Rows) == 0 {
		t.Fatal("navi: tutore emptied the merged queue")
	}
	for _, r := range m.list.Rows {
		if m.queueNaviOf(r.ID) != "tutore" {
			t.Errorf("navi: tutore kept a %q row", m.queueNaviOf(r.ID))
		}
	}
	// `n` on a tutore row enqueues on tutore's stream, not the attached peer's.
	m.goTab(tabQueue)
	m.filter.navi = "tutore"
	m.refreshList()
	m.sel = 0
	keyRunes(t, m, "n")
	keyRunes(t, m, "do the thing")
	keyEnter(m)
	keyEnter(m)
	keyEnter(m)
	if len(tutore.enuqd) != 1 || len(bastilli.enuqd) != 0 {
		t.Errorf("enqueue went to bastilli=%v tutore=%v, want tutore only", bastilli.enuqd, tutore.enuqd)
	}
}

// TestHubChatsMergeAcrossNavis: the chats tab is the cross-navi view of the
// foreground conversations every peer's page carries, each with its navi.
func TestHubChatsMergeAcrossNavis(t *testing.T) {
	m, _, _ := hubFleetModel(t)
	rows := m.chatRows()
	if len(rows) != 2 {
		t.Fatalf("merged chats = %d rows, want 2 (one per peer)", len(rows))
	}
	byID := map[string]string{}
	for _, r := range rows {
		byID[r.ID] = r.Navi
	}
	if byID["b-run"] != "bastilli" || byID["t-run"] != "tutore" {
		t.Errorf("chat rows = %v, want b-run on bastilli and t-run on tutore", byID)
	}
	m.goTab(tabChats)
	out := strings.Join(m.bodyChats(newFrame(120, 30, m.theme)), "\n")
	for _, want := range []string{"bastilli", "tutore", "bastilli run", "tutore run"} {
		if !strings.Contains(out, want) {
			t.Errorf("chats table missing %q:\n%s", want, out)
		}
	}
}

// TestHubAttachPeerSwitchesTheFocusedScreen: opening a navi page attaches that
// peer — the focused queue becomes ITS page and its writes go to ITS stream.
func TestHubAttachPeerSwitchesTheFocusedScreen(t *testing.T) {
	m, bastilli, tutore := hubFleetModel(t)
	m.openNavipage(PeerRow{Name: "tutore", Kind: "navi", Via: "local", Status: "idle"})
	if m.AttachedPeer() != "tutore" {
		t.Fatalf("attached peer after opening tutore's page = %q, want tutore", m.AttachedPeer())
	}
	// The focused page is tutore's, not bastilli's.
	for _, r := range m.list.Rows {
		if strings.HasPrefix(r.ID, "b-") {
			t.Errorf("focused queue still shows bastilli's %q after attaching tutore", r.ID)
		}
	}
	// A steer on the attached peer lands on tutore's surface.
	if err := m.act("t-run", "pause", nil); err != nil {
		t.Fatalf("act: %v", err)
	}
	if len(tutore.surf.acted) != 1 || len(bastilli.surf.acted) != 0 {
		t.Errorf("write went to bastilli=%v tutore=%v, want tutore only", bastilli.surf.acted, tutore.surf.acted)
	}
}

// TestHubPeerFeedIsTaggedAndCursorPerPeer: a batch from one peer's feed is
// folded against THAT peer's cursor and its overlay is namespaced by the
// peer — the same thought id on two peers never shares a badge, and a
// duplicate range from one stream does not re-apply.
func TestHubPeerFeedIsTaggedAndCursorPerPeer(t *testing.T) {
	m, _, tutore := hubFleetModel(t)
	// Give both peers a thought named "same" (a shared id) so the namespace
	// is exercised: bastilli's `b-same` and tutore's `t-same` are distinct
	// already; push a status event for bastilli's row and check tutore's rock
	// stays.
	ev := portal.Event{Seq: 1, Category: portal.CategoryQueue, Kind: "started", ThoughtID: "b-wait"}
	m.applyPeerFeed(PeerFeedMsg{Peer: "bastilli", Evs: []portal.Event{ev}, Next: 2})
	if got := m.statusOf("b-wait"); got != "running" {
		t.Errorf("bastilli b-wait status after its peer feed = %q, want running", got)
	}
	// A duplicate delivery of the same range is a no-op (the per-peer cursor
	// advanced to 2).
	m.applyPeerFeed(PeerFeedMsg{Peer: "bastilli", Evs: []portal.Event{ev}, Next: 2})
	if st := m.peersByName["bastilli"].cursor; st != 2 {
		t.Errorf("bastilli cursor = %d, want 2", st)
	}
	// Tutore's own cursor is independent: a batch with Next 1 is applied.
	tev := portal.Event{Seq: 1, Category: portal.CategoryQueue, Kind: "completed", ThoughtID: "t-run"}
	m.applyPeerFeed(PeerFeedMsg{Peer: "tutore", Evs: []portal.Event{tev}, Next: 2})
	if m.peersByName["tutore"].cursor != 2 {
		t.Errorf("tutore cursor = %d, want 2 (independent of bastilli's)", m.peersByName["tutore"].cursor)
	}
	if st := m.peersByName["tutore"].Status; st != "idle" {
		t.Errorf("tutore status = %q, want idle", st)
	}
	if _ = tutore; len(tutore.surf.acted) != 0 {
		t.Errorf("a feed batch must not write to any surface")
	}
}

// TestHubPumpPeerTagsBatches: PumpPeer sends PeerFeedMsg tagged with the peer
// name (the one Pump goroutine per fleet member, ADR 0077 decision 1).
func TestHubPumpPeerTagsBatches(t *testing.T) {
	mb := portal.NewMailbox(16)
	mb.Push(portal.Event{Seq: 1, Category: portal.CategoryQueue, Kind: "started", ThoughtID: "x"})
	got := make(chan PeerFeedMsg, 1)
	feed := mb
	send := func(msg tea.Msg) {
		if pm, ok := msg.(PeerFeedMsg); ok {
			select {
			case got <- pm:
			default:
			}
		}
	}
	done := make(chan struct{})
	go func() {
		PumpPeer(t.Context(), "tutore", feed, send)
		close(done)
	}()
	select {
	case pm := <-got:
		if pm.Peer != "tutore" {
			t.Errorf("PeerFeedMsg.Peer = %q, want tutore", pm.Peer)
		}
		if len(pm.Evs) != 1 || pm.Evs[0].ThoughtID != "x" {
			t.Errorf("PeerFeedMsg.Evs = %+v, want the one event", pm.Evs)
		}
		if pm.Next != 2 {
			// The mailbox's Next is the cursor AFTER the batch (its
			// ReadAfter semantics), so one event at Seq 1 yields Next 2.
			t.Errorf("PeerFeedMsg.Next = %d, want 2", pm.Next)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PumpPeer did not send a tagged batch")
	}
}

// TestHubEmptyFleetOpensTheHubModel: with no peer streams the model still
// builds (the navis tab's empty state is the answer), and the fleet is empty.
func TestHubEmptyFleetOpensTheHubModel(t *testing.T) {
	m := NewEmptyHubModel(HubOptions{})
	_ = m.Init()
	if m.AttachedPeer() != "" {
		t.Errorf("attached peer = %q on an empty fleet, want empty", m.AttachedPeer())
	}
	m.goTab(tabNavis)
	out := strings.Join(m.bodyNavis(newFrame(100, 30, m.theme)), "\n")
	if !strings.Contains(out, "no peers") {
		t.Errorf("empty navis tab does not say the peer list is empty:\n%s", out)
	}
}

// TestHubNaviPageDownDrawsNotConnected: a navi page for a down peer draws the
// dashed `not connected` shape for its data regions rather than hiding them.
func TestHubNaviPageDownDrawsNotConnected(t *testing.T) {
	m, _, _ := hubFleetModel(t)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "bastilli", Kind: "navi", Via: "local", Status: "busy"},
			{Name: "tutore", Kind: "navi", Via: "local", Status: "down", Stale: true, LastSeen: time.Now().Add(-4 * time.Minute)},
		}
	}, nil)
	m.openNavipage(PeerRow{Name: "tutore", Kind: "navi", Via: "local", Status: "down"})
	m.naviRegion = int(naviRegionQueue)
	out := strings.Join(m.bodyNaviPage(newFrame(120, 30, m.theme)), "\n")
	if !strings.Contains(out, "not connected") {
		t.Errorf("a down navi's page does not draw `not connected`:\n%s", out)
	}
}

var _ = view.Hint
var _ = thought.ThoughtPending

// TestHubActionRoutesToTheRowsPeer: an action on a row of the merged queue
// reaches THAT peer's surface and no other (NAVI-1043). Rows from two peers in
// a row each hit their own peer.
func TestHubActionRoutesToTheRowsPeer(t *testing.T) {
	m, bastilli, tutore := hubFleetModel(t)
	m.goTab(tabQueue)
	m.refreshList()
	if len(m.list.Rows) == 0 {
		t.Fatal("merged queue empty")
	}
	// Pick one row from each peer and act on it.
	var bRow, tRow string
	for _, r := range m.list.Rows {
		switch m.queueNaviOf(r.ID) {
		case "bastilli":
			bRow = r.ID
		case "tutore":
			tRow = r.ID
		}
	}
	if bRow == "" || tRow == "" {
		t.Fatalf("merged queue missing a row from each peer: bastilli=%q tutore=%q", bRow, tRow)
	}
	if err := m.act(bRow, "pause", nil); err != nil {
		t.Fatalf("act on bastilli row: %v", err)
	}
	if err := m.act(tRow, "pause", nil); err != nil {
		t.Fatalf("act on tutore row: %v", err)
	}
	if len(bastilli.surf.acted) != 1 || !strings.Contains(bastilli.surf.acted[0], bRow) {
		t.Errorf("bastilli surface acted = %v, want exactly %q", bastilli.surf.acted, bRow)
	}
	if len(tutore.surf.acted) != 1 || !strings.Contains(tutore.surf.acted[0], tRow) {
		t.Errorf("tutore surface acted = %v, want exactly %q", tutore.surf.acted, tRow)
	}
}

// TestHubDownPeerRefusesCleanly: an action on a row of a down peer refuses
// with a message naming the peer and why, and writes to NO other peer
// (NAVI-1043).
func TestHubDownPeerRefusesCleanly(t *testing.T) {
	m, bastilli, tutore := hubFleetModel(t)
	m.goTab(tabQueue)
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "bastilli", Kind: "navi", Status: "busy"},
			{Name: "tutore", Kind: "navi", Status: "down", Stale: true, LastSeen: time.Now().Add(-4 * time.Minute)},
		}
	}, nil)
	m.loadPeers()
	m.peersByName["tutore"].Status = "down"
	m.refreshList()
	var tRow string
	for _, r := range m.list.Rows {
		if m.queueNaviOf(r.ID) == "tutore" {
			tRow = r.ID
		}
	}
	if tRow == "" {
		t.Fatal("no tutore row in the merged queue (stale rows must be kept)")
	}
	err := m.act(tRow, "pause", nil)
	if err == nil {
		t.Fatal("an action on a down peer's row must be refused")
	}
	if !strings.Contains(err.Error(), "tutore") {
		t.Errorf("refusal %q does not name the peer", err.Error())
	}
	if len(tutore.surf.acted) != 0 || len(bastilli.surf.acted) != 0 {
		t.Errorf("a refused write reached a surface: bastilli=%v tutore=%v", bastilli.surf.acted, tutore.surf.acted)
	}
}

// TestHubStaleRowKeptWithAge: a row from a disconnected peer stays in the
// merged queue, marked stale with its age (NAVI-1039), and its chat row stays
// too.
func TestHubStaleRowKeptWithAge(t *testing.T) {
	m, _, _ := hubFleetModel(t)
	now := time.Now()
	m.nowFn = func() time.Time { return now }
	m.SetPeers(func() []PeerRow {
		return []PeerRow{
			{Name: "bastilli", Kind: "navi", Status: "busy"},
			{Name: "tutore", Kind: "navi", Status: "down", Stale: true, LastSeen: now.Add(-4 * time.Minute)},
		}
	}, nil)
	m.loadPeers()
	m.peersByName["tutore"].Status = "down"
	m.peersByName["tutore"].updatedAt = now.Add(-4 * time.Minute)
	m.goTab(tabQueue)
	m.refreshList()
	rows := m.list.Rows
	found := false
	for _, r := range rows {
		if m.queueNaviOf(r.ID) == "tutore" {
			found = true
			if cell := m.naviCell(r.ID); !strings.Contains(cell, "4m") {
				t.Errorf("stale row navi cell = %q, want the age mark (4m)", cell)
			}
		}
	}
	if !found {
		t.Fatal("a disconnected peer's rows were dropped from the merged queue")
	}
	chats := m.chatRows()
	tc := false
	for _, c := range chats {
		if c.Navi == "tutore" {
			tc = true
			if !c.Stale {
				t.Errorf("a disconnected peer's chat row is not marked stale: %+v", c)
			}
		}
	}
	if !tc {
		t.Error("a disconnected peer's chat row vanished")
	}
}

// TestHubSinglePeerFleetIsTheOldView: with a one-entry fleet the queue rows are
// that peer's and carry its navi column — the degenerate fleet is the same
// model, not a second code path (NAVI-1039).
func TestHubSinglePeerFleetIsTheOldView(t *testing.T) {
	bastilli := newHubPeerStream("bastilli", []object.Type{thoughtType()}, map[string]object.Object{
		"b-run": thoughtObj("b-run", "run", "running", true),
	})
	m := NewModel(bastilli)
	m.theme = newThemeFor(false)
	m.SetPeers(func() []PeerRow { return []PeerRow{{Name: "bastilli", Kind: "navi", Status: "busy"}} }, nil)
	m.SetPeerStreams([]PeerStream{{Name: "bastilli", Status: "busy", Stream: bastilli}})
	_ = m.Init()
	m.refreshList()
	if m.AttachedPeer() != "bastilli" {
		t.Errorf("attached = %q, want bastilli", m.AttachedPeer())
	}
	if len(m.list.Rows) != 1 || m.queueNaviOf(m.list.Rows[0].ID) != "bastilli" {
		t.Errorf("single-peer queue = %v, want the one row on bastilli", m.list.Rows)
	}
}
