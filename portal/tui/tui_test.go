package tui

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/flintwillow-software/opennavi/internal/agent"
	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/portal/gateway"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// allowAllAuth permits every portal action: the shim-attachment test
// seam (production wires nil and fails closed).
type allowAllAuth struct{}

func (a allowAllAuth) Authorize(portal.Action, portal.Actor) error {
	return nil
}

func newQueue(t *testing.T) *thought.Queue {
	t.Helper()
	q, err := thought.NewQueue(thought.Config{MaxConcurrent: 4, PrioritySlots: 0, SlotExhaustion: thought.PolicyQueue}, thought.NewMemoryStore())
	if err != nil {
		t.Fatalf("NewQueue: %v", err)
	}
	// The steering bridge a running thought needs. The real navi registers one
	// (navi/navi.go); without it RouteMessage refuses a running thought with
	// ErrSteeringUnavailable, so a test that steers the thought home is showing
	// would fail on a harness gap rather than on the model. The bridge is the
	// INJECTION point, so what it records is what a running thought receives.
	q.SetSteeringRouter(func(thoughtID, message string) error {
		steersMu.Lock()
		steers = append(steers, thoughtID+"|"+message)
		steersMu.Unlock()
		return nil
	})
	return q
}

// steers records what the steering bridge injected for a running thought, in
// order. It is package-level because the bridge is registered per queue and
// tests build a fresh queue per case; steerLog() reads and clears it.
var (
	steersMu sync.Mutex
	steers   []string
)

// steerLog returns the injections recorded since the last call.
func steerLog() []string {
	steersMu.Lock()
	defer steersMu.Unlock()
	out := append([]string(nil), steers...)
	steers = nil
	return out
}

// newInProcess builds the in-process transport over q with a fresh
// observation broker (NAVI-352): queue lifecycle events are wired in and
// the returned broker lets tests publish agent events.
func newInProcess(t *testing.T, q *thought.Queue) (*inProcessTransport, *portal.Broker) {
	t.Helper()
	broker := portal.NewBroker()
	q.OnEvent(func(ev thought.Event) { broker.Publish(portal.QueueEvent(ev)) })
	tport, err := NewInProcess(portal.Deps{ThoughtSystem: q, Observation: broker, Objects: queueSurface{q: q}})
	if err != nil {
		t.Fatalf("NewInProcess: %v", err)
	}
	return tport, broker
}

// portalHarness is the minimal public-surface stand-in for the retired
// internal/daemon assembly: a queue, a control portal, and an observation
// broker wired the way the navi composition root wires them. The pool is
// never started, so thoughts stay pending and remote control is
// deterministic (no runner racing the queue).
type portalHarness struct {
	Queue       *thought.Queue
	Control     *portal.Control
	Observation *portal.Broker
	Surface     object.Surface
}

// queueSurface is the minimal object.Surface over a queue: enough for the
// remote transport's snapshot and object reads in tests (the real surface is
// the navi's; a portal test must not import the composition root).
type queueSurface struct{ q *thought.Queue }

// neverWake never fires: a test surface with no push channel, so a stream
// bound to it is woken only by the observation side.
var neverWake = make(chan struct{})

// Notify implements object.Notifier.
func (s queueSurface) Notify() <-chan struct{} { return neverWake }

