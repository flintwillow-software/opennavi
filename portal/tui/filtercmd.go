package tui

import (
	"strconv"
	"strings"
)

// The queue page's `:` command bar (NAVI-597): SUGAR over the toggle
// vocabulary, not new capability. The toggles (NAVI-592) are the vocabulary;
// this bar parses a small predicate language into the SAME `queueFilter`, so
// the two are interchangeable views of one filter state — same `query()`, same
// client-side matchers, same `describe()` — rather than two code paths.
//
// The syntax is ONLY what the object surface can express (ADR 0038 decision 4;
// `navi/types.go` `filterObjects`/`objectMatches` implements equality and
// `$in` and nothing else):
//
//	field=value              equality
//	field in (a, b)          $in (a set of values)
//
// The fields are the toggle vocabulary's axes: `status` (an enum), `model`,
// `priority` (an int), `navi` and `text`. Anything the surface cannot express
// — `>=`, `!=`, a substring operator, a negation, a free word — is a SYNTAX
// ERROR on the bar, never a silent no-op: a filter that quietly drops half
// its terms is the same defect class as one that is invisible (NAVI-592).
//
// It deliberately does NOT extend the parser into operators Query.Filter does
// not implement: a query that needs a new operator is an object-surface change
// (ADR 0017), not a TUI change.

// parseFilterCommand reads the `:` bar's text into a queueFilter — the same
// filter the toggles produce. It returns a message for a syntax error.
//
// Grammar (whitespace-separated predicates, all ANDed):
//
//	predicate := field "=" value | field "in" "(" value ("," value)* ")"
//	value     := a bare token, or a double-quoted string (for spaces)
//
// The empty string is the empty filter (clears / shows everything), the same
// as toggling every axis off.
func parseFilterCommand(s string) (queueFilter, string) {
	var f queueFilter
	p := &cmdParser{src: s}
	for {
		p.skipSpace()
		if p.eof() {
			break
		}
		field, err := p.ident()
		if err != "" {
			return f, err
		}
		p.skipSpace()
		switch {
		case p.peek() == '=':
			p.next()
			val, err := p.value()
			if err != "" {
				return f, err
			}
			if err := applyEquality(&f, field, val); err != "" {
				return f, err
			}
		case p.keyword("in"):
			p.skipSpace()
			if p.peek() != '(' {
				return f, "expected ( after " + field + " in"
			}
			p.next()
			var vals []string
			for {
				p.skipSpace()
				v, err := p.value()
				if err != "" {
					return f, err
				}
				vals = append(vals, v)
				p.skipSpace()
				switch p.peek() {
				case ',':
					p.next()
					continue
				case ')':
					p.next()
				default:
					return f, "expected , or ) in the " + field + " list"
				}
				break
			}
			if err := applyIn(&f, field, vals); err != "" {
				return f, err
			}
		default:
			return f, "expected = or `in` after " + field
		}
		// Predicates are separated by whitespace; a stray glued token (no
		// space between one predicate and the next) is a syntax error rather
		// than being silently swallowed.
		if !p.eof() && !p.atSpace() {
			return f, "expected whitespace after predicate"
		}
	}
	return f, ""
}

// applyEquality sets one ANDed equality predicate on the filter — the same
// state a toggle produces for a single value.
func applyEquality(f *queueFilter, field, val string) string {
	switch field {
	case "status", "state":
		v := strings.ToLower(val)
		if !knownStatus(v) {
			return "unknown status " + val
		}
		f.statuses = map[string]bool{v: true}
	case "model":
		f.model = val
	case "priority", "prio", "p":
		n, err := strconv.Atoi(strings.TrimSpace(val))
		if err != nil || n < 0 {
			return "bad priority " + val + " (a number, e.g. priority=4)"
		}
		// `priority=4` is an equality — the toggle vocabulary's single-value
		// priority state. A range (`>=`, `1-3`) is NOT expressible by the
		// surface's Filter, so it is a syntax error here, not a silent range.
		f.priorityMin, f.priorityMax = n, n
	case "navi":
		f.navi = val
	case "text", "prompt":
		f.text = val
	default:
		return "unknown field " + field
	}
	return ""
}

// applyIn sets one ANDed `field in (a, b)` predicate. For `status` it is the
// multi-select set the toggles produce (a `$in`); for the other axes it is a
// set of values — the same `$in` shape — though the toggles treat those axes
// as single-valued, so a set of one is the toggle's state and a set of many is
// the `$in` the surface expresses.
func applyIn(f *queueFilter, field string, vals []string) string {
	switch field {
	case "status", "state":
		set := map[string]bool{}
		for _, v := range vals {
			v = strings.ToLower(v)
			if !knownStatus(v) {
				return "unknown status " + v
			}
			set[v] = true
		}
		if len(set) == 0 {
			return "empty status list"
		}
		if len(set) == 1 {
			// One value is an equality, not a $in — the toggle's state.
			for v := range set {
				f.statuses = map[string]bool{v: true}
			}
			return ""
		}
		f.statuses = set
	case "model":
		if len(vals) != 1 {
			return "model takes a single value"
		}
		f.model = vals[0]
	case "priority", "prio", "p":
		if len(vals) > 1 {
			// A priority SET is a `$in` the surface can express; map it to
			// the filter's single-value equality only when one value, else
			// refuse — the toggles have no priority-set state.
			return "priority does not take a list"
		}
		return applyEquality(f, field, vals[0])
	case "navi":
		if len(vals) != 1 {
			return "navi takes a single value"
		}
		f.navi = vals[0]
	case "text", "prompt":
		if len(vals) != 1 {
			return "text takes a single value"
		}
		f.text = vals[0]
	default:
		return "unknown field " + field
	}
	return ""
}

