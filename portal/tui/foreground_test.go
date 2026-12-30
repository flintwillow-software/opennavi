package tui

import (
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/portal/view"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the NAVI-668 gate: the portal/TUI surfaces for foreground
// thoughts (ADR 0050 decisions 6, 10 and 12). An awaiting conversation shows
// its own state on `current` and in the DAG, a message sent to it wakes it
// through Respond instead of enqueueing a new thought, and the explicit end
// gesture closes it through CloseAwaiting.

// awaitingModel builds a model whose only thought is a conversation resting in
// awaiting_input on the `current` tab. The awaited state is produced by the
// real queue lifecycle (enqueue -> claim -> EndTurn), not by a badge, so the
// test exercises what the stream actually serves.
func awaitingModel(t *testing.T) (*tuiModel, *thought.Queue, *multiSurface) {
	t.Helper()
	q := newQueue(t)
	s := &multiSurface{q: q}
	if err := q.Enqueue(conversation("conv", 3)); err != nil {
		t.Fatal(err)
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "conv" {
		t.Fatalf("claim = %+v, %v; want conv", got, ok)
	}
	if err := q.EndTurn("conv", "first answer"); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}
	m := newMultiModel(t, q, s)
	m.refreshList()
	m.openConversationForTest("conv")
	return m, q, s
}

// conversation builds a pending conversation thought (role marker, ADR 0050
// decision 9).
func conversation(id string, prio int) *thought.Thought {
	now := time.Now().UTC()
	return &thought.Thought{
		ID:        id,
		Prompt:    "conversation " + id,
		Priority:  prio,
		Status:    thought.ThoughtPending,
		CreatedAt: now,
		UpdatedAt: now,
		Metadata:  map[string]string{thought.MetadataRole: thought.RoleConversation},
	}
}

// TestAwaitingConversationIsItsOwnStateOnCurrent: the current-thought view
// names awaiting_input as its own state (ADR 0050 decision 12), distinct from
// paused, and offers a reply box rather than a steer box. `current` reaches a
// waiting conversation even when nothing is running.
func TestAwaitingConversationIsItsOwnStateOnCurrent(t *testing.T) {
	m, _, _ := awaitingModel(t)
	m.theme = newThemeFor(false)
	resize(m, 100, 30)

	if m.liveID != "conv" {
		t.Fatalf("open conversation = %q, want the awaiting conversation conv", m.liveID)
	}
	if got := m.conversationStatus("conv"); got != "awaiting input" {
		t.Errorf("conversationStatus = %q, want %q", got, "awaiting input")
	}
	if got := m.chatStatus(); !strings.HasPrefix(got, "awaiting input") {
		t.Errorf("chatStatus = %q, want an awaiting-input prefix", got)
	}
	if !m.naviThoughtSteerable(m.liveID) {
		t.Error("an awaiting conversation has no reply box; it must accept a message")
	}

	view := m.View()
	if !strings.Contains(view, "awaiting input") {
		t.Errorf("current view does not name the awaiting state:\n%s", view)
	}
	if !strings.Contains(view, "reply ›") {
		t.Errorf("current view has no reply box for an awaiting conversation:\n%s", view)
	}
	if strings.Contains(view, "steer ›") {
		t.Errorf("awaiting conversation shows the steer label instead of reply:\n%s", view)
	}
	if strings.Contains(view, "paused") {
		t.Errorf("awaiting_input is collapsed into paused:\n%s", view)
	}
}

// TestAwaitingConversationAppearsInTheDAG: an awaiting conversation is a seed
// of the thought-queue DAG, drawn with its own glyph and status rather than
// collapsed into paused or dropped to the flat fallback.
func TestAwaitingConversationAppearsInTheDAG(t *testing.T) {
	q := newQueue(t)
	if err := q.Enqueue(conversation("conv", 3)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	if err := q.EndTurn("conv", "first answer"); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}
	// A pending child keeps the conversation visibly in a chain.
	child := th("child", 4)
	child.DependsOn = []string{"conv"}
	if err := q.Enqueue(child); err != nil {
		t.Fatal(err)
	}
	// The DAG is descriptor-driven: it needs the declared self-relation and
	// the depends_on field, which the inProcess transport's surface carries.
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	m.theme = newThemeFor(false)
	_ = m.Init()
	m.refreshList()
	resize(m, 120, 30)
	m.openNavipageForTest("navi")

	grid := m.gridFor()
	if grid == nil {
		t.Fatal("home fell back to the flat list despite an awaiting conversation")
	}
	found := false
	for _, tile := range grid.tiles {
		for _, row := range tile.rows {
			if row.id == "conv" {
				found = true
				if row.status != string(thought.ThoughtAwaitingInput) {
					t.Errorf("DAG row status = %q, want awaiting_input", row.status)
				}
			}
		}
	}
	if !found {
		t.Fatalf("the awaiting conversation is missing from the DAG: ids=%v", grid.ids)
	}

	glyph := chainGlyph(string(thought.ThoughtAwaitingInput))
	if glyph == chainGlyph("paused") || glyph == chainGlyph("pending") || glyph == chainGlyph("running") {
		t.Errorf("awaiting_input glyph %q collides with another lifecycle", glyph)
	}
	if statusUrgency(string(thought.ThoughtAwaitingInput)) >= statusUrgency("pending") {
		t.Error("awaiting work ranks below pending in the grid")
	}
	view := m.View()
	if !strings.Contains(view, glyph) {
		t.Errorf("DAG does not draw the awaiting glyph %q:\n%s", glyph, view)
	}
}

// TestSendToAwaitingConversationCallsRespondAndWakes: sending a message to an
// awaiting conversation dispatches `respond` through the object surface (the
// one write path), which calls Queue.Respond: the thought becomes pending with
// the message in Context, keeps its priority, and no new thought is enqueued.
func TestSendToAwaitingConversationCallsRespondAndWakes(t *testing.T) {
	m, q, s := awaitingModel(t)
	m.theme = newThemeFor(false)
	resize(m, 100, 30)

	keyRunes(t, m, "a follow-up")
	keyEnter(m)

	s.mu.Lock()
	acted := append([]string(nil), s.acted...)
	s.mu.Unlock()
	if len(acted) != 1 || acted[0] != "thought/conv/respond" {
		t.Fatalf("surface saw %v, want [thought/conv/respond]", acted)
	}

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != thought.ThoughtPending {
		t.Errorf("status after send = %q, want pending", got.Status)
	}
	if got.Priority != 3 {
		t.Errorf("priority after send = %d, want 3 (kept, not promoted)", got.Priority)
	}
	if !strings.Contains(got.Context, "a follow-up") {
		t.Errorf("message not appended to Context: %q", got.Context)
	}
	if n := len(q.GetThoughts()); n != 1 {
		t.Errorf("queue holds %d thoughts after a send; want 1 (no new thought enqueued)", n)
	}
	if m.input.String() != "" {
		t.Errorf("input not cleared after send: %q", m.input.String())
	}
	if !strings.Contains(m.status, "replied to conv") {
		t.Errorf("status = %q, want a reply confirmation", m.status)
	}

	// The wake arrives on the feed: the badge says pending.
	drain(m)
	if got := m.statusOf("conv"); got != string(thought.ThoughtPending) {
		t.Errorf("live status after Respond = %q, want pending", got)
	}
}

// TestEndGestureClosesAwaitingConversation: the explicit end gesture is the
// `end` action (`e`), bound to CloseAwaiting(id, "portal"): it completes the
// conversation (never cancels) and records closed_by. While the reply box has
// focus `e` is text; once blurred the action fires. The action menu offers it
// for an awaiting conversation.
func TestEndGestureClosesAwaitingConversation(t *testing.T) {
	m, q, s := awaitingModel(t)
	m.theme = newThemeFor(false)
	resize(m, 100, 30)

	// The declared action is offered for an awaiting conversation and excluded
	// elsewhere.
	ty, ok := m.currentType()
	if !ok {
		t.Fatal("no current type")
	}
	if !menuOffersEnd(m.actionsFor(ty, "conv")) {
		t.Error("action menu does not offer `end` for an awaiting conversation")
	}
	if actionApplies("end", "running") || actionApplies("end", "pending") {
		t.Error("`end` must apply only to awaiting_input; stopping a running turn is another gesture")
	}

	// Focused input: `e` is text, not the end gesture.
	keyRunes(t, m, "e")
	if m.input.String() != "e" {
		t.Fatalf("focused e did not type into the box: %q", m.input.String())
	}
	s.mu.Lock()
	actedCount := len(s.acted)
	s.mu.Unlock()
	if actedCount != 0 {
		t.Fatalf("typing `e` dispatched an action: %v", s.acted)
	}

	// Clear the buffer, blur, and press the end binding.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.inputFocused {
		t.Fatal("esc on an empty buffer did not blur the input")
	}
	keyRunes(t, m, "e")
	// `end` declares Confirm: true in the thought descriptor, so the gesture
	// opens the confirmation overlay rather than closing the conversation on
	// one keystroke (ADR 0038 decision 8, NAVI-591).
	if m.pendingConfirm == nil {
		t.Fatalf("`end` dispatched without asking to confirm: status=%q", m.status)
	}
	s.mu.Lock()
	actedEarly := append([]string(nil), s.acted...)
	s.mu.Unlock()
	if len(actedEarly) != 0 {
		t.Fatalf("surface saw %v before the confirmation was answered", actedEarly)
	}
	keyRunes(t, m, "y")

	s.mu.Lock()
	acted := append([]string(nil), s.acted...)
	s.mu.Unlock()
	if len(acted) != 1 || acted[0] != "thought/conv/end" {
		t.Fatalf("surface saw %v, want [thought/conv/end]", acted)
	}

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != thought.ThoughtComplete {
		t.Errorf("status after end = %q, want complete", got.Status)
	}
	if got.Metadata[thought.MetadataClosedBy] != "portal" {
		t.Errorf("closed_by = %q, want portal", got.Metadata[thought.MetadataClosedBy])
	}
	if !strings.Contains(m.status, "end → conv") {
		t.Errorf("status = %q, want the end confirmation", m.status)
	}

	drain(m)
	if got := m.statusOf("conv"); got != string(thought.ThoughtComplete) {
		t.Errorf("live status after end = %q, want complete", got)
	}
}

