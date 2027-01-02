package tui

import (
	"context"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
)

// This file is the hub's peer-transport seam (NAVI-1041, ADR 0077):
//
//   - PeerStream is ONE navi peer's open stream — the peer label plus the same
//     portal.Stream the single-nav model was built over.
//   - SetPeerStreams installs the fleet; AttachPeer makes one peer the
//     ATTACHED peer, the one the focused peer-scoped screen reads and writes
//     through.
//   - The model keeps a per-peer PAGE (types, objects, badges) and a per-peer
//     FEED CURSOR, so a batch from one peer's stream is never compared with
//     another's sequence numbers, and the cross-navi tables (chats, queue) are
//     a client-side merge of every fleet member's loaded page.
//
// A model built by NewModel(tr) over ONE stream is the degenerate one-entry
// fleet: the stream is attached as the peer named by the caller (or "local"),
// so the existing single-stream tests keep working unchanged.

// PeerStream is one navi peer's open stream (ADR 0077 decision 1). It is
// defined here, in the package that consumes it: portal/tui does not import
// hub, and the hub fills a PeerStream from hub.PeerState.Stream.
type PeerStream struct {
	// Name is the peer label — the same string every screen prints and the
	// peer list declares.
	Name string
	// Status is the peer's honest status word when the stream was handed over
	// (busy / idle / degraded); empty when unknown.
	Status string
	// Stream is the peer's portal.Stream: its object surface, observation
	// feed, and control. Nil is refused.
	Stream Transport
}

// peerState is one fleet member's page and live overlay: what the model has
// loaded from that peer's stream and what its feed has said since.
type peerState struct {
	Name   string
	Status string
	stream Transport
	feed   portal.Subscription
	cursor int

	// types/typeIdx/typesErr mirror the attached-peer fields for this peer so
	// an attach switch does not lose the descriptors of the other peers.
	types    []object.Type
	typeIdx  int
	typesErr error
	// items is the objects this peer's last list page carried, keyed by id.
	items map[string]object.Object
	// loaded records that the peer's page was read at least once.
	loaded bool
	// updatedAt is when the peer was last heard from (its fleet row's
	// LastSeen), so a stale chat row shows its age.
	updatedAt time.Time
}

// peerKey namespaces an object id by the peer it came from: two navis may
// carry a thought with the same id (a test fixture does; so can a navi
// restored from a backup), and the cross-navi tables must keep them apart.
func peerKey(peer, id string) string { return peer + "\x00" + id }

// splitPeerKey reverses peerKey. A key with no separator is a bare id (the
// attached peer's, from the single-stream shape).
func splitPeerKey(key string) (peer, id string) {
	if i := strings.IndexByte(key, 0); i >= 0 {
		return key[:i], key[i+1:]
	}
	return "", key
}

