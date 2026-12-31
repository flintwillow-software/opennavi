package tui

import (
	"strings"
)

// The navis tab's filter (NAVI-748; UX doc §2): the same filter BAR as the
// queue table (`/` opens it, enter applies, esc cancels), with the peer
// vocabulary: `status:`, `kind:`, `via:`, `through:`, `name:`, and bare free
// text matched against the peer's name and endpoint.
//
// It is deliberately a SEPARATE type from queueFilter — the axes are peers,
// not thoughts — but it reuses the queue bar's editing state (m.filtering /
// m.filterInput) so there is one bar UI and one key handling, dispatched by
// the active screen on enter.

// navisFilter is the reader's active filter on the navis tab. The zero value
// is "no filter": every axis empty.
type navisFilter struct {
	// status is a lowercased status word (busy/idle/degraded/down/
	// unreachable) to keep; empty = all.
	status string
	// kind is "navi" or "relay"; empty = all.
	kind string
	// via is "local" or "relay:<name>" (matched as a prefix when it ends in
	// `:`); empty = all.
	via string
	// through is the tier boundary a row crossed (ADR 0075): a declared
	// upstream relay's name, or a forwarding relay's PeerID. Matched as a
	// substring, because a PeerID is long and an operator filters it by its
	// head; empty = all.
	through string
	// name is a substring of the peer's name; empty = all.
	name string
	// text is free text matched against the name and endpoint.
	text string
}

// active reports whether any axis is set — the condition for showing the
// filter indicator.
func (f navisFilter) active() bool {
	return f.status != "" || f.kind != "" || f.via != "" || f.through != "" || f.name != "" || f.text != ""
}

// clear resets every axis.
func (f *navisFilter) clear() { *f = navisFilter{} }

// matches reports whether a peer row passes the filter. Every set axis must
// pass (AND); matching is case-insensitive.
func (f navisFilter) matches(p PeerRow) bool {
	if f.status != "" && strings.ToLower(p.Status) != f.status {
		return false
	}
	if f.kind != "" && strings.ToLower(p.Kind) != f.kind {
		return false
	}
	if f.via != "" {
		v := strings.ToLower(p.Via)
		if strings.HasSuffix(f.via, ":") {
			if !strings.HasPrefix(v, f.via) {
				return false
			}
		} else if v != f.via {
			return false
		}
	}
	if f.through != "" && !strings.Contains(strings.ToLower(p.Through), f.through) {
		return false
	}
	if f.name != "" && !strings.Contains(strings.ToLower(p.Name), f.name) {
		return false
	}
	if f.text != "" {
		t := strings.ToLower(f.text)
		if !strings.Contains(strings.ToLower(p.Name), t) &&
			!strings.Contains(strings.ToLower(p.Endpoint), t) {
			return false
		}
	}
	return true
}

// apply returns the rows the filter keeps, preserving the peer list's order.
func (f navisFilter) apply(rows []PeerRow) []PeerRow {
	if !f.active() {
		return rows
	}
	out := make([]PeerRow, 0, len(rows))
	for _, p := range rows {
		if f.matches(p) {
			out = append(out, p)
		}
	}
	return out
}

// describe renders the filter for the header/empty state, so a reader can
// see why rows are missing.
func (f navisFilter) describe() string {
	var parts []string
	if f.status != "" {
		parts = append(parts, "status="+f.status)
	}
	if f.kind != "" {
		parts = append(parts, "kind="+f.kind)
	}
	if f.via != "" {
		parts = append(parts, "via="+f.via)
	}
	if f.through != "" {
		parts = append(parts, "through="+f.through)
	}
	if f.name != "" {
		parts = append(parts, "name="+f.name)
	}
	if f.text != "" {
		parts = append(parts, "text="+f.text)
	}
	return strings.Join(parts, " · ")
}

// parseNavisFilter reads the filter bar's text into a navis filter. Keys:
// status, kind, via, through, name; bare words are free text. An unknown key or a bad
// enum value returns an error message for the bar rather than silently
// dropping a term.
func parseNavisFilter(s string) (navisFilter, string) {
	var f navisFilter
	terms := strings.Fields(s)
	for i := 0; i < len(terms); i++ {
		term := terms[i]
		key, val, ok := strings.Cut(term, ":")
		if !ok {
			if f.text != "" {
				f.text += " "
			}
			f.text += strings.ToLower(term)
			continue
		}
		key = strings.ToLower(key)
		val = strings.ToLower(strings.TrimSpace(val))
		if val == "" && i+1 < len(terms) {
			// `status: down` (UX doc §2 writes the space after the colon): a
			// term that is only a key takes the next term as its value, so
			// both the compact `status:down` and the spaced form parse.
			i++
			val = strings.ToLower(terms[i])
		}
		switch key {
		case "status", "state":
			switch val {
			case "busy", "idle", "degraded", "down", "unreachable":
				f.status = val
			default:
				return f, "unknown status " + val
			}
		case "kind":
			switch val {
			case "navi", "relay":
				f.kind = val
			default:
				return f, "kind must be navi or relay (got " + val + ")"
			}
		case "via":
			if val == "" {
				return f, "via needs a value (local or relay:<name>)"
			}
			// `via: relay:home` splits on the first colon, so the value can
			// carry its own colon (`relay:home`).
			f.via = val
		case "through", "tier":
			if val == "" {
				return f, "through needs a value (an upstream relay name, or a forwarding relay's PeerID)"
			}
			f.through = val
		case "name", "peer":
			f.name = val
		default:
			return f, "unknown filter key " + key
		}
	}
	return f, ""
}
