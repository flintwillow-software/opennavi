package tui

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/view"
	"github.com/flintwillow-software/opennavi/thought"
)

// The NAVI-591 tests: a declared `Confirm` action is enforced, a declared
// action without it dispatch immediately, an action's error reaches the status
// line, and an opened thought shows its declared detail fields beside the one
// chat component.

// actionType is a type whose descriptor carries both a confirming and a
// non-confirming action, so the two dispatch paths can be compared on one
// screen.
func actionType() object.Type {
	return object.Type{
		Name:  "thought",
		Label: "Thought",
		Fields: []object.Field{
			{Name: "id", Kind: object.KindString, Label: "Id"},
			{Name: "prompt", Kind: object.KindString, Label: "Prompt", Section: "core"},
			{Name: "status", Kind: object.KindString, Label: "Status", Section: "core"},
		},
		Actions: []object.Action{
			{Name: "pause", Label: "Pause"},
			{Name: "cancel", Label: "Cancel", Confirm: true},
		},
		Views: []object.View{{Kind: object.ViewChat, Detail: "transcript"}},
	}
}

// actionModel builds a model whose surface exposes a type with one confirming
// and one plain action, and one object in a cancellable state.
func actionModel(t *testing.T) (*tuiModel, *recordingSurface) {
	t.Helper()
	s := &recordingSurface{types: []object.Type{actionType()}}
	s.objs = map[string]object.Object{
		"t-1": {ID: "t-1", Fields: map[string]any{
			"id": "t-1", "prompt": "cancel me", "status": string(thought.ThoughtPaused),
		}},
	}
	m := NewModel(&fakeStream{objects: s})
	m.theme = newThemeFor(false)
	m.loadTypes()
	m.refreshList()
	m.setBadge("t-1", func(b *badge) { b.status = string(thought.ThoughtPaused) })
	m.mode = ModeList
	m.sel = 0
	resize(m, 100, 30)
	return m, s
}

func TestConfirmRequiredActionAsksBeforeDispatching(t *testing.T) {
	m, s := actionModel(t)
	// `c` is the plain cancel binding; the descriptor declares Confirm: true.
	keyRunes(t, m, "c")
	if m.pendingConfirm == nil || m.pendingConfirm.Name != "cancel" {
		t.Fatalf("cancel did not open the confirmation overlay: pending=%v status=%q", m.pendingConfirm, m.status)
	}
	if len(s.acted) != 0 {
		t.Fatalf("surface saw %v before the confirmation was answered", s.acted)
	}
	// The overlay is on screen and says what it is asking.
	if !strings.Contains(m.View(), "confirm") || !strings.Contains(m.View(), "cancel") {
		t.Errorf("the confirmation overlay is not rendered:\n%s", m.View())
	}

	// `y` confirms and dispatches.
	keyRunes(t, m, "y")
	if m.pendingConfirm != nil {
		t.Error("the overlay stayed up after a confirm")
	}
	if len(s.acted) != 1 || s.acted[0] != "thought/t-1/cancel" {
		t.Fatalf("surface saw %v, want [thought/t-1/cancel]", s.acted)
	}
	if !strings.Contains(m.status, "cancel → t-1") {
		t.Errorf("status = %q, want the dispatch confirmation", m.status)
	}
}

func TestConfirmRequiredActionDoesNotFireOnOtherKeys(t *testing.T) {
	m, s := actionModel(t)
	keyRunes(t, m, "c")
	if m.pendingConfirm == nil {
		t.Fatal("cancel did not open the confirmation overlay")
	}
	// `n` and esc both cancel; neither dispatches.
	keyRunes(t, m, "n")
	if m.pendingConfirm != nil {
		t.Error("n did not dismiss the overlay")
	}
	if len(s.acted) != 0 {
		t.Fatalf("n dispatched the action: %v", s.acted)
	}
	if !strings.Contains(m.status, "cancelled") {
		t.Errorf("status = %q, want the cancellation notice", m.status)
	}

	// esc cancels too, and deliberately does NOT reach the screen below (no
	// action fires).
	keyRunes(t, m, "c")
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.pendingConfirm != nil || len(s.acted) != 0 {
		t.Fatalf("esc did not cancel cleanly: pending=%v acted=%v", m.pendingConfirm, s.acted)
	}
}

