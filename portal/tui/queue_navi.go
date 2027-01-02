package tui

import (
	"sort"
	"strings"
	"time"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal/view"
)

// The queue tab's CROSS-NAVI view (NAVI-750; UX doc §4 "Queue — every thought,
// every navi"): the thought table gains a **navi** column prepended, a `navi:`
// filter axis, one GLOBAL order across navis, and stale marking for a row whose
// peer is disconnected.
//
// The attached client talks to one navi's surface today, so every row's navi is
// the attached navi's label (or `local` when the transport supplied none) — the
// column and the filter are the same shape a multi-peer hub fills per row, so
// the table reads identically when more than one navi is attached.

// naviField is the synthetic leading column the queue table renders a row's
// navi in. Like outputField it is not a declared descriptor field: a thought
// does not carry "which navi it lives on" — the transport does.
const naviField = "navi"

// naviColumn is the synthetic leading column: the navi a row came from, so the
// page reads across navis (UX doc §4: "the navi column keeps which navi a row
// came from visible").
func naviColumn() view.Column {
	return view.Column{Field: naviField, Label: "navi", Kind: object.KindString}
}

// queueNaviName is the name the queue table's navi column shows: the attached
// navi's label when the transport supplied one, else `local`.
func (m *tuiModel) queueNaviName() string {
	if n := m.naviName(); n != "" {
		return n
	}
	return "local"
}

// queueNaviOf returns the navi a row belongs to: the row's own navi field when
// the cross-navi merge tagged it (fleetQueueRows sets it from the peer the row
// came from), else the attached navi (the single-stream shape).
func (m *tuiModel) queueNaviOf(id string) string {
	if o, ok := m.items[id]; ok {
		if n := stringField(o, naviField); n != "" {
			return n
		}
	}
	return m.queueNaviName()
}

// queuePeersDown reports whether the named navi's fleet row says it is
// disconnected, and the last-seen time when known — the same reading the chats
// tab uses, so a disconnected navi's queue rows are kept stale the same way.
func (m *tuiModel) queuePeersDown(name string) (bool, time.Time) {
	for _, p := range m.peers {
		if p.Name == name {
			down := p.Status == "down" || p.Status == "unreachable" || p.Status == ""
			return down, p.LastSeen
		}
	}
	return false, time.Time{}
}

// withNaviColumn prepends the synthetic navi column to the descriptor-resolved
// columns when the list is the thought queue (the cross-navi table the UX doc
// describes). It is prepended AFTER the empty-column prune (its cells come from
// the transport, not the page) and BEFORE sizing, so it takes its width like
// any other column; the layout keeps it on the narrow prune (it is the first
// column, never a trailing one).
func (m *tuiModel) withNaviColumn(cols []view.Column) []view.Column {
	t, ok := m.currentType()
	if !ok || t.Name != objectThought {
		return cols
	}
	for _, c := range cols {
		if c.Field == naviField {
			return cols
		}
	}
	out := make([]view.Column, 0, len(cols)+1)
	out = append(out, naviColumn())
	return append(out, cols...)
}

// naviCell is the navi column's value for a row: the navi's name, marked stale
// when the peer is down (UX doc §4: a row from a disconnected peer is kept
// stale rather than vanishing). The stale mark carries the age when the hub
// knows it.
func (m *tuiModel) naviCell(id string) string {
	name := m.queueNaviOf(id)
	down, lastSeen := m.queuePeersDown(name)
	if !down {
		return name
	}
	if lastSeen.IsZero() {
		return name + " ·stale"
	}
	return name + " ·" + shortAge(m.nowNow().Sub(lastSeen))
}

// queueNaviFilterMatches reports whether a row's navi passes the `navi:` filter
// axis. The match is a case-insensitive substring, so `navi: bast` selects a
// navi named `bastilli`.
func (m *tuiModel) queueNaviFilterMatches(id, want string) bool {
	want = strings.ToLower(strings.TrimSpace(want))
	if want == "" {
		return true
	}
	return strings.Contains(strings.ToLower(m.queueNaviOf(id)), want)
}

// globalOrder orders the queue rows for the cross-navi table (UX doc §4): ONE
// order across navis — navi name first, then the same client-side key the
// queue uses (status group, then priority/created/updated/status) — rather
// than each navi's own derived rank (ADR 0055), which does not compare across
// navis. With one navi attached the navi key is constant and the order is the
// queue's own; with several it keeps each navi's rows grouped and ordered
// rather than interleaved.
func (m *tuiModel) globalOrder(objs []object.Object) []object.Object {
	key := m.sortBy
	if key == sortDefault {
		// The cross-navi table's DEFAULT order is a client-side key, not the
		// surface's own (per-navi) order: status group, then priority.
		key = sortPriority
	}
	ordered := sortRows(objs, key, m.statusOf)
	if len(ordered) < 2 {
		return ordered
	}
	out := append([]object.Object(nil), ordered...)
	sort.SliceStable(out, func(i, j int) bool {
		return strings.ToLower(m.queueNaviOf(out[i].ID)) < strings.ToLower(m.queueNaviOf(out[j].ID))
	})
	return out
}
