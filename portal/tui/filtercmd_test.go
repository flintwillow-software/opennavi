package tui

import (
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/object"
)

// TestFilterCommandEqualityAndIn: the `:` bar's two predicates — `field=value`
// (equality) and `field in (a, b)` ($in) — parse into a queueFilter, the same
// filter state the toggles produce.
func TestFilterCommandEqualityAndIn(t *testing.T) {
	f, msg := parseFilterCommand("status=pending")
	if msg != "" {
		t.Fatalf("status=pending: %s", msg)
	}
	if got := f.statusList(); !reflect.DeepEqual(got, []string{"pending"}) {
		t.Errorf("status=pending -> %v, want [pending]", got)
	}

	f, msg = parseFilterCommand("status in (running, pending)")
	if msg != "" {
		t.Fatalf("status in: %s", msg)
	}
	// The set is the toggle state's set; the canonical vocabulary order makes
	// it order-independent.
	if got := f.statusList(); !reflect.DeepEqual(got, []string{"pending", "running"}) {
		t.Errorf("status in -> %v, want [pending running]", got)
	}
	// The query it produces is the surface's $in (the same as two toggles).
	q := f.query(10)
	if _, ok := q.Filter["status"].(map[string]any)["$in"]; !ok {
		t.Errorf("status in did not produce a $in filter: %v", q.Filter)
	}

	f, msg = parseFilterCommand("model=qwen/test priority=4 navi=bastilli text=\"foo bar\"")
	if msg != "" {
		t.Fatalf("combined: %s", msg)
	}
	if f.model != "qwen/test" || f.priorityMin != 4 || f.priorityMax != 4 || f.navi != "bastilli" || f.text != "foo bar" {
		t.Errorf("combined filter = %+v", f)
	}
}

// TestFilterCommandIdenticalToToggles: the parsed predicate set is IDENTICAL
// to what the toggle UI produces — same query, same describe — so the two are
// interchangeable views of one filter state.
func TestFilterCommandIdenticalToToggles(t *testing.T) {
	// Toggle-built: two statuses toggled on, model set, priority exact.
	byToggle := queueFilter{}
	byToggle.toggleStatus("pending")
	byToggle.toggleStatus("running")
	byToggle.model = "m1"
	byToggle.priorityMin, byToggle.priorityMax = 2, 2

	byCmd, msg := parseFilterCommand("status in (pending, running) model=m1 priority=2")
	if msg != "" {
		t.Fatalf("command: %s", msg)
	}
	if !reflect.DeepEqual(byToggle.query(50), byCmd.query(50)) {
		t.Errorf("queries differ:\n toggle: %+v\n command: %+v", byToggle.query(50), byCmd.query(50))
	}
	if byToggle.describe() != byCmd.describe() {
		t.Errorf("describes differ: %q vs %q", byToggle.describe(), byCmd.describe())
	}
}

// TestFilterCommandSyntaxErrors: anything the surface cannot express is a
// syntax error — never a silent no-op, never half a query.
func TestFilterCommandSyntaxErrors(t *testing.T) {
	bad := []string{
		"status>=pending",           // a range operator the surface does not implement
		"status!=pending",           // negation
		"status:pending",            // the `/` syntax is not the `:` syntax
		"bogus=1",                   // unknown field
		"status=onfire",             // unknown enum value
		"priority=abc",              // not a number
		"priority in (1,2)",         // a priority set the toggles have no state for
		"status in (pending janky)", // missing comma
		"status in (pending, onfire)",
		"model",                 // missing = / in
		"model=",                // missing value
		"status in ()",          // empty list
		"free word",             // a bare word is not a predicate (unlike `/`)
		"model=foo status",      // trailing incomplete predicate
		"status=pending status", // second incomplete
		"text=\"unterminated",   // unterminated quote
	}
	for _, in := range bad {
		if _, msg := parseFilterCommand(in); msg == "" {
			t.Errorf("parseFilterCommand(%q) accepted; want a syntax error", in)
		}
	}
}

// TestFilterCommandEmptyIsEmptyFilter: an empty line is the empty filter (the
// same as clearing the toggles).
func TestFilterCommandEmptyIsEmptyFilter(t *testing.T) {
	f, msg := parseFilterCommand("   ")
	if msg != "" {
		t.Fatalf("empty command: %s", msg)
	}
	if f.active() {
		t.Errorf("empty command produced an active filter: %+v", f)
	}
}