// menuOffersEnd reports whether the action list contains the end action.
func menuOffersEnd(actions []view.Action) bool {
	for _, a := range actions {
		if a.Name == "end" {
			return true
		}
	}
	return false
}

// runningConversationModel builds a model whose only thought is a running
// conversation on the `current` tab (claimed by the real queue, not a badge).
func runningConversationModel(t *testing.T) (*tuiModel, *thought.Queue, *multiSurface) {
	t.Helper()
	q := newQueue(t)
	s := &multiSurface{q: q}
	if err := q.Enqueue(conversation("conv", 3)); err != nil {
		t.Fatal(err)
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "conv" {
		t.Fatalf("claim = %+v, %v; want conv", got, ok)
	}
	m := newMultiModel(t, q, s)
	m.refreshList()
	m.openConversationForTest("conv")
	return m, q, s
}

// TestStopGestureStopsRunningConversation is the NAVI-667 TUI gate for the
// active-cancel gesture: the `stop` action (`x`) is surfaced for a running
// conversation (not for awaiting/dormant states), typed `x` is text while the
// steer box has focus, and once blurred it dispatches the declared `stop`
// action through the object surface — the one write path — which reaches
// Queue.Stop and parks the thought paused.
func TestStopGestureStopsRunningConversation(t *testing.T) {
	m, q, s := runningConversationModel(t)
	m.theme = newThemeFor(false)
	resize(m, 100, 30)

	// The turn stopper is the runtime bridge; this harness parks the thought
	// the way the runner does when a stop aborts its inference.
	q.SetTurnStopper(func(id string) error { return q.PauseWithCheckpoint(id, nil) })

	if m.liveID != "conv" {
		t.Fatalf("open conversation = %q, want the running conversation conv", m.liveID)
	}

	ty, ok := m.currentType()
	if !ok {
		t.Fatal("no current type")
	}
	if !menuOffersStop(m.actionsFor(ty, "conv")) {
		t.Error("action menu does not offer `stop` for a running conversation")
	}
	if !actionApplies("stop", "running") {
		t.Error("`stop` must apply to a running thought")
	}
	for _, st := range []string{"pending", "paused", "awaiting_input", "complete", "failed", "cancelled"} {
		if actionApplies("stop", st) {
			t.Errorf("`stop` must not apply to %s", st)
		}
	}

	// Focused input: `x` is text, not the stop gesture.
	keyRunes(t, m, "x")
	if m.input.String() != "x" {
		t.Fatalf("focused x did not type into the box: %q", m.input.String())
	}
	s.mu.Lock()
	actedCount := len(s.acted)
	s.mu.Unlock()
	if actedCount != 0 {
		t.Fatalf("typing `x` dispatched an action: %v", s.acted)
	}

	// Clear the buffer, blur, and press the stop binding.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.inputFocused {
		t.Fatal("esc on an empty buffer did not blur the input")
	}
	keyRunes(t, m, "x")

	s.mu.Lock()
	acted := append([]string(nil), s.acted...)
	s.mu.Unlock()
	if len(acted) != 1 || acted[0] != "thought/conv/stop" {
		t.Fatalf("surface saw %v, want [thought/conv/stop]", acted)
	}
	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != thought.ThoughtPaused {
		t.Errorf("status after stop = %q, want paused (not cancelled/complete)", got.Status)
	}
	if !strings.Contains(m.status, "stop → conv") {
		t.Errorf("status = %q, want the stop confirmation", m.status)
	}
	drain(m)
	if got := m.statusOf("conv"); got != string(thought.ThoughtPaused) {
		t.Errorf("live status after stop = %q, want paused", got)
	}
}

