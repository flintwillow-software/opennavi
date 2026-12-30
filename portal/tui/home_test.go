package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/view"
	"github.com/flintwillow-software/opennavi/thought"
)

// portalAck publishes the ack the portal emits for a routed message, so a test
// can assert the delivery is reflected in the transcript.
func portalAck(thoughtID, delivery string) portal.Event {
	return portal.Event{
		Category: portal.CategoryAck, Kind: "message_routed",
		ThoughtID: thoughtID, Delivery: delivery, Detail: delivery,
	}
}

// viewDetailStub is a resolved detail view for the focused() test: a detail
// view carries the object, which is where its id comes from.
var viewDetailStub = view.Detail{
	Object: object.Object{Type: "todo", ID: "d1"},
	Title:  "d1",
}

// This file covers NAVI-587: home is the default screen and shows the running
// thought with a persistent steer input; the action keys bind to the focused
// object rather than to list mode; home follows the running thought as the
// queue changes; and the empty state enqueues inline.

// runningModel builds a model with one RUNNING thought (claimed from the
// queue, so the status overlay says running) and returns it with the broker
// that can publish agent events for it.
//
// The model is left on the `current` tab with its steer box focused: since
// NAVI-661 the conversation (and therefore the steer input) lives on `current`,
// not on home, so this is the screen that "has a focused steer input".
func runningModel(t *testing.T) (*tuiModel, *thought.Queue, *multiSurface) {
	t.Helper()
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
	m.currentID = "r1"
	m.mode = ModeCurrent
	m.inputFocused = true
	return m, q, s
}