// SetPeerStreams installs the fleet the model reads: every navi peer's open
// stream (ADR 0077 decision 1). The first reachable navi becomes the attached
// peer when none is attached yet; a peer already attached by name keeps it.
// It is how the hub runtime binds the fleet — one PeerStream per navi the hub
// holds a stream for — without portal/tui importing hub.
func (m *tuiModel) SetPeerStreams(peers []PeerStream) {
	existing := make(map[string]peerState, len(m.peersByName))
	for _, p := range m.peersByName {
		existing[p.Name] = *p
	}
	fleet := make([]*peerState, 0, len(peers))
	byName := make(map[string]*peerState, len(peers))
	for _, ps := range peers {
		if ps.Stream == nil || ps.Name == "" {
			continue
		}
		st := &peerState{
			Name:   ps.Name,
			Status: ps.Status,
			stream: ps.Stream,
			feed:   ps.Stream.Feed(),
			items:  make(map[string]object.Object),
		}
		for _, row := range m.peers {
			if row.Name == ps.Name {
				st.updatedAt = row.LastSeen
				if st.Status == "" {
					st.Status = row.Status
				}
				break
			}
		}
		if old, ok := existing[ps.Name]; ok {
			// Keep what was already loaded for this peer and its cursor: a
			// re-bound stream (a hub re-dial) resumes where it stopped.
			st.types = old.types
			st.typeIdx = old.typeIdx
			st.typesErr = old.typesErr
			st.items = old.items
			st.cursor = old.cursor
			st.loaded = old.loaded
			st.updatedAt = old.updatedAt
		}
		fleet = append(fleet, st)
		byName[ps.Name] = st
	}
	// A peer the hub no longer holds a stream for (it went down, or the
	// manager dropped it) is kept in the fleet as a DOWN peer with its loaded
	// page — its rows stay, marked stale, rather than vanishing from the
	// cross-navi tables (UX doc §3/§4).
	for _, old := range m.peerOrder {
		if _, ok := byName[old.Name]; ok {
			continue
		}
		if old.stream == nil || old.Name == "local" {
			// The single-stream constructor's placeholder peer is not a fleet
			// member to keep: replacing the fleet replaces it.
			continue
		}
		down := *old
		down.stream = nil
		down.feed = nil
		down.Status = "down"
		fleet = append(fleet, &down)
		byName[down.Name] = &down
	}
	m.peersByName = byName
	m.peerOrder = fleet

	// Keep the attached peer when it is still in the fleet; otherwise attach
	// the first reachable navi (else the first peer).
	if cur, ok := m.peersByName[m.attached]; ok {
		m.attachState(cur)
		return
	}
	m.attached = ""
	var pick *peerState
	for _, st := range fleet {
		if st.Status == "busy" || st.Status == "idle" || st.Status == "degraded" {
			pick = st
			break
		}
	}
	if pick == nil && len(fleet) > 0 {
		pick = fleet[0]
	}
	if pick != nil {
		m.attached = pick.Name
		m.attachState(pick)
	} else {
		m.attachState(nil)
	}
}

// AttachPeer makes name the ATTACHED peer — the one the focused peer-scoped
// screen (queue list, DAG, conversation, navi page, every write) reads and
// writes through (ADR 0077 decision 1). It re-reads that peer's pages through
// its own surface and re-derives the tracked thought, exactly as a fresh start
// would, while the other peers' loaded pages stay in the merge. An unknown
// name is a no-op that reports why.
func (m *tuiModel) AttachPeer(name string) bool {
	if name == "" || name == m.attached {
		return false
	}
	st, ok := m.peersByName[name]
	if !ok {
		m.status = "no stream for peer " + name
		return false
	}
	m.attached = name
	m.attachState(st)
	// The attached peer's surface is the one the single-peer model read: re-read
	// its descriptors and page so the focused screen shows ITS queue, not the
	// previous peer's.
	m.types = nil
	m.typesErr = nil
	m.naviConfig = nil
	m.configLoaded = false
	m.configMissing = false
	m.configErr = nil
	m.loadTypes()
	m.refreshList()
	m.trackRunning("")
	return true
}

// AttachedPeer reports the attached peer's name ("" when the fleet is empty).
func (m *tuiModel) AttachedPeer() string { return m.attached }

// attachState points the model's attached-peer fields (transport, feed,
// objects) at one peer's stream. A nil state clears them.
func (m *tuiModel) attachState(st *peerState) {
	if st == nil {
		m.transport = nil
		m.feed = nil
		m.objects = nil
		return
	}
	m.transport = st.stream
	m.feed = st.feed
	m.objects = st.stream.Objects()
	// The single-stream constructor's default peer is "local" only as an
	// internal key: the footer's label stays whatever the caller set (the
	// single-stream tests leave it empty or set it themselves). A named hub
	// peer's label IS its name.
	if st.Name != "local" {
		m.naviLabel = st.Name
	}
}

// attachedState returns the attached peer's state, or nil when none is
// attached (a model over no peer at all).
func (m *tuiModel) attachedState() *peerState {
	if m.attached == "" {
		return nil
	}
	return m.peersByName[m.attached]
}