// TestClosingChatWindowIsNoOpOnTheThought: closing the chat window / quitting
// the view is NOT ending or cancelling the conversation (ADR 0050 decision 10;
// operator ruling 2026-12-16). An awaiting conversation stays awaiting and a
// running one keeps running — the view exits, the thought does not change.
func TestClosingChatWindowIsNoOpOnTheThought(t *testing.T) {
	// Awaiting conversation: quitting leaves it awaiting.
	m, q, _ := awaitingModel(t)
	m.theme = newThemeFor(false)
	resize(m, 100, 30)
	if quit := m.key(tea.KeyMsg{Type: tea.KeyCtrlC}); !quit {
		t.Fatal("ctrl+c did not quit the view")
	}
	if got, _ := q.GetThought("conv"); got.Status != thought.ThoughtAwaitingInput {
		t.Fatalf("quitting the view changed an awaiting conversation to %q", got.Status)
	}

	// Running conversation: quitting leaves it running.
	rm, rq, _ := runningConversationModel(t)
	rm.theme = newThemeFor(false)
	resize(rm, 100, 30)
	if quit := rm.key(tea.KeyMsg{Type: tea.KeyCtrlC}); !quit {
		t.Fatal("ctrl+c did not quit the view")
	}
	if got, _ := rq.GetThought("conv"); got.Status != thought.ThoughtRunning {
		t.Fatalf("quitting the view changed a running conversation to %q", got.Status)
	}
}

// menuOffersStop reports whether the action list contains the stop action.
func menuOffersStop(actions []view.Action) bool {
	for _, a := range actions {
		if a.Name == "stop" {
			return true
		}
	}
	return false
}