func (s queueSurface) Types() ([]object.Type, error) {
	return []object.Type{{
		Name: "thought", Label: "Thought", ID: "id",
		Fields: []object.Field{
			{Name: "id", Kind: object.KindString, Section: "identity"},
			{Name: "prompt", Label: "Prompt", Kind: object.KindText, Section: "core"},
			{Name: "status", Kind: object.KindEnum, Section: "state"},
			{Name: "priority", Kind: object.KindInt, Section: "state"},
			{Name: "model", Kind: object.KindString, Section: "run"},
			{Name: "foreground", Kind: object.KindBool, Section: "run"},
			{Name: "depends_on", Kind: object.KindList, ItemKind: object.KindRef, Section: "relations"},
			{Name: "verification", Kind: object.KindBool, Section: "run"},
			{Name: "updated_at", Kind: object.KindTime, Section: "timestamps"},
		},
		// The real navi declares the dependency relation (navi/objecttypes.go);
		// the stand-in must carry it too, or descriptor-driven readers (the chain
		// grid, NAVI-661) see a type with no relations and fall back.
		Relations: []object.Relation{
			{Name: "depends_on", Label: "Depends on", Target: "thought", Kind: object.RelationMany},
		},
		Details: []object.Detail{{Name: "transcript", Label: "Transcript", Type: "entry", Key: "thought_id"}},
		Actions: []object.Action{
			{Name: "pause"}, {Name: "stop"}, {Name: "resume"}, {Name: "cancel"}, {Name: "retry"},
			{Name: "end", Confirm: true},
			{Name: "steer", Args: json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}}}`)},
			{Name: "respond", Args: json.RawMessage(`{"type":"object","properties":{"message":{"type":"string"}}}`)},
			{Name: "bump", Args: json.RawMessage(`{"type":"object","properties":{"priority":{"type":"integer"}}}`)},
		},
		Views: []object.View{
			{Kind: object.ViewList, Label: "Thoughts", Columns: []string{"id", "prompt", "status", "priority", "model", "updated_at"}},
			{Kind: object.ViewDetail, Label: "Thought"},
			{Kind: object.ViewChat, Label: "Conversation", Detail: "transcript"},
		},
	}}, nil
}

func (s queueSurface) List(typeName string, _ object.Query) ([]object.Object, string, error) {
	if typeName != "thought" {
		return nil, "", object.ErrUnknownType
	}
	out := make([]object.Object, 0, len(s.q.GetThoughts()))
	for _, t := range s.q.GetThoughts() {
		out = append(out, object.Object{Type: "thought", ID: t.ID, Fields: map[string]any{
			"id": t.ID, "prompt": t.Prompt, "context": t.Context, "status": string(t.Status),
			"priority": t.Priority, "model": t.Model, "foreground": t.Foreground,
			"verification": t.IsVerification(),
			"depends_on":   t.DependsOn, "created_at": t.CreatedAt, "updated_at": t.UpdatedAt,
		}})
	}
	return out, "", nil
}

func (s queueSurface) Get(typeName, id string) (object.Object, error) {
	objs, _, err := s.List(typeName, object.Query{})
	if err != nil {
		return object.Object{}, err
	}
	for _, o := range objs {
		if o.ID == id {
			return o, nil
		}
	}
	return object.Object{}, object.ErrNotFound
}

func (s queueSurface) Detail(string, string, string, object.Query) ([]object.Object, string, error) {
	return nil, "", object.ErrUnknownDetail
}

func (s queueSurface) Act(typeName, id, action string, args map[string]any) error {
	if typeName != "thought" {
		return object.ErrUnknownType
	}
	switch action {
	case "steer":
		msg, _ := args["message"].(string)
		return s.q.RouteMessage(id, msg)
	case "respond":
		msg, _ := args["message"].(string)
		return s.q.Respond(id, msg)
	case "end":
		return s.q.CloseAwaiting(id, "portal")
	case "stop":
		return s.q.Stop(id)
	case "pause":
		return s.q.Pause(id)
	case "resume":
		return s.q.Resume(id)
	case "cancel":
		return s.q.Cancel(id)
	case "retry":
		return s.q.Retry(id)
	case "bump":
		return s.q.BumpPriority(id, intField(args["priority"]))
	default:
		return object.ErrUnknownAction
	}
}

func (s queueSurface) Watch(int) ([]object.Delta, int, bool, error) { return nil, 0, false, nil }

func newPortalHarness(t *testing.T, auth portal.Authorizer) *portalHarness {
	t.Helper()
	q := newQueue(t)
	broker := portal.NewBroker()
	q.OnEvent(func(ev thought.Event) { broker.Publish(portal.QueueEvent(ev)) })
	control := portal.NewControl(auth)
	if err := control.Start(context.Background(), portal.Deps{ThoughtSystem: q, Observation: broker}); err != nil {
		t.Fatalf("control.Start: %v", err)
	}
	return &portalHarness{Queue: q, Control: control, Observation: broker, Surface: queueSurface{q: q}}
}

// observe publishes an agent event through the broker the way the real
// runner's producer does.
func observe(broker *portal.Broker, thoughtID string, ev agent.AgentEvent) {
	detail := ""
	switch {
	case ev.Tool != nil:
		detail = strings.TrimSpace(ev.Tool.Name + " " + string(ev.Tool.Input))
	case ev.Message != nil:
		detail = strings.TrimSpace(ev.Message.Content)
	case ev.Error != nil:
		detail = ev.Error.Error()
	}
	broker.Publish(portal.Event{
		Category: portal.CategoryAgent, Kind: string(ev.Type),
		ThoughtID: thoughtID, Detail: detail, At: time.Now().UTC(),
	})
}

func th(id string, prio int) *thought.Thought {
	return &thought.Thought{ID: id, Prompt: "task " + id, Priority: prio, Status: thought.ThoughtPending,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
}

// resize sends a terminal size to the model, as Bubble Tea does on start and
// on every resize. Tests that assert on layout call it explicitly; a model
// built without one renders at defaultWidth×defaultHeight.
func resize(m *tuiModel, w, h int) {
	_, _ = m.Update(tea.WindowSizeMsg{Width: w, Height: h})
}

// showList navigates to the queue list, which is no longer the default screen
// (home is, ADR 0038 decision 3). Tests that assert on the list's rendering
// call it after seeding; tests that assert on the keymap do not, because the
// point of NAVI-587 is that the keys work from home too.
func showList(m *tuiModel) {
	m.mode = ModeList
	m.inputFocused = false
}

// drain applies the feed's pending events to the model, mirroring the
// poll cmd (ReadAfter cursor semantics).
func drain(m *tuiModel) {
	evs, next, lost := m.feed.ReadAfter(m.cursor)
	if len(evs) == 0 && !lost {
		return
	}
	// The cursor advances inside Update, with the batch (NAVI-380).
	_, _ = m.Update(feedMsg{evs: evs, next: next, lost: lost})
}

// TestDepsTransport is the TUI-as-portal gate: the portal's transport is
// built from Deps alone (thought system + bounded observation), with no
// concrete queue at construction.
func TestDepsTransport(t *testing.T) {
	q := newQueue(t)
	broker := portal.NewBroker()
	q.OnEvent(func(ev thought.Event) { broker.Publish(portal.QueueEvent(ev)) })

	tr, err := NewDepsTransport(portal.Deps{ThoughtSystem: q, Observation: broker, Objects: queueSurface{q: q}})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Feed().Close()

	if err := tr.Enqueue("hi", 5, time.Time{}); err != nil {
		t.Fatal(err)
	}
	objs, _, err := tr.Objects().List("thought", object.Query{})
	if err != nil || len(objs) != 1 {
		t.Fatalf("surface list = %v (%v)", objs, err)
	}
	id := objs[0].ID

	// The lifecycle event arrived on the Deps-provided subscription.
	evs, _, _ := tr.Feed().ReadAfter(0)
	sawEnqueued := false
	for _, ev := range evs {
		if ev.Kind == "enqueued" && ev.ThoughtID == id {
			sawEnqueued = true
		}
	}
	if !sawEnqueued {
		t.Fatal("enqueued event not observed through Deps")
	}

	// Actions go through the object surface (ADR 0019 decision 7) — the same
	// path the remote binding uses.
	if err := tr.Objects().Act("thought", id, "steer", map[string]any{"message": "steered"}); err != nil {
		t.Fatal(err)
	}
	if err := tr.Objects().Act("thought", id, "bump", map[string]any{"priority": 2}); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetThought(id)
	if err != nil || !strings.Contains(got.Context, "steered") {
		t.Fatalf("steer did not land: %+v (%v)", got, err)
	}
	if got.Priority != 2 {
		t.Fatalf("bump did not land: priority %d", got.Priority)
	}
}

func TestModelSeedsAndTracksLifecycle(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init() // seed from snapshot (returns the poll cmd, re-armed by tea)
	showList(m)

	if err := q.Enqueue(th("t1", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}

	drain(m)
	view := m.View()
	if !strings.Contains(view, "t1") || !strings.Contains(view, "running") {
		t.Errorf("row missing/status stale:\n%s", view)
	}

	// Complete it: the lifecycle transition lands within one drain.
	if err := q.Complete("t1", ""); err != nil {
		t.Fatal(err)
	}
	drain(m)
	if !strings.Contains(m.View(), "complete") {
		t.Errorf("lifecycle update lost:\n%s", m.View())
	}
}

// TestFeedMsgAdvancesCursorInUpdate pins NAVI-380: the feed cursor is
// advanced on the Update goroutine, with the batch it describes, so an
// applied batch is never re-read.
func TestFeedMsgAdvancesCursorInUpdate(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)

	updated, _ := m.Update(feedMsg{
		evs:  []portal.Event{{Category: portal.CategoryQueue, Kind: "enqueued", ThoughtID: "t1"}},
		next: 7,
	})
	mm, ok := updated.(*tuiModel)
	if !ok {
		t.Fatalf("Update returned %T, want *tuiModel", updated)
	}
	if mm.cursor != 7 {
		t.Fatalf("cursor = %d, want 7", mm.cursor)
	}
}

func TestModelAckDisplay(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	if err := q.Enqueue(th("t2", 4)); err != nil {
		t.Fatal(err)
	}
	path, err := q.RouteMessageWithPath("t2", "hello")
	if err != nil || path != thought.PathContextAppend {
		t.Fatalf("RouteMessage: %v", err)
	}
	drain(m)
	if !strings.Contains(m.status, "delivered") || !strings.Contains(m.status, "t2") {
		t.Errorf("steering ack not displayed: %q", m.status)
	}
}

func TestModelLiveView(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)
	if err := q.Enqueue(th("t3", 4)); err != nil {
		t.Fatal(err)
	}
	drain(m)
	// Hop into the live view of t3 (Select then enter via key).
	m.sel = 0
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeLive || m.liveID != "t3" {
		t.Fatal("did not enter live view")
	}
	// The thought's Prompt is the opening user turn (chat-window
	// rebuild-on-attach, NAVI-330).
	if len(m.chat.turns) == 0 || m.chat.turns[0].role != TurnUser || !strings.Contains(m.chat.turns[0].text, "task t3") {
		t.Errorf("opening user turn missing: %+v", m.chat.turns)
	}
	// Assistant deltas accumulate into ONE assistant turn.
	observe(broker, "t3", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "hello world"},
	})
	drain(m)
	observe(broker, "t3", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "!"},
	})
	drain(m)
	// The assistant turn is identified by its role band and the rail that runs
	// down the block (NAVI-661) — a labelled divider was the old marker.
	if !strings.Contains(m.View(), "hello world!") || !strings.Contains(m.View(), "assistant") {
		t.Errorf("deltas did not accumulate into one assistant turn:\n%s", m.View())
	}
	// Tool calls render as indented blocks.
	observe(broker, "t3", agent.AgentEvent{
		Type: agent.AgentEventToolCall,
		Tool: &agent.ToolUpdate{ToolCallID: "c1", Name: "note_write", Input: json.RawMessage(`{"title":"x"}`)},
	})
	drain(m)
	if !strings.Contains(m.View(), "⚙") || !strings.Contains(m.View(), "note_write") {
		t.Errorf("tool block missing:\n%s", m.View())
	}
	// Lifecycle transitions land as system lines (claim it first so
	// started/completed both fan).
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("t3 not claimable")
	}
	if err := q.Complete("t3", ""); err != nil {
		t.Fatal(err)
	}
	drain(m)
	// A lifecycle transition renders as a system turn: the event text rides the
	// dim system rail.
	if !strings.Contains(m.View(), "complete") {
		t.Errorf("lifecycle system line missing:\n%s", m.View())
	}
	// Events for OTHER thoughts do not pollute the live window.
	observe(broker, "other", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "noise"},
	})
	drain(m)
	if strings.Contains(m.View(), "noise") {
		t.Errorf("foreign agent event leaked into live view")
	}
}

func TestActionsThroughTheSurface(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	act := func(id, action string, args map[string]any) error {
		return tport.Objects().Act("thought", id, action, args)
	}
	if err := act("x", "bump", map[string]any{"priority": 2}); err == nil {
		t.Error("bump of unknown thought succeeded")
	}
	if err := q.Enqueue(th("t4", 4)); err != nil {
		t.Fatal(err)
	}
	if err := act("t4", "steer", map[string]any{"message": "queue me right"}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	got, err := q.GetThought("t4")
	if err != nil || !strings.Contains(got.Context, "queue me right") {
		t.Fatalf("steer did not reach the thought: %v", err)
	}
	if err := act("t4", "bump", map[string]any{"priority": 2}); err != nil {
		t.Fatalf("bump: %v", err)
	}
	got, _ = q.GetThought("t4")
	if got.Priority != 2 {
		t.Errorf("priority not bumped: %d", got.Priority)
	}
	// Cancel a pending thought.
	if err := act("t4", "cancel", nil); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	// Pause/resume a running thought.
	if err := q.Enqueue(th("t5", 1)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim for pause")
	}
	if err := act("t5", "pause", nil); err != nil {
		t.Fatalf("pause: %v", err)
	}
	if err := act("t5", "resume", nil); err != nil {
		t.Fatalf("resume: %v", err)
	}
	// Park t5 again so the retry thought below is the only claimable
	// one (paused thoughts are not claimable).
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("t5 no longer claimable after resume")
	}
	if err := act("t5", "pause", nil); err != nil {
		t.Fatalf("re-pause: %v", err)
	}
	// Retry a failed thought.
	if err := q.Enqueue(th("t6", 3)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim for fail")
	}
	if err := q.Fail("t6", "boom"); err != nil {
		t.Fatalf("fail: %v", err)
	}
	if err := act("t6", "retry", nil); err != nil {
		t.Fatalf("retry: %v", err)
	}
	got, _ = q.GetThought("t6")
	if got.Status != thought.ThoughtPending {
		t.Errorf("retry did not re-queue: %q", got.Status)
	}
}

// ── enqueue action (NAVI-326) ───────────────────────────────────────────

func TestEnqueueThroughTransport(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)

	// Default priority thought, due now, foreground-tagged.
	if err := tport.Enqueue("a brand new task", 0, time.Time{}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	all := q.GetThoughts()
	var found string
	for _, th := range all {
		if th.Prompt == "a brand new task" {
			found = th.ID
			if th.Priority != 4 {
				t.Errorf("default priority = %d, want 4", th.Priority)
			}
			if !th.Foreground {
				t.Error("session thought not foreground-tagged")
			}
		}
	}
	if found == "" {
		t.Fatal("session thought not enqueued")
	}

	// Explicit priority + deferral.
	due := time.Now().UTC().Add(time.Hour)
	if err := tport.Enqueue("later task", 2, due); err != nil {
		t.Fatalf("enqueue deferred: %v", err)
	}
	did := false
	for _, th := range q.GetThoughts() {
		if th.Prompt == "later task" {
			did = true
			if th.Priority != 2 {
				t.Errorf("priority = %d, want 2", th.Priority)
			}
			if th.DeferUntil.Compare(due) != 0 {
				t.Errorf("defer_until not applied")
			}
		}
	}
	if !did {
		t.Fatal("deferred thought not enqueued")
	}
}

func keyRunes(t *testing.T, m *tuiModel, s string) {
	t.Helper()
	// One KeyMsg per rune — the shape a real terminal produces. Batching a
	// whole string into one KeyMsg made String() return the whole string,
	// which hid command-key interception in input mode.
	for _, r := range s {
		_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}

func stringToRunes(s string) []rune {
	out := []rune{}
	for i := 0; i < len(s); i++ {
		out = append(out, rune(s[i]))
	}
	return out
}

func keyEnter(m *tuiModel) { _, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter}) }

func TestModelEnqueueFlow(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	// n -> prompt "say hi" -> priority (default) -> defer (none).
	keyRunes(t, m, "n")
	if m.mode != ModeInput || !m.enqueue || m.stage != 0 {
		t.Fatal("n did not open the enqueue input")
	}
	keyRunes(t, m, "say hi")
	keyEnter(m) // prompt done
	if m.stage != 1 {
		t.Errorf("stage = %d, want 1 (priority)", m.stage)
	}
	keyEnter(m) // default priority
	if m.stage != 2 {
		t.Errorf("stage = %d, want 2 (defer)", m.stage)
	}
	keyEnter(m) // no deferral -> enqueue
	if m.mode != ModeList {
		t.Errorf("mode = %q, want list after enqueue", m.mode)
	}
	if !strings.Contains(m.status, "enqueued at p4") {
		t.Errorf("status = %q", m.status)
	}

	// The thought landed and shows live in the queue view (the
	// enqueued event rides the same feed as any other transition).
	drain(m)
	if !strings.Contains(m.View(), "say hi") || !strings.Contains(m.View(), "pending") {
		t.Errorf("enqueued thought missing from queue view:\n%s", m.View())
	}
	all := q.GetThoughts()
	var ok bool
	for _, th := range all {
		if th.Prompt == "say hi" && th.Priority == 4 && th.Foreground {
			ok = true
		}
	}
	if !ok {
		t.Error("enqueued thought not in the queue with default priority")
	}

	// Priority + deferral from the keyboard, no pool interference: the
	// previous thought stays pending (no pool started here).
	keyRunes(t, m, "n")
	keyRunes(t, m, "priority task")
	keyEnter(m)
	keyRunes(t, m, "2")
	keyEnter(m)
	keyRunes(t, m, "60")
	keyEnter(m)
	if !strings.Contains(m.status, "enqueued at p2") || !strings.Contains(m.status, "deferred") {
		t.Errorf("status = %q, want enqueued at p2 (deferred)", m.status)
	}
	found := false
	for _, th := range q.GetThoughts() {
		if th.Prompt == "priority task" && th.Priority == 2 && !th.DeferUntil.IsZero() {
			found = true
		}
	}
	if !found {
		t.Error("priority/deferred thought mis-enqueued")
	}
}

func TestModelEnqueueRejectsEmptyPrompt(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	keyRunes(t, m, "n")
	keyEnter(m) // empty prompt
	if m.mode != ModeList || !strings.Contains(m.status, "prompt is required") {
		t.Errorf("empty prompt not rejected: %q", m.status)
	}
	if len(q.GetThoughts()) != 0 {
		t.Error("empty-prompt enqueue created a thought")
	}
}

// ── remote transport (gateway attachment seam) ───────────────────────────

func portalFreePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func TestRemoteTransportControlAndEvents(t *testing.T) {
	addr := portalFreePort(t)
	rt := newPortalHarness(t, allowAllAuth{})

	// Serve the portal WITHOUT starting the runtime's pool: the
	// thought stays pending, so remote control is deterministic (no
	// runner racing the queue).
	ln, lerr := net.Listen("tcp", addr)
	if lerr != nil {
		t.Fatal(lerr)
	}
	srv := &http.Server{Addr: addr, Handler: gateway.Handler(rt.Control, rt.Observation, rt.Surface, portal.AllowAllAuthenticator(principal.MustParse("service:test"))), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	shutdown, cancelSrv := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSrv()
	defer func() { _ = srv.Shutdown(shutdown) }()

	base := "http://" + addr
	time.Sleep(250 * time.Millisecond)
	rport, terr := NewRemote(base, nil)
	if terr != nil {
		t.Fatal(terr)
	}

	// Control against the (authorized) shim: steer a pending thought;
	// the delivery-ack comes back on the remote feed.
	if err := rt.Queue.Enqueue(th("r1", 4)); err != nil {
		t.Fatal(err)
	}
	if err := rport.Objects().Act("thought", "r1", "steer", map[string]any{"message": "from remote"}); err != nil {
		t.Fatalf("remote steer: %v", err)
	}
	got, err := rt.Queue.GetThought("r1")
	if err != nil || !strings.Contains(got.Context, "from remote") {
		t.Fatalf("remote steer did not land: %v", err)
	}

	// The pump delivers stream events into the feed (lifecycle +
	// delivery ack) within a sane window.
	deadline := time.Now().Add(5 * time.Second)
	var sawAck, sawEnqueued bool
	for {
		evs, _, _ := rport.Feed().ReadAfter(0)
		for _, ev := range evs {
			if ev.Kind == "message_routed" && ev.ThoughtID == "r1" {
				sawAck = true
			}
			if ev.Kind == "enqueued" {
				sawEnqueued = true
			}
		}
		if sawAck && sawEnqueued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("remote feed never delivered the ack/enqueued events")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Remote enqueue (NAVI-326): a session thought lands in the queue
	// and the stream shows it.
	if err := rport.Enqueue("remote new task", 2, time.Time{}); err != nil {
		t.Fatalf("remote enqueue: %v", err)
	}
	foundRemote := false
	for _, th := range rt.Queue.GetThoughts() {
		if th.Prompt == "remote new task" && th.Priority == 2 {
			foundRemote = true
		}
	}
	if !foundRemote {
		t.Error("remote-enqueued thought not in the queue")
	}

	// The remote transport reads pre-existing thoughts through the object
	// surface (ADR 0017): the queue is visible to a remote front-end instead
	// of only converging from events, which is what replaced the old
	// empty-snapshot path.
	deadline = time.Now().Add(5 * time.Second)
	for {
		objs, _, serr := rport.Objects().List("thought", object.Query{})
		if serr != nil {
			t.Fatalf("remote surface list: %v", serr)
		}
		if len(objs) >= 2 {
			var sawSteered bool
			for _, o := range objs {
				if o.ID != "r1" {
					continue
				}
				if ctx, _ := o.Fields["context"].(string); strings.Contains(ctx, "from remote") {
					sawSteered = true
				}
			}
			if sawSteered {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote surface never listed the queue: %+v", objs)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Control against a NO-authorizer shim fails closed (403 →
	// error): same seamlnd, no Runtime.Run involved.
	addr2 := portalFreePort(t)
	rt2 := newPortalHarness(t, nil)
	ln2, lerr2 := net.Listen("tcp", addr2)
	if lerr2 != nil {
		t.Fatal(lerr2)
	}
	srv2 := &http.Server{Addr: addr2, Handler: gateway.Handler(rt2.Control, rt2.Observation, rt2.Surface, portal.AllowAllAuthenticator(principal.MustParse("service:test"))), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv2.Serve(ln2) }()
	shutdown2, cancelSrv2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelSrv2()
	defer func() { _ = srv2.Shutdown(shutdown2) }()
	time.Sleep(250 * time.Millisecond)
	// The stream refuses (403), so open the client without the stream: the
	// point here is that its calls fail closed, not that it attached.
	failport := gateway.NewClient("http://"+addr2, nil)
	if gerr := failport.Objects().Act("thought", "x", "steer", map[string]any{"message": "hi"}); gerr == nil || !strings.Contains(gerr.Error(), "unauthorized") {
		t.Errorf("remote control without authorizer: %v, want fail-closed", gerr)
	}
	if gerr := failport.Enqueue("nope", 0, time.Time{}); gerr == nil || !strings.Contains(gerr.Error(), "unauthorized") {
		t.Errorf("remote enqueue without authorizer: %v, want fail-closed", gerr)
	}
}

// ── tea program smoke (no terminal; buffered io) ─────────────────────────

func TestTeaProgramRunsAndQuits(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	if err := q.Enqueue(th("smoke", 4)); err != nil {
		t.Fatal(err)
	}
	drain(m)

	// The full program with buffered input/output. `tab` blurs home's steer
	// input (a printable `q` is text while it is focused, NAVI-587), then `q`
	// quits — exactly the gesture a reader makes. `tab` rather than `esc`
	// because the input reader parses a bare `\x1bq` as alt+q, not two keys.
	var buf bytes.Buffer
	var in bytes.Buffer
	in.Write([]byte("\tq"))
	ctx, cancel := context.WithTimeout(context.TODO(), 10*time.Second)
	defer cancel()
	p := tea.NewProgram(m, tea.WithInput(&in), tea.WithOutput(&buf), tea.WithContext(ctx))
	model2, perr := p.Run()
	if perr != nil {
		t.Fatal(perr)
	}
	if model2 == nil {
		t.Fatal("program returned no model")
	}
	// The model quit cleanly; the queue row survived (on the list screen —
	// home is the default now, so navigate there).
	showList(m)
	if !strings.Contains(m.View(), "smoke") {
		t.Errorf("view lost rows: %q", m.View())
	}
}

func TestModelShowsModelColumn(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)
	tagged := th("mm1", 4)
	tagged.Model = "very-long-model-name"
	if err := q.Enqueue(tagged); err != nil {
		t.Fatal(err)
	}
	drain(m)
	view := m.View()
	// The model column is present and abbreviated. The exact width it clips at
	// depends on the frame's chrome (the panel rails take two columns), so the
	// assertion is on the intent — a recognisable prefix, not the whole value —
	// rather than on a fixed character count.
	if !strings.Contains(view, "Model") || !strings.Contains(view, "very-lon") {
		t.Errorf("model column missing or unreadable:\n%s", view)
	}
	if strings.Contains(view, "very-long-model-name") {
		t.Error("model not abbreviated in the row")
	}
}

func TestSanitizeRowNewlines(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)
	weird := th("n1", 4)
	weird.Prompt = "hello\nworld check\tthis\rnice"
	if err := q.Enqueue(weird); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(th("n2", 4)); err != nil {
		t.Fatal(err)
	}
	drain(m)
	view := m.View()

	// The two thoughts render as two SEPARATE row lines (the embedded
	// newline must not fuse them, NAVI-333).
	lines := strings.Split(view, "\n")
	nrows := 0
	for _, l := range lines {
		if strings.Contains(l, "n1") || strings.Contains(l, "n2") {
			nrows++
		}
	}
	if nrows != 2 {
		t.Errorf("rows fused/merged: %d row lines for 2 thoughts:\n%s", nrows, view)
	}
	// The newline became a space; no literal \n inside the row.
	// The sanitized prompt is present as ONE line of text. The assertion is
	// made at a width where the prompt column is not truncated, because the
	// point is that the control characters became spaces — not that a narrow
	// terminal can show the whole value (which would contradict the column
	// layout fitting the frame).
	resize(m, 200, 24)
	wide := m.View()
	if !strings.Contains(wide, "hello world check this nice") {
		t.Errorf("control chars not neutralized to spaces:\n%s", wide)
	}
	if strings.Contains(view, "hello\nworld") {
		t.Error("literal newline leaked into a row")
	}
	// Data untouched: the persisted prompt keeps its newline.
	got, gerr := q.GetThought("n1")
	if gerr != nil || !strings.Contains(got.Prompt, "\n") {
		t.Error("render sanitization leaked into the data")
	}
}

func TestLiveViewHeaderMarksLive(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)
	if err := q.Enqueue(th("run1", 4)); err != nil {
		t.Fatal(err)
	}
	// The thought must be RUNNING for the header to say `live` (NAVI-587): the
	// status suffix now names the thought's lifecycle, and a pending thought
	// reads `queued`.
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)
	m.sel = 0
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	// The lifecycle marker moved from the header to the STATUS BAR (NAVI-661):
	// it is a running state, not a title. The transient message slot wins while
	// it is showing (a read error from this fixture's bare surface), so clear it
	// before asking what the bar reports.
	m.status = ""
	view := m.View()
	if !strings.Contains(view, "live") || strings.Contains(view, "replay") {
		t.Errorf("running view should be chat (live):\n%s", view)
	}
}

// ── real-time overview (NAVI-335) ───────────────────────────────────────

func TestHomeViewAgentPreview(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)
	if err := q.Enqueue(th("run1", 1)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)

	// Deltas stream a preview snippet onto the row in LIST mode.
	observe(broker, "run1", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "writing a hello world example"},
	})
	drain(m)
	if m.mode != ModeList {
		t.Fatal("test expects home view")
	}
	// The running thought's live output is the queue table's LAST column
	// (NAVI-702): the preview heads that column, truncated to its width.
	if !strings.Contains(m.View(), "Output") || !strings.Contains(m.View(), "writing a hell") {
		t.Errorf("delta preview missing from the Output column:\n%s", m.View())
	}
	// Tool activity replaces the delta in the same column, and is NOT repeated
	// as a footer/header activity line any more.
	observe(broker, "run1", agent.AgentEvent{
		Type: agent.AgentEventToolCall,
		Tool: &agent.ToolUpdate{ToolCallID: "c1", Name: "note_write", Input: json.RawMessage(`{"title":"x"}`)},
	})
	drain(m)
	if !strings.Contains(m.View(), "⚙ note_write") {
		t.Errorf("tool preview missing from the Output column:\n%s", m.View())
	}
	if strings.Contains(m.View(), "run1 ·") {
		t.Errorf("queue page still shows the activity line in the chrome:\n%s", m.View())
	}
	// Completion clears the activity from the column.
	if err := q.Complete("run1", ""); err != nil {
		t.Fatal(err)
	}
	drain(m)
	if strings.Contains(m.View(), "⚙ note_write") && m.active != "" {
		t.Errorf("output column not cleared after completion:\n%s", m.View())
	}
}

// TestPumpWakesOnPushAndDeliversEveryEvent pins ADR 0019 decision 5: the
// feed is pushed, not polled. The pump is woken by the mailbox the instant an
// event lands — no timer, no cadence — and delivers every event, in order,
// from its own goroutine.
func TestPumpWakesOnPushAndDeliversEveryEvent(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	msgs := make(chan feedMsg, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Pump(ctx, tport.Feed(), func(msg tea.Msg) {
			if fm, ok := msg.(feedMsg); ok {
				msgs <- fm
			}
		})
	}()

	// The pump is blocked until something lands; a push wakes it.
	select {
	case fm := <-msgs:
		t.Fatalf("the pump delivered %+v before anything was pushed", fm)
	case <-time.After(50 * time.Millisecond):
	}
	if err := q.Enqueue(th("p1", 4)); err != nil {
		t.Fatal(err)
	}
	broker.Publish(portal.Event{Category: portal.CategoryAgent, Kind: "content_delta", ThoughtID: "p1", Detail: "A"})

	deadline := time.After(5 * time.Second)
	var sawEnqueued, sawDelta bool
	for !sawDelta {
		select {
		case fm := <-msgs:
			for _, ev := range fm.evs {
				if ev.Kind == "enqueued" && ev.ThoughtID == "p1" {
					sawEnqueued = true
				}
				if ev.Kind == "content_delta" && ev.Detail == "A" {
					sawDelta = true
				}
			}
		case <-deadline:
			t.Fatalf("the pump never delivered the pushed events (enqueued=%v)", sawEnqueued)
		}
	}

	// Cancelling the pump ends it (the goroutine does not leak).
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the pump did not stop when its context was cancelled")
	}
}

// TestIdleModelSeesAnExternallyQueuedThought is the operator's report: a
// thought queued from the REMOTE client never appeared on the host. The navi
// can change from outside the TUI (another portal, `navi enqueue`, cron), so
// an idle portal must keep draining and re-read when it sees a new object.
func TestIdleModelSeesAnExternallyQueuedThought(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	if strings.Contains(m.View(), "fromremote") {
		t.Fatal("precondition: the thought must not exist yet")
	}

	// A thought arrives from another process (the remote client's enqueue).
	// The portal's pump wakes on the mailbox push and hands the batch to the
	// model, which applies it and re-reads the page — no timer involved.
	// The id is kept short enough to survive the identity column's floor;
	// a truncated id is NAVI-600's concern, not this test's.
	if err := q.Enqueue(th("fromremote", 4)); err != nil {
		t.Fatal(err)
	}
	evs, next, lost := m.feed.ReadAfter(m.cursor)
	if len(evs) == 0 {
		t.Fatal("the external enqueue never reached the feed")
	}
	_, _ = m.Update(feedMsg{evs: evs, next: next, lost: lost})
	if !strings.Contains(m.View(), "fromremote") {
		t.Fatalf("the externally queued thought never appeared:\n%s", m.View())
	}
}

// TestDuplicateBatchDoesNotReplayTurns is the observed NAVI-380 follow-up
// bug: the mailbox read is non-destructive (a bounded replay ring), so
// two drains that captured the same cursor applied the same batch twice —
// the chat showed ALPHA, then the run's system lines, then ALPHA again,
// once per in-flight timer. A duplicate delivery must not re-append.
func TestDuplicateBatchDoesNotReplayTurns(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()

	if err := q.Enqueue(th("t1", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)
	m.enterLive("t1")

	// One realistic batch: the assistant's content delta followed by the
	// run's end marker (the shape the screenshot showed repeated).
	broker.Publish(portal.Event{Category: portal.CategoryAgent, Kind: "content_delta", ThoughtID: "t1", Detail: "ALPHA"})
	broker.Publish(portal.Event{Category: portal.CategoryAgent, Kind: "message_end", ThoughtID: "t1"})

	evs, next, lost := m.feed.ReadAfter(m.cursor)
	if len(evs) != 2 {
		t.Fatalf("feed batch = %d events, want 2", len(evs))
	}
	// First delivery applies the delta and the end marker.
	_, _ = m.Update(feedMsg{evs: evs, next: next, lost: lost})
	// A second drain that captured the same cursor (the stacked-timer bug)
	// delivers the identical range; it must be ignored, not re-applied.
	_, _ = m.Update(feedMsg{evs: evs, next: next, lost: lost})

	assistant, ends := 0, 0
	for _, turn := range m.transcripts["t1"] {
		switch {
		case turn.role == TurnAssistant && turn.text == "ALPHA":
			assistant++
		case turn.role == TurnSystem && turn.text == "message_end":
			ends++
		}
	}
	if assistant != 1 || ends != 1 {
		t.Fatalf("assistant turns = %d, end markers = %d, want 1 and 1 (batch replayed)", assistant, ends)
	}
	if got := strings.Count(m.View(), "ALPHA"); got != 1 {
		t.Fatalf("ALPHA rendered %d times, want 1", got)
	}
	if m.cursor != next {
		t.Fatalf("cursor = %d, want %d (a duplicate must not move it)", m.cursor, next)
	}
}

// TestEnqueueInputAcceptsCommandLetters is the regression for command keys
// being swallowed while typing: a prompt containing q/n/a/p/s/r/c/l/j/k
// must survive to the enqueued thought, and q must not quit mid-message.
func TestEnqueueInputAcceptsCommandLetters(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	keyRunes(t, m, "n") // open the enqueue input
	if m.mode != ModeInput {
		t.Fatalf("mode = %q, want input", m.mode)
	}

	const prompt = "please cancel my paused quick run"
	keyRunes(t, m, prompt)
	if m.input.String() != prompt {
		t.Fatalf("input = %q, want %q (keys dropped)", m.input, prompt)
	}
	if m.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}}) {
		t.Fatal("q while typing must not quit")
	}
	if m.input.String() != prompt+"q" {
		t.Fatalf("q was not inserted: %q", m.input.String())
	}
	m.input = newInput(prompt)

	keyEnter(m) // prompt
	keyEnter(m) // default priority
	keyEnter(m) // no deferral
	found := false
	for _, th := range q.GetThoughts() {
		if th.Prompt == prompt {
			found = true
		}
	}
	if !found {
		t.Fatalf("prompt %q was not enqueued intact", prompt)
	}
}

// TestCompletedThoughtResponseVisible is the regression for a response
// that "isn't in the TUI": a thought enqueued from the list view
// accumulates its agent events, so opening it after completion shows the
// answer (in-session; durable replay is NAVI-353).
func TestCompletedThoughtResponseVisible(t *testing.T) {
	q := newQueue(t)
	tport, broker := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	if err := q.Enqueue(th("late", 4)); err != nil {
		t.Fatal(err)
	}
	drain(m) // the row lands in the list

	// The agent answers while the user is still in the list view.
	observe(broker, "late", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "the answer is 42"},
	})
	drain(m)
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	if err := q.Complete("late", "the answer is 42"); err != nil {
		t.Fatal(err)
	}
	drain(m)

	// Open the completed thought; prompt + response must both be there.
	m.sel = 0
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != ModeLive || m.liveID != "late" {
		t.Fatalf("did not enter live (mode=%q id=%q)", m.mode, m.liveID)
	}
	view := m.View()
	if !strings.Contains(view, "the answer is 42") {
		t.Fatalf("response missing from live view:\n%s", view)
	}
	if !strings.Contains(view, "task late") {
		t.Fatalf("prompt missing from live view:\n%s", view)
	}
}

// TestModelShowsBlockedDependency is NAVI-378's portal gate: a pending
// thought whose dependency has not completed reads "blocked", and the row
// clears the moment the dependency completes.
func TestModelShowsBlockedDependency(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	if err := q.Enqueue(th("t1", 4)); err != nil {
		t.Fatal(err)
	}
	second := th("t2", 4)
	second.DependsOn = []string{"t1"}
	if err := q.Enqueue(second); err != nil {
		t.Fatal(err)
	}
	drain(m)
	if !strings.Contains(m.View(), "blocked") {
		t.Errorf("dependent not shown as blocked:\n%s", m.View())
	}

	// Running the dependency does not release the dependent.
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	drain(m)
	if !strings.Contains(m.View(), "blocked") {
		t.Errorf("dependent released while its dependency only runs:\n%s", m.View())
	}

	// Completing it does.
	if err := q.Complete("t1", "done"); err != nil {
		t.Fatal(err)
	}
	drain(m)
	if strings.Contains(m.View(), "blocked") {
		t.Errorf("dependent still blocked after its dependency completed:\n%s", m.View())
	}
}

// TestModelShowsVerificationFlag is ADR 0016's portal gate: a plan's
// closing check is visible as a check in the queue view, not just in its
// record metadata.
func TestModelShowsVerificationFlag(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	m := NewModel(tport)
	_ = m.Init()
	showList(m)

	check := th("verify-abcd1234", 5)
	check.Metadata = map[string]string{thought.MetadataRole: thought.RoleVerification}
	if err := q.Enqueue(check); err != nil {
		t.Fatal(err)
	}
	drain(m)

	obj, ok := m.items["verify-abcd1234"]
	if !ok {
		t.Fatalf("verification row missing:\n%s", m.View())
	}
	if v, _ := obj.Fields["verification"].(bool); !v {
		t.Fatal("verification flag not derived from the record metadata")
	}
	if !strings.Contains(m.View(), "V ") {
		t.Errorf("verification flag not rendered:\n%s", m.View())
	}
}

// ── descriptor-driven views (NAVI-384) ───────────────────────────────────

// multiSurface exposes a thought type (with a chat view) and a todo type
// (detail only), so the type switcher, the detail screen, and generic action
// dispatch are exercised without a navi.
type multiSurface struct {
	q          *thought.Queue
	todos      []object.Object
	transcript []object.Object
	mu         sync.Mutex
	acted      []string
}

func (s *multiSurface) Types() ([]object.Type, error) {
	return []object.Type{
		{
			Name: "thought", Label: "Thought", ID: "id",
			Fields: []object.Field{
				{Name: "id", Kind: object.KindString, Section: "identity"},
				{Name: "prompt", Label: "Prompt", Kind: object.KindText, Section: "core"},
				{Name: "status", Kind: object.KindEnum, Section: "state"},
			},
			Details: []object.Detail{{Name: "transcript", Type: "entry", Key: "thought_id"}},
			Actions: []object.Action{
				{Name: "pause", Label: "Pause"}, {Name: "stop", Label: "Stop"},
				{Name: "bump", Label: "Bump"},
				{Name: "end", Label: "End conversation", Confirm: true},
				{Name: "respond", Label: "Respond"},
			},
			Views: []object.View{
				{Kind: object.ViewList, Columns: []string{"id", "prompt", "status"}},
				{Kind: object.ViewChat, Label: "Conversation", Detail: "transcript"},
			},
		},
		{
			Name: "todo", Label: "Todo", ID: "id",
			Fields: []object.Field{
				{Name: "id", Kind: object.KindString, Section: "identity"},
				{Name: "text", Label: "Text", Kind: object.KindText, Section: "core"},
				{Name: "status", Kind: object.KindEnum, Section: "state"},
			},
			Actions: []object.Action{{Name: "complete", Label: "Complete", Confirm: true}},
			Views: []object.View{
				{Kind: object.ViewList, Columns: []string{"text", "status"}},
				{Kind: object.ViewDetail, Sections: []object.Section{{Name: "core", Label: "Task"}}},
			},
		},
	}, nil
}

func (s *multiSurface) List(typeName string, _ object.Query) ([]object.Object, string, error) {
	switch typeName {
	case "thought":
		objs := []object.Object{}
		for _, t := range s.q.GetThoughts() {
			objs = append(objs, object.Object{Type: "thought", ID: t.ID, Fields: map[string]any{
				"id": t.ID, "prompt": t.Prompt, "status": string(t.Status),
			}})
		}
		return objs, "", nil
	case "todo":
		return s.todos, "", nil
	}
	return nil, "", object.ErrUnknownType
}

func (s *multiSurface) Get(typeName, id string) (object.Object, error) {
	objs, _, err := s.List(typeName, object.Query{})
	if err != nil {
		return object.Object{}, err
	}
	for _, o := range objs {
		if o.ID == id {
			return o, nil
		}
	}
	return object.Object{}, object.ErrNotFound
}

func (s *multiSurface) Detail(typeName, id, detail string, _ object.Query) ([]object.Object, string, error) {
	if typeName != "thought" {
		return nil, "", object.ErrUnknownType
	}
	if detail != "transcript" {
		return nil, "", object.ErrUnknownDetail
	}
	return s.transcript, "", nil
}

// Act records the dispatch and then performs it on the real queue, so a test
// can assert BOTH that the model chose the right verb for the right object and
// that the effect actually landed. A recorder that only records would let a
// model dispatch a verb the surface would have rejected and still pass.
func (s *multiSurface) Act(typeName, id, action string, args map[string]any) error {
	s.mu.Lock()
	s.acted = append(s.acted, typeName+"/"+id+"/"+action)
	s.mu.Unlock()
	if typeName != "thought" {
		return nil
	}
	return queueSurface{q: s.q}.Act(typeName, id, action, args)
}

func (s *multiSurface) Watch(int) ([]object.Delta, int, bool, error) { return nil, 0, false, nil }

// Notify implements object.Notifier.
func (s *multiSurface) Notify() <-chan struct{} { return neverWake }

// newMultiModel builds a model whose transport serves s.
func newMultiModel(t *testing.T, q *thought.Queue, s object.Surface) *tuiModel {
	t.Helper()
	broker := portal.NewBroker()
	q.OnEvent(func(ev thought.Event) { broker.Publish(portal.QueueEvent(ev)) })
	tr, err := NewInProcess(portal.Deps{ThoughtSystem: q, Observation: broker, Objects: s})
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(tr)
	_ = m.Init()
	return m
}

// TestModelSwitchesTypesAndOpensDetail is the toolkit's list/detail gate: the
// list renders whichever type is selected from that type's declared columns,
// and a type without a chat view opens its sectioned detail.
func TestModelSwitchesTypesAndOpensDetail(t *testing.T) {
	q := newQueue(t)
	s := &multiSurface{q: q, todos: []object.Object{{Type: "todo", ID: "td1", Fields: map[string]any{
		"id": "td1", "text": "ship the toolkit", "status": "pending"}}}}
	m := newMultiModel(t, q, s)

	if err := q.Enqueue(th("t1", 4)); err != nil {
		t.Fatal(err)
	}
	m.refreshList()
	showList(m)
	if !strings.Contains(m.View(), "task t1") {
		t.Fatalf("thought list missing:\n%s", m.View())
	}

	// `t` selects the next exposed type and renders ITS declared columns.
	keyRunes(t, m, "t")
	if m.typeIdx != 1 {
		t.Fatalf("typeIdx = %d, want 1", m.typeIdx)
	}
	if !strings.Contains(m.View(), "ship the toolkit") {
		t.Fatalf("todo list missing:\n%s", m.View())
	}
	if strings.Contains(m.View(), "task t1") {
		t.Fatalf("the todo list still renders thoughts:\n%s", m.View())
	}

	// enter opens the sectioned detail for a type with no chat view, with the
	// actions its descriptor grants.
	keyEnter(m)
	if m.mode != ModeDetail || m.detail == nil {
		t.Fatalf("mode = %q, want detail", m.mode)
	}
	detail := m.View()
	for _, want := range []string{"ship the toolkit", "Task", "complete!"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("detail view missing %q:\n%s", want, detail)
		}
	}

	// The back key returns to the list.
	keyRunes(t, m, "l")
	if m.mode != ModeList {
		t.Fatalf("mode = %q, want list", m.mode)
	}
}

// TestModelOpensChatFromTheTranscript is the acceptance gate: opening a
// thought renders its persisted conversation through the surface, so a
// completed thought opened after the fact shows what happened.
func TestModelOpensChatFromTheTranscript(t *testing.T) {
	q := newQueue(t)
	s := &multiSurface{q: q, transcript: []object.Object{
		{Type: "entry", ID: "e1", Fields: map[string]any{"role": "user", "message": "what is the answer"}},
		{Type: "entry", ID: "e2", Fields: map[string]any{"role": "assistant", "message": "the answer is 42"}},
		{Type: "entry", ID: "e3", Fields: map[string]any{"role": "assistant", "tool_name": "calc", "tool_input": `{"expr":"6*7"}`}},
		{Type: "entry", ID: "e4", Fields: map[string]any{"role": "tool", "tool_name": "calc", "message": "42"}},
	}}
	m := newMultiModel(t, q, s)
	if err := q.Enqueue(th("late", 4)); err != nil {
		t.Fatal(err)
	}
	m.refreshList()
	showList(m)
	m.sel = 0

	keyEnter(m)
	if m.mode != ModeLive || m.liveID != "late" {
		t.Fatalf("mode = %q id = %q, want the chat view", m.mode, m.liveID)
	}
	// A full transcript needs vertical room: the chrome (tabs, header, two
	// hairlines, composer, footer) leaves little body on the 80x24 default, and
	// a following viewport scrolls the first turn away.
	resize(m, 100, 40)
	view := m.View()
	for _, want := range []string{"what is the answer", "the answer is 42", "calc", `{"expr":"6*7"}`, "42"} {
		if !strings.Contains(view, want) {
			t.Fatalf("chat view missing %q:\n%s", want, view)
		}
	}
}

// TestModelDispatchesDeclaredActions is the toolkit's action gate: an action
// key reaches the surface as a declared action, not a hardcoded verb.
func TestModelDispatchesDeclaredActions(t *testing.T) {
	q := newQueue(t)
	s := &multiSurface{q: q}
	m := newMultiModel(t, q, s)
	if err := q.Enqueue(th("t1", 4)); err != nil {
		t.Fatal(err)
	}
	// `pause` applies to a RUNNING thought (the guard the menu and the plain
	// letters share), so the thought is claimed before the key is pressed.
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	m.refreshList()
	showList(m)
	m.sel = 0

	keyRunes(t, m, "s") // pause
	keyRunes(t, m, "p") // bump (carries its declared priority argument)

	s.mu.Lock()
	acted := append([]string(nil), s.acted...)
	s.mu.Unlock()
	if len(acted) != 2 || acted[0] != "thought/t1/pause" || acted[1] != "thought/t1/bump" {
		t.Fatalf("surface saw %v, want thought/t1/pause then thought/t1/bump", acted)
	}
}

// lateTypesSurface serves descriptors only after a few calls, the way a remote
// surface does while its client fetches /_types in the background.
type lateTypesSurface struct {
	queueSurface
	mu    *int
	after int
}

func (s lateTypesSurface) Types() ([]object.Type, error) {
	if *s.mu < s.after {
		*s.mu++
		return nil, nil
	}
	return s.queueSurface.Types()
}

// TestModelRetriesTypesUntilTheSurfaceAnswers pins the remote start-up path: a
// surface whose descriptors are not there yet must not leave the list empty
// forever — the model retries on each feed tick.
func TestModelRetriesTypesUntilTheSurfaceAnswers(t *testing.T) {
	q := newQueue(t)
	broker := portal.NewBroker()
	q.OnEvent(func(ev thought.Event) { broker.Publish(portal.QueueEvent(ev)) })
	calls := 0
	tr, err := NewInProcess(portal.Deps{
		ThoughtSystem: q, Observation: broker,
		Objects: lateTypesSurface{queueSurface: queueSurface{q: q}, mu: &calls, after: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(tr)
	_ = m.Init()
	showList(m)
	if err := q.Enqueue(th("t1", 4)); err != nil {
		t.Fatal(err)
	}
	if len(m.types) != 0 {
		t.Fatalf("types = %+v, want none on the first call", m.types)
	}

	// Each pushed feed batch retries the descriptor load.
	for i := 0; i < 5 && len(m.types) == 0; i++ {
		m.applyFeed(feedMsg{})
	}
	if len(m.types) == 0 {
		t.Fatal("descriptors never arrived")
	}
	if !strings.Contains(m.View(), "task t1") {
		t.Fatalf("list did not populate once descriptors arrived:\n%s", m.View())
	}
}

// TestRemoteClientRendersTheQueueThroughTheGateway is the operator's scenario:
// a client attached to a served gateway must render the HOST's queue, with the
// descriptors fetched over the wire. It fails if the model goes idle before the
// descriptors arrive.
func TestRemoteClientRendersTheQueueThroughTheGateway(t *testing.T) {
	addr := portalFreePort(t)
	rt := newPortalHarness(t, allowAllAuth{})

	ln, lerr := net.Listen("tcp", addr)
	if lerr != nil {
		t.Fatal(lerr)
	}
	srv := &http.Server{Addr: addr, Handler: gateway.Handler(rt.Control, rt.Observation, rt.Surface, portal.AllowAllAuthenticator(principal.MustParse("service:test"))), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	time.Sleep(200 * time.Millisecond)

	if err := rt.Queue.Enqueue(th("remote-q", 4)); err != nil {
		t.Fatal(err)
	}
	rport, err := NewRemote("http://"+addr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rport.Close()
	m := NewModel(rport)
	_ = m.Init()
	showList(m)

	// NewRemote returned only once the opening snapshot arrived, so the
	// descriptors are ready before the first render — no polling, no retry.
	if len(m.types) == 0 {
		t.Fatal("the opening snapshot did not deliver the descriptors")
	}
	if !strings.Contains(m.View(), "remote-q") {
		t.Fatalf("the remote client did not render the host's queue:\n%s", m.View())
	}
}

// TestPortalControlGoesThroughTheSurface pins the one write path (ADR 0019
// decision 7): the TUI's portal.Portal methods dispatch declared actions
// through the object surface rather than a transport verb set, so a new
// transport implements no second verb path.
func TestPortalControlGoesThroughTheSurface(t *testing.T) {
	q := newQueue(t)
	tport, _ := newInProcess(t, q)
	if err := q.Enqueue(th("pc1", 4)); err != nil {
		t.Fatal(err)
	}
	p := &Portal{done: make(chan error, 1)}
	p.tr = tport // same package: the transport Start would have built

	if err := p.Steer(portal.Actor{Who: principal.MustParse("service:test")}, "pc1", "steered via portal"); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if got, _ := q.GetThought("pc1"); !strings.Contains(got.Context, "steered via portal") {
		t.Fatalf("steer did not land: %q", got.Context)
	}
	if err := p.BumpPriority(portal.Actor{Who: principal.MustParse("service:test")}, "pc1", 2); err != nil {
		t.Fatalf("BumpPriority: %v", err)
	}
	if got, _ := q.GetThought("pc1"); got.Priority != 2 {
		t.Fatalf("priority = %d, want 2", got.Priority)
	}
	if err := p.Cancel(portal.Actor{Who: principal.MustParse("service:test")}, "pc1"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if got, _ := q.GetThought("pc1"); got.Status != thought.ThoughtCancelled {
		t.Fatalf("status = %q, want cancelled", got.Status)
	}

	// An undeclared action is refused by the surface rather than ignored.
	if err := p.act("pc1", "frobnicate", nil); err == nil {
		t.Fatal("an undeclared action must be refused")
	}
	// A missing surface is an error, not a silent no-op.
	empty := &Portal{done: make(chan error, 1)}
	if err := empty.Steer(portal.Actor{Who: principal.MustParse("service:test")}, "pc1", "hi"); err == nil {
		t.Fatal("control without a transport must fail")
	}
}