// TestConfirmOverlayIsModal: while the question is up no other key can hide it
// or reach the action, and ctrl+c still quits (cancelling, never dispatching).
func TestConfirmOverlayIsModal(t *testing.T) {
	m, s := actionModel(t)
	keyRunes(t, m, "c")
	if m.pendingConfirm == nil {
		t.Fatal("cancel did not open the confirmation overlay")
	}

	// `?` cannot open help behind the question: help is checked after the
	// confirmation guard, so a `?` while the overlay is up is just "not y" —
	// it cancels the question and never opens help, and never dispatches.
	keyRunes(t, m, "?")
	if m.helpOpen {
		t.Error("? opened help while a confirmation was pending")
	}
	if len(s.acted) != 0 {
		t.Fatalf("? dispatched an action: %v", s.acted)
	}
	if !strings.Contains(m.status, "cancelled") {
		t.Errorf("status = %q, want the cancelled notice", m.status)
	}

	// A tab digit cannot navigate away from the question either.
	keyRunes(t, m, "c")
	if m.pendingConfirm == nil {
		t.Fatal("cancel did not re-open the confirmation overlay")
	}
	keyRunes(t, m, "4")
	if m.mode != ModeList {
		t.Errorf("4 navigated away from the confirmation overlay: mode=%s", m.mode)
	}
	if len(s.acted) != 0 {
		t.Fatalf("4 dispatched an action: %v", s.acted)
	}
	// Re-open for the ctrl+c check.
	keyRunes(t, m, "c")
	if m.pendingConfirm == nil {
		t.Fatal("cancel did not re-open the confirmation overlay for the ctrl+c check")
	}

	// ctrl+c quits (the handler returns true) and cancels rather than fires.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	if m.pendingConfirm != nil {
		t.Error("ctrl+c left the confirmation overlay up")
	}
	if len(s.acted) != 0 {
		t.Fatalf("ctrl+c dispatched the action: %v", s.acted)
	}
	_ = cmd
}

func TestActionWithoutConfirmDispatchesImmediately(t *testing.T) {
	m, s := actionModel(t)
	m.setBadge("t-1", func(b *badge) { b.status = string(thought.ThoughtRunning) })
	keyRunes(t, m, "s")
	if m.pendingConfirm != nil {
		t.Fatal("pause (no Confirm) asked for confirmation it did not declare")
	}
	if len(s.acted) != 1 || s.acted[0] != "thought/t-1/pause" {
		t.Fatalf("surface saw %v, want [thought/t-1/pause] on the keystroke", s.acted)
	}
}

// TestLeaderMenuEnforcesConfirm is the bypass check: the menu is a second way
// to reach the same verb, and it must hit the same guard.
func TestLeaderMenuEnforcesConfirm(t *testing.T) {
	m, s := actionModel(t)
	m.openActionMenu()
	if !m.menuOpen {
		t.Fatal("menu did not open")
	}
	keyRunes(t, m, menuLetter("cancel"))
	if m.pendingConfirm == nil {
		t.Fatalf("the menu dispatched cancel without confirming: acted=%v status=%q", s.acted, m.status)
	}
	if len(s.acted) != 0 {
		t.Fatalf("surface saw %v before the confirmation", s.acted)
	}
	keyRunes(t, m, "y")
	if len(s.acted) != 1 || s.acted[0] != "thought/t-1/cancel" {
		t.Fatalf("surface saw %v, want [thought/t-1/cancel]", s.acted)
	}
}

// TestActionErrorSurfacesInStatus: a surface error is reported, not swallowed.
func TestActionErrorSurfacesInStatus(t *testing.T) {
	m, s := actionModel(t)
	m.setBadge("t-1", func(b *badge) { b.status = string(thought.ThoughtRunning) })
	s.actErr = errors.New("surface refused: paused thoughts cannot be paused")
	keyRunes(t, m, "s")
	if !strings.Contains(m.status, "surface refused") {
		t.Errorf("status = %q, want the surface's error", m.status)
	}
	if !strings.Contains(m.View(), "surface refused") {
		t.Errorf("the error is not rendered:\n%s", m.View())
	}
}

// TestDetailPaneRendersDeclaredFields: opening a thought shows the shared chat
// component AND the object's declared detail fields, from the descriptor.
func TestDetailPaneRendersDeclaredFields(t *testing.T) {
	m, _ := actionModel(t)
	// A paused thought: cancel applies (pending/paused), pause does not — the
	// pane advertises only the actions the object can actually take.
	m.enterLive("t-1")
	resize(m, 120, 30)
	m.chat.reset([]turn{{role: TurnUser, text: "cancel me"}})

	out := m.View()
	if !strings.Contains(out, "cancel me") {
		t.Errorf("the chat component did not render the conversation:\n%s", out)
	}
	if !strings.Contains(out, "Prompt") || !strings.Contains(out, "Status") {
		t.Errorf("the detail pane did not render the declared fields:\n%s", out)
	}
	// The pane shows the action's declared LABEL and marks the one that
	// declares Confirm with `!`; the non-confirming pause does not apply to a
	// paused thought, so only cancel is offered.
	if !strings.Contains(out, "actions:") || !strings.Contains(out, "Cancel!") {
		t.Errorf("the detail pane did not mark the confirming action by its declared label:\n%s", out)
	}
	if strings.Contains(out, "Pause") {
		t.Errorf("the detail pane offered pause on a paused thought:\n%s", out)
	}
}