// cmdParser is a tiny scanner over the command bar's text: identifiers,
// values (bare or double-quoted), parentheses and commas, with whitespace
// between.
type cmdParser struct {
	src string
	i   int
}

func (p *cmdParser) eof() bool { return p.i >= len(p.src) }
func (p *cmdParser) peek() byte {
	if p.eof() {
		return 0
	}
	return p.src[p.i]
}
func (p *cmdParser) next()         { p.i++ }
func (p *cmdParser) atSpace() bool { return p.peek() == ' ' || p.peek() == '\t' }
func (p *cmdParser) skipSpace() {
	for !p.eof() && p.atSpace() {
		p.i++
	}
}

// ident reads a field name: letters, digits and underscores.
func (p *cmdParser) ident() (string, string) {
	start := p.i
	for !p.eof() {
		c := p.peek()
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
			p.i++
			continue
		}
		break
	}
	if p.i == start {
		return "", "expected a field name"
	}
	return strings.ToLower(p.src[start:p.i]), ""
}

// keyword consumes the word if it is the next token (on a word boundary).
func (p *cmdParser) keyword(w string) bool {
	if !strings.HasPrefix(p.src[p.i:], w) {
		return false
	}
	rest := p.src[p.i+len(w):]
	if rest == "" || rest[0] == ' ' || rest[0] == '\t' || rest[0] == '(' {
		p.i += len(w)
		return true
	}
	return false
}

// value reads one predicate value: a double-quoted string (which may hold
// spaces) or a bare token (anything up to whitespace, `,` or `)`).
func (p *cmdParser) value() (string, string) {
	if p.eof() {
		return "", "expected a value"
	}
	if p.peek() == '"' {
		p.i++
		var b strings.Builder
		for !p.eof() && p.peek() != '"' {
			// A backslash escapes a quote or a backslash, so a value holding a
			// quote round-trips (`quoteCmdValue` writes the escape).
			if p.peek() == '\\' && p.i+1 < len(p.src) {
				p.i++
			}
			b.WriteByte(p.peek())
			p.i++
		}
		if p.eof() {
			return "", "unterminated quoted value"
		}
		p.i++ // closing quote
		return b.String(), ""
	}
	start := p.i
	for !p.eof() {
		c := p.peek()
		if c == ' ' || c == '\t' || c == ',' || c == ')' {
			break
		}
		p.i++
	}
	if p.i == start {
		return "", "expected a value"
	}
	return p.src[start:p.i], ""
}

// commandText renders the current filter state as the command language — the
// reverse of parseFilterCommand, so the `:` bar opens seeded with the toggle
// state and the two stay interchangeable views of ONE filter state.
//
// Every axis round-trips: `status in (a, b)` / `status=a`, `model=…`,
// `priority=N`, `navi=…`, `text="…"` (quoted when it holds a space).
func (f queueFilter) commandText() string {
	var parts []string
	if s := f.statusList(); len(s) == 1 {
		parts = append(parts, "status="+s[0])
	} else if len(s) > 1 {
		parts = append(parts, "status in ("+strings.Join(s, ", ")+")")
	}
	if m := strings.TrimSpace(f.model); m != "" {
		parts = append(parts, "model="+quoteCmdValue(m))
	}
	if f.priorityMin > 0 && f.priorityMin == f.priorityMax {
		parts = append(parts, "priority="+strconv.Itoa(f.priorityMin))
	}
	if n := strings.TrimSpace(f.navi); n != "" {
		parts = append(parts, "navi="+quoteCmdValue(n))
	}
	if t := strings.TrimSpace(f.text); t != "" {
		parts = append(parts, "text="+quoteCmdValue(t))
	}
	return strings.Join(parts, " ")
}

// quoteCmdValue quotes a value only when it holds whitespace or a comma (a
// bare token is left plain, so the common command reads naturally).
func quoteCmdValue(v string) string {
	if strings.ContainsAny(v, " \t,") || strings.ContainsAny(v, "()") {
		return `"` + strings.ReplaceAll(v, `"`, `\"`) + `"`
	}
	return v
}

// applyFilterCommand parses the `:` bar's predicate line into the SAME filter
// the toggles produce and refreshes the page. A syntax error is reported on the
// status line and leaves the previous filter in force — never a silent no-op,
// never half a query.
func (m *tuiModel) applyFilterCommand() {
	f, errMsg := parseFilterCommand(m.commandInput)
	if errMsg != "" {
		m.status = "filter command: " + errMsg
		return
	}
	m.filter = f
	m.sel = 0
	m.refreshList()
	if m.filter.active() {
		m.status = "filtered: " + m.filter.describe()
	} else {
		m.status = "filter cleared"
	}
}
