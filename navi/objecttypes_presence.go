package navi

import (
	"github.com/flintwillow-software/opennavi/object"
)

// ── presence ─────────────────────────────────────────────────────────────

// presenceType is the navi's OWN presence as a read-only object (NAVI-954,
// ADR 0060 decision 7): the navi's principal reference, the scopes it
// publishes to, the addresses it is reachable at, and when its presence was
// last asserted. It is a singleton — a navi has exactly one presence, whose
// id is its own reference (`navi:<name>`) — projected through the ordinary
// object surface so a portal renders "this navi exists" with the generic
// toolkit (ADR 0017 decisions 2-3; ADR 0038 decision 2).
//
// Decision 7 is why this is its own type and its own gate: "a principal can
// see that a navi exists but not what it offers" must be a GRANT, not a
// hard-coded rule. So the type is addressable only at `navi/<n>/presence`,
// which grants `read:presence`, distinct from `navi/<n>/types/*` and
// `navi/<n>/tools/*`. The pathless carve-out in the loader
// (isPathlessType) is what keeps `types/*` from reaching it — without it a
// grant on `types/*` would cover presence, because every registered type is
// otherwise addressable at `types/<name>`.
//
// Every field is ReadOnly and the type declares no actions: presence is a
// fact the transport maintains, not a control surface, and reading it creates
// no capability beyond the read gate (the peer_state NAVI-594 and
// service_declaration NAVI-947 precedent).
//
// Unlike peer_state (opt-in when a peer transport is declared) the presence
// type is ALWAYS registered: every navi has a presence — "can a principal see
// that this navi exists" is exactly the question decision 7 makes a grant. A
// navi with no peer transport still serves the row (its own ref, empty scopes
// and addresses, zero last-seen); it puts no peer network on the surface,
// because no host is built.
func presenceType() object.Type {
	return object.Type{
		Name:  TypePresence,
		Label: "Presence",
		ID:    "ref",
		Fields: []object.Field{
			{Name: "ref", Label: "Reference", Kind: object.KindString, Section: "identity", ReadOnly: true},
			{Name: "scopes", Label: "Published scopes", Kind: object.KindList, ItemKind: object.KindString,
				Section: "discovery", ReadOnly: true},
			{Name: "addrs", Label: "Addresses", Kind: object.KindList, ItemKind: object.KindString,
				Section: "reachability", ReadOnly: true},
			// A TIME kind, so a portal ticks the age rather than rendering a
			// frozen string (the peer_state last_seen precedent, NAVI-594).
			{Name: "last_seen", Label: "Last seen", Kind: object.KindTime, Section: "presence", ReadOnly: true},
		},
		Views: []object.View{
			// A list hint, so the singleton is reachable on its own (the type
			// switcher offers only a type with a list view and columns).
			{Kind: object.ViewList, Name: "presence", Label: "Presence",
				Columns: []string{"ref", "scopes", "addrs", "last_seen"}},
			{Kind: object.ViewDetail, Label: "Presence"},
		},
	}
}

// presenceProvider serves the navi's single presence row. It reads the
// navi's own presence LAZILY at request time (the navi's ownPresence), never
// captured at registration: builtinTypes runs inside New, while the peer host
// and link run only after serve. RAM is the source of truth, so a navi with
// no datastore still serves it. It is read-only.
type presenceProvider struct{ n *Navi }

func (p presenceProvider) List(q object.Query) ([]object.Object, string, error) {
	objs := filterObjects(p.rows(), q.Filter)
	start, end := pageWindow(len(objs), q)
	return objs[start:end], nextCursor(end, len(objs)), nil
}

func (p presenceProvider) Get(id string) (object.Object, error) {
	for _, o := range p.rows() {
		if o.ID == id {
			return o, nil
		}
	}
	return object.Object{}, object.ErrNotFound
}

func (p presenceProvider) Detail(string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

// rows projects the singleton presence row: the navi's own reference, its
// published scopes, its listening addresses, and when it last published an
// assertion (zero when it never has).
func (p presenceProvider) rows() []object.Object {
	if p.n == nil {
		return nil
	}
	own := p.n.ownPresence()
	scopes := own.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	addrs := own.Addrs
	if addrs == nil {
		addrs = []string{}
	}
	return []object.Object{{
		Type: TypePresence,
		ID:   own.Ref,
		Fields: map[string]any{
			"ref":       own.Ref,
			"scopes":    scopes,
			"addrs":     addrs,
			"last_seen": own.LastSeen,
		},
	}}
}

// isPathlessType reports whether an exposed type has NO `navi/<n>/types/<name>`
// path of its own — the carve-out ADR 0060 decision 7 requires.
//
// The presence type is the one such type: it is addressable only at
// `navi/<n>/presence` (which grants `read:presence`), never at
// `navi/<n>/types/presence`. Without the carve-out, registering the type would
// make `types/presence` a valid resource — so a grant on `navi/<n>/types/*`
// would cover presence, and decision 7's "visibility is a grant, not a
// hard-coded rule" would be false in the one place it matters.
func isPathlessType(name string) bool {
	return name == TypePresence
}