// TestFilterCommandRoundTrip: the toggle state renders to the command language
// and parses back to the same filter, so the `:` bar can seed from the state.
func TestFilterCommandRoundTrip(t *testing.T) {
	f := queueFilter{}
	f.toggleStatus("pending")
	f.toggleStatus("complete")
	f.model = "m1"
	f.priorityMin, f.priorityMax = 3, 3
	f.navi = "bastilli"
	f.text = "two words"
	text := f.commandText()
	back, msg := parseFilterCommand(text)
	if msg != "" {
		t.Fatalf("round trip %q: %s", text, msg)
	}
	if !reflect.DeepEqual(f.query(20), back.query(20)) || f.describe() != back.describe() {
		t.Errorf("round trip changed the filter:\n want %q\n got  %q (from %q)", f.describe(), back.describe(), text)
	}
}

// TestCommandBarOpensAppliesCancels: `:` on the queue tab opens the command
// bar; typing a predicate and enter applies it to the filter state (and to the
// surface query); esc cancels without changing it; a syntax error leaves the
// previous filter and reports on the status line.
func TestCommandBarOpensAppliesCancels(t *testing.T) {
	now := time.Now()
	objs := []object.Object{
		obj("a", "pending", 1, "m1", "alpha", now),
		obj("b", "running", 2, "m2", "beta", now),
	}
	m, sf := newFilterModel(t, objs)
	keyRunes(t, m, ":")
	if !m.commanding {
		t.Fatal("`:` did not open the command bar")
	}
	if m.filtering {
		t.Fatal("`:` opened the `/` filter bar instead of the command bar")
	}
	keyRunes(t, m, "status=running")
	keyEnter(m)
	if m.commanding {
		t.Fatal("enter did not close the command bar")
	}
	if !m.filter.statuses["running"] {
		t.Errorf("filter after status=running = %+v", m.filter)
	}
	if sf.lastQ.Filter["status"] != "running" {
		t.Errorf("surface filter = %#v, want status=running", sf.lastQ.Filter)
	}
	if got := rowIDs(m); len(got) != 1 || got[0] != "b" {
		t.Errorf("rows after status=running = %v, want [b]", got)
	}

	// A syntax error reports and leaves the filter in force.
	keyRunes(t, m, ":")
	keyRunes(t, m, "status>=pending")
	keyEnter(m)
	if !strings.Contains(m.status, "filter command:") {
		t.Errorf("syntax error status = %q", m.status)
	}
	if !m.filter.statuses["running"] {
		t.Errorf("a syntax error changed the filter: %+v", m.filter)
	}

	// esc cancels without applying.
	keyRunes(t, m, ":")
	keyRunes(t, m, "model=x")
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.commanding {
		t.Error("esc did not cancel the command bar")
	}
	if m.filter.model != "" {
		t.Errorf("esc applied the command anyway: %+v", m.filter)
	}
}

// TestCommandBarSeedsFromToggleState: opening `:` seeds the line with the
// current filter state in the command language, so the command EDITS the
// toggle state rather than replacing it blind.
func TestCommandBarSeedsFromToggleState(t *testing.T) {
	m := queueNaviModel(t)
	m.goTab(tabQueue)
	m.filter.toggleStatus("pending")
	m.filter.model = "m1"
	keyRunes(t, m, ":")
	if m.commandInput == "" {
		t.Fatal("command bar opened empty despite an active filter")
	}
	if !strings.Contains(m.commandInput, "status=pending") || !strings.Contains(m.commandInput, "model=m1") {
		t.Errorf("command bar seeded with %q", m.commandInput)
	}
}

// TestCommandBarOwnsKeyboard: while the command bar is open a printable rune
// is text — `?` does not open help, a digit does not switch tabs.
func TestCommandBarOwnsKeyboard(t *testing.T) {
	m := queueNaviModel(t)
	m.goTab(tabQueue)
	keyRunes(t, m, ":")
	keyRunes(t, m, "?2")
	if m.helpOpen {
		t.Error("`?` opened help while the command bar was open")
	}
	if m.mode != ModeList {
		t.Errorf("a digit switched tabs while the command bar was open: mode %q", m.mode)
	}
	if !strings.Contains(m.commandInput, "?2") {
		t.Errorf("the runes were not typed into the command bar: %q", m.commandInput)
	}
}

// TestCommandBarHelpOverlay: while the command bar owns the keyboard, `?` is
// text; after enter the help overlay advertises the `:` binding.
func TestCommandBarHelpAdvertisesColon(t *testing.T) {
	m := queueNaviModel(t)
	m.goTab(tabQueue)
	groups := m.keyMapFor().FullHelp()
	found := false
	for _, g := range groups {
		for _, b := range g {
			if b.Help().Key == ":" {
				found = true
			}
		}
	}
	if !found {
		t.Error("the queue keymap does not advertise the `:` command bar")
	}
}