// fleet returns the fleet in peer order.
func (m *tuiModel) fleet() []*peerState {
	if len(m.peerOrder) > 0 {
		return m.peerOrder
	}
	if m.attached == "" {
		return nil
	}
	// A model built over one stream by NewModel: the single peer is the fleet.
	return []*peerState{m.peersByName[m.attached]}
}

// currentFleetStreams returns the fleet as PeerStreams, for appending a
// newly-attached peer (SetPeerStreams takes the whole fleet).
func (m *tuiModel) currentFleetStreams() []PeerStream {
	out := make([]PeerStream, 0, len(m.peerOrder)+1)
	for _, st := range m.peerOrder {
		out = append(out, PeerStream{Name: st.Name, Status: st.Status, Stream: st.stream})
	}
	return out
}

// fleetNames returns the fleet's peer names in fleet order.
func (m *tuiModel) fleetNames() []string {
	out := make([]string, 0, len(m.peerOrder))
	for _, st := range m.peerOrder {
		out = append(out, st.Name)
	}
	return out
}

// PeerFeedMsg delivers one drained mailbox batch from ONE peer's feed to the
// model (ADR 0077 decision 1: "each fleet member's feed is pumped separately
// and tagged"). Peer names which stream the batch came from; Next is that
// stream's cursor. The model keeps a per-peer cursor and folds only events
// past it, so a duplicate range from one stream never re-applies.
type PeerFeedMsg struct {
	Peer string
	Evs  []portal.Event
	Next int
	Lost bool
}