// TestDetailPaneCollapsesOnNarrowTerminal: the panes collapse rather than
// overflow; no rendered row is wider than the terminal.
func TestDetailPaneCollapsesOnNarrowTerminal(t *testing.T) {
	m, _ := actionModel(t)
	m.enterLive("t-1")
	m.chat.reset([]turn{{role: TurnUser, text: "cancel me"}})
	for _, size := range []struct{ w, h int }{{120, 30}, {80, 24}, {60, 20}} {
		resize(m, size.w, size.h)
		out := m.View()
		for i, line := range strings.Split(out, "\n") {
			if w := displayWidth(line); w > size.w {
				t.Errorf("%dx%d: line %d width = %d, want <= %d: %q", size.w, size.h, i, w, size.w, line)
			}
		}
	}
}

// TestBoardAndGraphViewsAreRoutedOnPrimary: a type that declares a board (or a
// graph) as its primary view renders as one, from the toolkit's own
// resolution — no per-type screen code.
func TestBoardAndGraphViewsAreRoutedOnPrimary(t *testing.T) {
	boardType := object.Type{
		Name: "ticket", Label: "Ticket",
		Fields: []object.Field{
			{Name: "id", Kind: object.KindString},
			{Name: "title", Kind: object.KindString},
			{Name: "state", Kind: object.KindString},
		},
		Views: []object.View{
			{Kind: object.ViewBoard, GroupBy: "state"},
			{Kind: object.ViewList},
		},
	}
	graphType := object.Type{
		Name: "node", Label: "Node",
		Fields: []object.Field{
			{Name: "id", Kind: object.KindString},
			{Name: "title", Kind: object.KindString},
		},
		Relations: []object.Relation{{Name: "depends_on", Target: "node"}},
		Views:     []object.View{{Kind: object.ViewGraph}, {Kind: object.ViewList}},
	}

	cases := []struct {
		name string
		t    object.Type
		objs []object.Object
		want string
	}{
		{
			name: "board",
			t:    boardType,
			objs: []object.Object{
				{ID: "a", Fields: map[string]any{"id": "a", "title": "first", "state": "open"}},
				{ID: "b", Fields: map[string]any{"id": "b", "title": "second", "state": "done"}},
			},
			want: "open",
		},
		{
			name: "graph",
			t:    graphType,
			objs: []object.Object{
				{ID: "a", Fields: map[string]any{"id": "a", "title": "alpha", "depends_on": []any{"b"}}},
				{ID: "b", Fields: map[string]any{"id": "b", "title": "beta"}},
			},
			want: "depends_on",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := &recordingSurface{types: []object.Type{c.t}, objs: map[string]object.Object{}}
			for _, o := range c.objs {
				s.objs[o.ID] = o
			}
			m := NewModel(&fakeStream{objects: s})
			m.theme = newThemeFor(false)
			m.loadTypes()
			m.refreshList()
			m.mode = ModeList
			resize(m, 100, 30)
			out := m.View()
			if !strings.Contains(out, c.want) {
				t.Errorf("the %s primary view did not render (%q missing):\n%s", c.name, c.want, out)
			}
			if view.Primary(c.t) != object.ViewBoard && view.Primary(c.t) != object.ViewGraph {
				t.Fatalf("precondition: Primary(%s) = %s", c.t.Name, view.Primary(c.t))
			}
		})
	}
}

// recordingSurface is a minimal object.Surface that records every Act call, so
// the confirm tests can assert what reached the write path and when.
type recordingSurface struct {
	types  []object.Type
	objs   map[string]object.Object
	acted  []string
	actErr error
}

func (s *recordingSurface) Types() ([]object.Type, error) { return s.types, nil }

func (s *recordingSurface) List(typeName string, q object.Query) ([]object.Object, string, error) {
	out := make([]object.Object, 0, len(s.objs))
	for _, o := range s.objs {
		out = append(out, o)
	}
	return out, "", nil
}

func (s *recordingSurface) Get(typeName, id string) (object.Object, error) {
	if o, ok := s.objs[id]; ok {
		return o, nil
	}
	return object.Object{}, errors.New("not found")
}

func (s *recordingSurface) Act(typeName, id, action string, args map[string]any) error {
	s.acted = append(s.acted, typeName+"/"+id+"/"+action)
	return s.actErr
}

func (s *recordingSurface) Detail(typeName, id, detail string, q object.Query) ([]object.Object, string, error) {
	return nil, "", nil
}

func (s *recordingSurface) Watch(after int) ([]object.Delta, int, bool, error) {
	return nil, after, false, nil
}

// fakeStream is a portal.Stream over a recordingSurface and an empty feed, for
// the confirm and view tests: the model needs no live events to dispatch an
// action or render a screen.
type fakeStream struct {
	objects object.Surface
	feed    fakeFeed
}

func (f *fakeStream) Objects() object.Surface              { return f.objects }
func (f *fakeStream) Feed() portal.Subscription            { return &f.feed }
func (f *fakeStream) Enqueue(string, int, time.Time) error { return nil }
func (f *fakeStream) Close() error                         { return nil }

type fakeFeed struct{}

func (f *fakeFeed) ReadAfter(int) ([]portal.Event, int, bool) { return nil, 0, false }
func (f *fakeFeed) Close()                                    {}

var _ = json.RawMessage{}