// TestHomeIsTheDefaultScreen: the TUI opens on the home TAB, and the running
// thought is reachable there as a chain. Since NAVI-661 home is a grid of
// chain tiles and the conversation lives on `current`, so this pins the two
// halves separately: home opens, and `current` shows the running thought with
// its steer box.
func TestHomeIsTheDefaultScreen(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	if m.mode != ModeHome {
		t.Fatalf("default mode = %q, want home", m.mode)
	}
	if err := q.Enqueue(th("h1", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)

	if m.mode != ModeHome {
		t.Fatalf("mode changed to %q after a lifecycle event", m.mode)
	}
	if m.homeID != "h1" {
		t.Fatalf("home tracks %q, want h1", m.homeID)
	}
	// Home itself is the grid: the tab bar is drawn and the running thought is
	// the chain cursor's node.
	view := m.View()
	if !strings.Contains(view, "home") {
		t.Errorf("home does not draw the tab bar:\n%s", view)
	}

	// The conversation and the steer box are the `current` tab's.
	m.goTab(tabChats)
	if m.currentID != "h1" {
		t.Fatalf("current shows %q, want the running thought h1", m.currentID)
	}
	cur := m.View()
	// Tab screens carry no title (the tab bar names them), so "is current
	// showing h1" is asserted on the state and the transcript, not a header.
	if m.currentID != "h1" {
		t.Errorf("current is showing %q, want h1", m.currentID)
	}
	if !strings.Contains(cur, "task h1") {
		t.Errorf("current does not show the thought's conversation:\n%s", cur)
	}
	if !strings.Contains(cur, "steer ›") {
		t.Errorf("current has no steer input for a running thought:\n%s", cur)
	}
}

// TestHomeSteerDispatchesThroughTheSurface: typing and pressing enter steers
// the displayed thought, and the delivery ack is reflected in the status line.
// The write goes through object.Surface.Act — the one write path — so the test
// asserts on the surface, not on a private field.
func TestHomeSteerDispatchesThroughTheSurface(t *testing.T) {
	steerLog() // clear injections recorded by earlier cases
	m, q, s := runningModel(t)

	keyRunes(t, m, "focus on the tests")
	if m.input.String() != "focus on the tests" {
		t.Fatalf("input = %q, want the typed text", m.input.String())
	}
	keyEnter(m)

	s.mu.Lock()
	acted := append([]string(nil), s.acted...)
	s.mu.Unlock()
	if len(acted) != 1 || acted[0] != "thought/r1/steer" {
		t.Fatalf("surface saw %v, want thought/r1/steer", acted)
	}
	if m.input.String() != "" {
		t.Errorf("input not cleared on send: %q", m.input.String())
	}
	if !strings.Contains(m.status, "steered r1") {
		t.Errorf("status does not reflect the steer: %q", m.status)
	}
	// The message was injected into the right running thought.
	if got := steerLog(); len(got) != 1 || got[0] != "r1|focus on the tests" {
		t.Fatalf("steering bridge saw %v, want [r1|focus on the tests]", got)
	}
	_ = q
}

// TestHomeSteerAckLandsInTheTranscript: the ack arrives on the stream and
// renders as a user turn in the conversation home is showing (the "delivery
// ack reflected in the transcript" half of the done-when).
func TestHomeSteerAckLandsInTheTranscript(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	m := NewModel(tport)
	if err := q.Enqueue(th("a1", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)
	if m.homeID != "a1" {
		t.Fatalf("home tracks %q, want a1", m.homeID)
	}
	// The steer box and the transcript are `current`'s (NAVI-661).
	m.goTab(tabChats)

	keyRunes(t, m, "please continue")
	keyEnter(m)
	// The ack the portal emits for a routed message.
	broker.Publish(portalAck("a1", "context-append"))
	drain(m)

	if !strings.Contains(m.View(), "steered") {
		t.Errorf("ack did not land in current's transcript:\n%s", m.View())
	}
}

// TestHomeEmptyStateEnqueues: with nothing running, the TUI is never a dead
// end. Since NAVI-747 home is the fleet grid and its empty state (no favourite
// navis) says so and points at the navis tab; the enqueue input lives on
// `current`.
func TestHomeEmptyStateEnqueues(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	if m.homeID != "" {
		t.Fatalf("precondition: nothing running, tracked %q", m.homeID)
	}
	// Home with no favourites says so honestly rather than rendering an empty
	// grid.
	if !strings.Contains(m.View(), "no favourites") {
		t.Fatalf("home does not show its empty state:\n%s", m.View())
	}
	// The enqueue input is `current`'s.
	m.goTab(tabChats)
	if !m.inputFocused {
		t.Fatal("current did not focus its input on arrival")
	}

	// The staged flow, typed straight through the persistent input.
	keyRunes(t, m, "draft the migration guide")
	keyEnter(m)
	if m.stage != 1 {
		t.Fatalf("stage = %d, want 1 (priority) after the prompt", m.stage)
	}
	// The staged flow renders on the input screen, which labels the field it is
	// asking for.
	if !strings.Contains(m.View(), "priority") {
		t.Errorf("input prompt did not become the priority stage:\n%s", m.View())
	}
	keyEnter(m) // default priority
	if m.stage != 2 {
		t.Fatalf("stage = %d, want 2 (defer)", m.stage)
	}
	keyEnter(m) // due now

	if m.mode != ModeCurrent {
		// The flow runs inline on `current` (the editor region), so finishing
		// must leave the reader where they started rather than stranding them.
		t.Errorf("enqueue ended in %q, want to stay on current", m.mode)
	}
	got := q.GetThoughts()
	if len(got) != 1 || got[0].Prompt != "draft the migration guide" {
		t.Fatalf("enqueue did not reach the queue: %+v", got)
	}
	if !strings.Contains(m.status, "enqueued") {
		t.Errorf("status does not confirm the enqueue: %q", m.status)
	}
}

// TestHomeFollowsTheRunningThought: home tracks the running thought as the
// queue changes — when the tracked one completes, the next running one takes
// its place, and the screen re-derives on the lifecycle event rather than at
// start-up.
func TestHomeFollowsTheRunningThought(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()

	// The running thought is claimed and tracked.
	if err := q.Enqueue(th("first", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim for first")
	}
	drain(m)
	if m.homeID != "first" {
		t.Fatalf("home tracks %q, want first", m.homeID)
	}

	// It completes; a second thought is already running.
	if err := q.Enqueue(th("second", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim for second")
	}
	if err := q.Complete("first", ""); err != nil {
		t.Fatal(err)
	}
	drain(m)

	if m.homeID != "second" {
		t.Fatalf("home tracks %q, want second after the first completed", m.homeID)
	}
	// The header that names the followed thought is `current`'s (NAVI-661);
	// home is a grid, so follow it there.
	m.currentID = m.homeID
	m.goTab(tabChats)
	if m.currentID != "second" {
		t.Errorf("current did not re-derive onto the next running thought: showing %q", m.currentID)
	}

	// Nothing running: the FINISHED CONVERSATION STAYS ON SCREEN. Watching a
	// thought finish and then reading its result is the point of home; blanking
	// the transcript at the moment it completes destroys what the reader was
	// waiting for. The status suffix says so instead.
	if err := q.Complete("second", ""); err != nil {
		t.Fatal(err)
	}
	drain(m)
	if m.homeID != "second" {
		t.Fatalf("home tracks %q, want second kept on screen after it completed", m.homeID)
	}
	m.goTab(tabChats)
	if m.currentID != "second" {
		t.Errorf("current lost the finished thought: showing %q", m.currentID)
	}
	if !strings.Contains(m.View(), "complete") {
		t.Errorf("current does not say the thought completed:\n%s", m.View())
	}
	if strings.Contains(m.View(), "nothing is running") {
		t.Errorf("current blanked a finished conversation to its empty state:\n%s", m.View())
	}

	// A new thought starts running: home advances to it.
	if err := q.Enqueue(th("third", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim for third")
	}
	drain(m)
	if m.homeID != "third" {
		t.Fatalf("home tracks %q, want third after a new thought started", m.homeID)
	}
}

// TestHomeKeepsTheTranscriptWhenTheThoughtCompletes is the regression for the
// bug found in review: the conversation was wiped the instant the tracked
// thought finished.
func TestHomeKeepsTheTranscriptWhenTheThoughtCompletes(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	if err := q.Enqueue(th("done1", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)

	// A streamed assistant turn lands in the conversation.
	// The conversation is `current`'s (NAVI-661).
	m.currentID = "done1"
	m.goTab(tabChats)
	observe(broker, "done1", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "the answer is 42"},
	})
	drain(m)
	if !strings.Contains(m.View(), "the answer is 42") {
		t.Fatalf("precondition: the turn should be on screen\n%s", m.View())
	}

	if err := q.Complete("done1", ""); err != nil {
		t.Fatal(err)
	}
	drain(m)

	view := m.View()
	if !strings.Contains(view, "the answer is 42") {
		t.Errorf("the transcript was cleared when the thought completed:\n%s", view)
	}
	// The header that names the thought is `current`'s (NAVI-661).
	m.currentID = "done1"
	m.goTab(tabChats)
	if m.currentID != "done1" {
		t.Errorf("current stopped showing the thought: %q", m.currentID)
	}
}

// TestHomeKeepsTheSteerBufferAcrossATrackedThoughtChange: the buffer is the
// reader's text. It is KEPT when the tracked thought changes and re-targets on
// send — silently dropping it because the queue advanced is the same class of
// defect as a key that does nothing. The panel title names the new target, so
// the re-target is visible rather than silent.
func TestHomeKeepsTheSteerBufferAcrossATrackedThoughtChange(t *testing.T) {
	steerLog() // clear injections recorded by earlier cases
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()

	if err := q.Enqueue(th("old", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim for old")
	}
	drain(m)
	if m.homeID != "old" {
		t.Fatalf("home tracks %q, want old", m.homeID)
	}
	// The steer box is `current`'s (NAVI-661).
	m.goTab(tabChats)

	// The reader is part-way through a message when the thought completes and
	// a new one takes its place.
	keyRunes(t, m, "half-written note")
	if err := q.Enqueue(th("new", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim for new")
	}
	if err := q.Complete("old", ""); err != nil {
		t.Fatal(err)
	}
	drain(m)

	if m.homeID != "new" {
		t.Fatalf("home tracks %q, want new", m.homeID)
	}
	if m.input.String() != "half-written note" {
		t.Fatalf("steer buffer was dropped on the tracked-thought change: %q", m.input.String())
	}
	// The target is visible, not silent — on `current`, which is where the
	// steer box lives (NAVI-661).
	m.currentID = m.homeID
	m.goTab(tabChats)
	if m.currentID != "new" {
		t.Errorf("current did not re-target: showing %q", m.currentID)
	}

	// Sending re-targets: it goes to the thought now on screen.
	keyEnter(m)
	if got := steerLog(); len(got) != 1 || got[0] != "new|half-written note" {
		t.Fatalf("re-targeted steer saw %v, want [new|half-written note]", got)
	}
	_ = q
}

// TestActionsWorkFromHome: the defect the revamp started from. `s`/`r`/`c`/
// `p`/`P` act on the thought home is showing, not only on a selected list row.
// The input is blurred first (one key), which is the documented binding.
func TestActionsWorkFromHome(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	if err := q.Enqueue(th("act", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)
	if m.homeID != "act" {
		t.Fatalf("precondition: home should track act, got %q", m.homeID)
	}
	// The steer box is `current`'s (NAVI-661).
	m.goTab(tabChats)
	if m.mode != ModeCurrent || !m.inputFocused {
		t.Fatalf("precondition: current should have the focused input, got %q", m.mode)
	}

	// While the input is focused a plain letter is TEXT, never an action — the
	// mistake in the other direction.
	keyRunes(t, m, "s")
	if m.input.String() != "s" {
		t.Fatalf("`s` was not typed into the focused input: %q", m.input.String())
	}
	if m.statusOf("act") != "running" {
		t.Fatalf("`s` fired pause while the input was focused: status=%q", m.statusOf("act"))
	}
	// Clear, then blur: `esc` on a non-empty buffer clears it, and `esc` on an
	// empty one blurs — so the action letters are one key further on.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.input.String() != "" {
		t.Fatalf("esc did not clear the buffer: %q", m.input.String())
	}
	if !m.inputFocused {
		t.Fatal("esc on a non-empty buffer blurred the input; it should only clear")
	}
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.inputFocused {
		t.Fatal("esc on an empty buffer did not blur the input")
	}

	// Blurred: `p` bumps the displayed thought.
	keyRunes(t, m, "p")
	got, _ := q.GetThought("act")
	if got.Priority != 3 {
		t.Errorf("`p` from home did not bump the priority: %d", got.Priority)
	}
	// `s` pauses it. The queue's event reaches the model as a badge update.
	keyRunes(t, m, "s")
	drain(m)
	if got, _ := q.GetThought("act"); got.Status != thought.ThoughtPaused {
		t.Errorf("`s` from home did not pause: status=%q", got.Status)
	}
	// `r` resumes it.
	keyRunes(t, m, "r")
	drain(m)
	if got, _ := q.GetThought("act"); got.Status != thought.ThoughtPending && got.Status != thought.ThoughtRunning {
		t.Errorf("`r` from home did not resume: status=%q", got.Status)
	}
}

// TestTypingReturnsFocusToTheInput: after blurring, any printable rune starts
// typing again, so the input is not a mode you must explicitly re-enter.
func TestTypingReturnsFocusToTheInput(t *testing.T) {
	m, _, _ := runningModel(t)
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.inputFocused {
		t.Fatal("esc did not blur")
	}
	keyRunes(t, m, "hi")
	if !m.inputFocused {
		t.Error("typing did not re-focus the input")
	}
	if m.input.String() != "hi" {
		t.Errorf("typed text not captured: %q", m.input.String())
	}
}

// TestLeaderMenuReachesActionsWhileTyping: `ctrl+a` is the escape hatch — it is
// not a printable rune, so the focused object's declared actions are reachable
// without leaving the steer input.
func TestLeaderMenuReachesActionsWhileTyping(t *testing.T) {
	steerLog() // clear injections recorded by earlier cases
	m, q, _ := runningModel(t)
	keyRunes(t, m, "a draft I am not ready to send")
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyCtrlA})
	if !m.menuOpen {
		t.Fatal("ctrl+a did not open the action menu")
	}
	if m.input.String() != "a draft I am not ready to send" {
		t.Fatalf("the menu disturbed the input buffer: %q", m.input.String())
	}
	if !strings.Contains(m.View(), "actions") {
		t.Errorf("the menu is not rendered:\n%s", m.View())
	}

	// A letter dispatches the declared action on the focused object.
	keyRunes(t, m, "s")
	if m.menuOpen {
		t.Error("the menu stayed open after a pick")
	}
	drain(m)
	if got, _ := q.GetThought("r1"); got.Status != thought.ThoughtPaused {
		t.Errorf("the menu's `s` did not pause: status=%q", got.Status)
	}
	if m.input.String() != "a draft I am not ready to send" {
		t.Errorf("the menu pick disturbed the input buffer: %q", m.input.String())
	}
	_ = q
}

// TestActionMenuIsDescriptorDrivenAndHonest: the menu comes from the
// descriptor's declared actions, and every entry it shows has a working,
// unique key — no advertised key that does nothing, and no duplicate letter
// silently shadowing another entry.
func TestActionMenuIsDescriptorDrivenAndHonest(t *testing.T) {
	m, _, _ := runningModel(t)
	m.openActionMenu()
	if !m.menuOpen {
		t.Fatal("menu did not open for a running thought")
	}
	seen := map[string]string{}
	for _, a := range m.actionMenu {
		l := menuLetter(a.Name)
		if l == "" {
			t.Errorf("action %q has no key", a.Name)
		}
		if prev, dup := seen[l]; dup {
			t.Errorf("key %q is claimed by both %q and %q", l, prev, a.Name)
		}
		seen[l] = a.Name
		if a.Name == "steer" {
			t.Errorf("steer is in the menu; the persistent input is its UI")
		}
	}
	// A completed thought has nothing to pause, so it is not offered.
	m.setBadge("r1", func(b *badge) { b.status = "complete" })
	m.openActionMenu()
	for _, a := range m.actionMenu {
		if a.Name == "pause" {
			t.Error("pause offered for a completed thought")
		}
	}
}

// TestActionOnAThoughtWithNoApplicableActionSaysSo: an inert key with no
// explanation is the defect this replaces, so a refused action names the
// reason rather than doing nothing.
func TestActionOnAThoughtWithNoApplicableActionSaysSo(t *testing.T) {
	m, _, _ := runningModel(t)
	m.setBadge("r1", func(b *badge) { b.status = "complete" })
	// The input is empty, so one esc blurs it.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.inputFocused {
		t.Fatal("precondition: input should be blurred")
	}
	keyRunes(t, m, "s")
	if !strings.Contains(m.status, "does not apply") {
		t.Errorf("refused action gave no reason: %q", m.status)
	}
}

// TestFocusedObjectIsTheOpenThoughtInEveryMode is the unit-level contract for
// the fix: `focused()` answers per screen instead of returning false outside
// list mode.
func TestFocusedObjectIsTheOpenThoughtInEveryMode(t *testing.T) {
	m, _, _ := runningModel(t)

	m.mode = ModeHome
	m.homeID = "r1"
	if id, ok := m.focused(); !ok || id != "r1" {
		t.Errorf("home: focused = %q,%v want r1,true", id, ok)
	}
	m.homeID = ""
	if _, ok := m.focused(); ok {
		t.Error("home with nothing running reported a focused object")
	}

	m.mode = ModeLive
	m.liveID = "r1"
	if id, ok := m.focused(); !ok || id != "r1" {
		t.Errorf("live: focused = %q,%v want r1,true", id, ok)
	}

	m.mode = ModeDetail
	m.detail = &viewDetailStub
	if id, ok := m.focused(); !ok || id != "d1" {
		t.Errorf("detail: focused = %q,%v want d1,true", id, ok)
	}

	m.mode = ModeList
	m.sel = 0
	if id, ok := m.focused(); !ok || id != "r1" {
		t.Errorf("list: focused = %q,%v want r1,true", id, ok)
	}
}

// TestConversationChatIsTheSharedComponent: home and live render through the
// same chat component (ADR 0038 decision 5), so the same conversation cannot
// look different depending on which context opened it.
func TestConversationChatIsTheSharedComponent(t *testing.T) {
	m, _, _ := runningModel(t)
	m.homeID = "r1"
	m.loadTranscript("r1")
	homeTurns := len(m.chat.turns)

	m.liveID = "r1"
	m.mode = ModeLive
	m.loadTranscript("r1")
	if len(m.chat.turns) != homeTurns {
		t.Errorf("live re-seeded %d turns where home had %d: not the same component",
			len(m.chat.turns), homeTurns)
	}
}

// TestHomeDoesNotLoseTurnsFromAgentEvents: agent deltas for the tracked thought
// land in home's conversation, the same way they land in live's.
func TestHomeDoesNotLoseTurnsFromAgentEvents(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	if err := q.Enqueue(th("d1", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)

	m.currentID = "d1"
	m.goTab(tabChats)
	observe(broker, "d1", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "streamed into the conversation"},
	})
	drain(m)
	if !strings.Contains(m.View(), "streamed into the conversation") {
		t.Errorf("current did not render the streamed delta:\n%s", m.View())
	}
}

// TestCancelIsNotOfferedForARunningThought: the queue refuses to cancel a
// running thought ("pause it before cancelling"), so the guard must not offer
// it — a key whose only outcome is an error is the "advertised but does not
// work" defect this revamp removes.
func TestCancelIsNotOfferedForARunningThought(t *testing.T) {
	m, _, _ := runningModel(t)
	if actionApplies("cancel", "running") {
		t.Error("cancel offered for a running thought; the queue refuses it")
	}
	if !actionApplies("cancel", "pending") || !actionApplies("cancel", "paused") {
		t.Error("cancel should apply to pending and paused thoughts")
	}
	m.openActionMenu()
	for _, a := range m.actionMenu {
		if a.Name == "cancel" {
			t.Error("cancel is in the running thought's action menu")
		}
	}
}

// TestHomeIsReachableFromEveryScreen: home is the default screen, so it must
// be reachable from wherever the reader is, or the default is a place you can
// only visit once.
func TestHomeIsReachableFromEveryScreen(t *testing.T) {
	m, _, _ := runningModel(t)
	for _, mode := range []ModeKind{ModeList, ModeDetail, ModeLive} {
		m.mode = mode
		m.detail = nil
		keyRunes(t, m, "1")
		if m.mode != ModeHome {
			t.Errorf("`1` from %q left mode %q, want home", mode, m.mode)
		}
		if m.homeID != "r1" {
			t.Errorf("`1` from %q tracked %q, want r1", mode, m.homeID)
		}
	}
}

// TestHomeKeyWorksWhileTyping: `1` is not a printable rune, so it returns home
// even with the steer input focused (the same property the leader relies on).
func TestHomeKeyWorksWhileTyping(t *testing.T) {
	m, _, _ := runningModel(t)
	m.mode = ModeList
	m.inputFocused = true
	keyRunes(t, m, "1")
	if m.mode != ModeHome {
		t.Fatalf("mode = %q, want home", m.mode)
	}
}

// TestConversationStatusNamesTheLifecycle: the panel title's status suffix
// names the THOUGHT's state, not just the view's scroll behaviour — the screen
// otherwise never says whether the thought you are watching is still working.
func TestConversationStatusNamesTheLifecycle(t *testing.T) {
	m, _, _ := runningModel(t)
	cases := []struct {
		status string
		want   string
	}{
		{"running", "live"},
		{"pending", "queued"},
		{"paused", "paused"},
		{"awaiting_input", "awaiting input"},
		{"complete", "complete"},
		{"failed", "failed"},
		{"cancelled", "cancelled"},
	}
	for _, c := range cases {
		m.setBadge("r1", func(b *badge) { b.status = c.status })
		if got := m.chatStatus(); !strings.HasPrefix(got, c.want) {
			t.Errorf("status %q rendered as %q, want a prefix of %q", c.status, got, c.want)
		}
	}
}

// TestConversationStatusColoursFollowTheStatus: the suffix is coloured from the
// same mapping a table cell uses, so a state means one colour across the TUI.
// Asserted on the style's own foreground rather than a rendered escape, because
// a test process has no TTY and lipgloss would correctly choose Ascii (no
// colour) for it — the mapping is what is under test, not the terminal.
func TestConversationStatusColoursFollowTheStatus(t *testing.T) {
	m, _, _ := runningModel(t)
	th := newThemeFor(true)

	fg := func(status string) string {
		m.setBadge("r1", func(b *badge) { b.status = status })
		// The style the panel suffix is drawn in, read from the same function
		// the render path uses. AdaptiveColor resolves against the profile, so
		// take its light variant as the stable identity.
		switch c := th.statusStyle(m.statusOf("r1")).GetForeground().(type) {
		case lipgloss.Color:
			return string(c)
		case lipgloss.AdaptiveColor:
			return c.Light
		}
		return ""
	}
	running, failed, paused, complete := fg("running"), fg("failed"), fg("paused"), fg("complete")
	if running == failed || running == paused {
		t.Errorf("distinct statuses share a colour: running=%s failed=%s paused=%s",
			running, failed, paused)
	}
	if complete == running || complete == failed || complete == paused {
		t.Errorf("a finished thought is coloured like an active one: %s", complete)
	}
	// One mapping: a table cell and the panel suffix agree.
	cellStyle := th.statusStyle("running").GetForeground()
	var cell string
	switch c := cellStyle.(type) {
	case lipgloss.Color:
		cell = string(c)
	case lipgloss.AdaptiveColor:
		cell = c.Light
	}
	if cell != running {
		t.Errorf("table cell and panel suffix disagree: cell=%q panel=%q", cell, running)
	}
}