// PumpPeer drives one peer's feed into a Bubble Tea program, tagging each
// batch with the peer name (ADR 0077 decision 1). It is Pump with the peer tag
// on the message: one Pump goroutine per fleet stream, one program.
func PumpPeer(ctx context.Context, peer string, feed portal.Subscription, send func(tea.Msg)) {
	cursor := 0
	for {
		wake := notifyChan(feed)
		evs, next, lost := feed.ReadAfter(cursor)
		if next > cursor {
			cursor = next
		}
		if len(evs) > 0 || lost {
			select {
			case <-ctx.Done():
				return
			default:
				send(PeerFeedMsg{Peer: peer, Evs: evs, Next: cursor, Lost: lost})
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

// applyPeerFeed folds a tagged batch from one peer's stream. The events are
// attributed to that peer: the badge/transcript namespace is keyed by
// (peer, id) and the peer's page is re-read when an unknown thought arrives —
// all through the same code an attached peer's batch runs, with the peer
// selected for the duration.
func (m *tuiModel) applyPeerFeed(msg PeerFeedMsg) {
	st, ok := m.peersByName[msg.Peer]
	if !ok {
		return
	}
	// Events at or before this peer's cursor were already applied.
	evs := unseen(msg.Evs, st.cursor)
	if len(msg.Evs) > 0 && len(evs) == 0 {
		msg.Lost = false
	}
	if msg.Next > st.cursor {
		st.cursor = msg.Next
	}
	if len(evs) == 0 && !msg.Lost {
		return
	}
	prev := m.attached
	m.attached = msg.Peer
	m.attachState(st)
	m.applyFeed(feedMsg{evs: evs, next: st.cursor, lost: msg.Lost})
	if prev != msg.Peer {
		m.attached = prev
		m.attachState(m.attachedState())
	}
}

// fleetQueueRows returns the cross-navi queue rows: every peer's loaded page
// merged, each row tagged with the peer it came from (UX doc §4: the navi
// column keeps which navi a row came from visible). A peer's page is loaded
// the first time it is asked for (lazily, through its own surface).
func (m *tuiModel) fleetQueueRows(t object.Type) []object.Object {
	var out []object.Object
	seen := map[string]bool{}
	for _, st := range m.fleet() {
		objs := m.peerPage(st, t)
		for _, o := range objs {
			key := peerKey(st.Name, o.ID)
			if seen[key] {
				continue
			}
			seen[key] = true
			// The row carries its provenance in a synthetic field so the
			// table's navi column and filter read it without a second lookup.
			o.Fields[naviField] = st.Name
			out = append(out, o)
		}
	}
	return out
}

// peerPage returns a peer's loaded thought page, reading it through that
// peer's own surface the first time. A peer that is down/unreachable answers
// with what was loaded before (its last known rows) — never dropped.
func (m *tuiModel) peerPage(st *peerState, t object.Type) []object.Object {
	if st.loaded {
		out := make([]object.Object, 0, len(st.items))
		for _, o := range st.items {
			out = append(out, o)
		}
		return out
	}
	if st.stream == nil {
		return nil
	}
	objs, _, err := st.stream.Objects().List(t.Name, object.Query{Limit: listPage})
	if err != nil {
		// The peer's page is not readable now; the hub's projection still
		// shows the peer, and its last-known rows stay.
		return nil
	}
	if st.items == nil {
		st.items = make(map[string]object.Object)
	}
	for _, o := range objs {
		st.items[o.ID] = o
	}
	st.loaded = true
	out := make([]object.Object, 0, len(objs))
	out = append(out, objs...)
	return out
}

// fleetChats returns the chats rows across every fleet peer: the foreground
// thoughts each peer's page carries, tagged with that peer, pinned-first then
// newest-activity-first (UX doc §3).
func (m *tuiModel) fleetChats(t object.Type) []chatRow {
	var rows []chatRow
	now := m.nowNow()
	for _, st := range m.fleet() {
		objs := m.peerPage(st, t)
		for _, o := range objs {
			if !isForeground(o) {
				continue
			}
			key := peerKey(st.Name, o.ID)
			row := chatRow{
				ID:       o.ID,
				Navi:     st.Name,
				Title:    sanitizeLine(stringField(o, "prompt")),
				Status:   m.statusOfKey(key, o),
				Pinned:   m.chatPins[o.ID],
				Stale:    !peerUp(st.Status),
				LastSeen: st.updatedAt,
			}
			if row.Title == "" {
				row.Title = o.ID
			}
			if b, ok := m.badges[key]; ok && !b.at.IsZero() {
				row.sortTime = b.at
			} else {
				row.sortTime = timeField(o, "updated_at")
			}
			if !row.sortTime.IsZero() {
				row.Age = shortAge(now.Sub(row.sortTime))
				row.hasActivity = true
			} else {
				row.Age = "—"
			}
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Pinned != rows[j].Pinned {
			return rows[i].Pinned
		}
		return rows[i].sortTime.After(rows[j].sortTime)
	})
	return rows
}

// peerUp reports whether a status word means the peer is reachable.
func peerUp(status string) bool {
	switch status {
	case "busy", "idle", "degraded":
		return true
	}
	return false
}

// statusOfKey reads an object's status: the (peer, id) live overlay first,
// else the object's declared field. A row from a fleet page carries its own
// object, so the field is read from it directly.
func (m *tuiModel) statusOfKey(key string, o object.Object) string {
	if b, ok := m.badges[key]; ok && b.status != "" {
		return b.status
	}
	return stringField(o, "status")
}

// peerForNavi maps a navi-column value (a peer label) to its fleet state.
func (m *tuiModel) peerForNavi(name string) *peerState {
	if st, ok := m.peersByName[name]; ok {
		return st
	}
	return nil
}

// findTypeIn types searches a descriptor slice by name.
func findTypeIn(types []object.Type, name string) (object.Type, bool) {
	for _, t := range types {
		if t.Name == name {
			return t, true
		}
	}
	return object.Type{}, false
}

// withPeerColumn is the queue table's navi column value for a merged row: the
// row's synthetic navi field (set by fleetQueueRows) when present, else the
// attached peer (the single-stream shape).
func (m *tuiModel) rowNaviName(o object.Object) string {
	if n := stringField(o, naviField); n != "" {
		return n
	}
	return m.queueNaviName()
}

// rangePeerPage returns every loaded object of one peer, keyed by id.
func (m *tuiModel) rangePeerPage(peer string) []object.Object {
	st := m.peerForNavi(peer)
	if st == nil {
		return nil
	}
	out := make([]object.Object, 0, len(st.items))
	for _, o := range st.items {
		out = append(out, o)
	}
	return out
}
