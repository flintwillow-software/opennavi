package thought

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// ── foreground conversation lifecycle (NAVI-664, ADR 0050) ──────────────

// conversationThought builds a pending conversation: a thought carrying the
// conversation role (ADR 0050 decision 9). Enqueue normalizes it to
// Foreground, so the interactive lane follows automatically.
func conversationThought(id string, prio int) *Thought {
	return &Thought{
		ID:       id,
		Prompt:   "conversation " + id,
		Priority: prio,
		Status:   ThoughtPending,
		Metadata: map[string]string{MetadataRole: RoleConversation},
	}
}

// claimOne claims exactly one thought through Dequeue.
func claimOne(t *testing.T, q *Queue) *Thought {
	t.Helper()
	got, ok := q.Dequeue()
	if !ok {
		t.Fatal("expected a claimable thought")
	}
	return got
}

// awaitInput ends a claimed conversation's turn with no unconsumed input and
// asserts it landed dormant in awaiting_input.
func awaitInput(t *testing.T, q *Queue, id string) {
	t.Helper()
	if err := q.EndTurn(id, "turn done"); err != nil {
		t.Fatalf("EndTurn(%s): %v", id, err)
	}
	got, err := q.GetThought(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtAwaitingInput {
		t.Fatalf("thought %s status = %q, want awaiting_input", id, got.Status)
	}
}

// TestRespondWakesAwaitingConversation covers the Respond contract (ADR 0050
// decision 6): append to Context, awaiting_input → pending, keep the thought's
// own priority, persist, and emit the wake plus delivery ack.
func TestRespondWakesAwaitingConversation(t *testing.T) {
	st := NewMemoryStore()
	q, err := NewQueue(Config{
		MaxConcurrent:  2,
		SlotExhaustion: PolicyQueue,
		FlushInterval:  -1, // legacy sync so the markDirty write is observable
	}, st)
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Enqueue(conversationThought("conv", 3)); err != nil {
		t.Fatal(err)
	}
	if claimed := claimOne(t, q); claimed.ID != "conv" {
		t.Fatalf("claimed %q, want conv", claimed.ID)
	}
	awaitInput(t, q, "conv")

	rec := &routeRecorder{}
	q.OnEvent(rec.record)

	if err := q.Respond("conv", "follow-up"); err != nil {
		t.Fatalf("Respond(awaiting): %v", err)
	}

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtPending {
		t.Fatalf("status after Respond = %q, want pending", got.Status)
	}
	if got.Priority != 3 {
		t.Fatalf("priority after Respond = %d, want 3 (keeps its own priority)", got.Priority)
	}
	if !strings.Contains(got.Context, "follow-up") {
		t.Fatalf("Respond did not append to Context: %q", got.Context)
	}
	if got.SlotID != "" || got.WorkerID != "" {
		t.Fatalf("woken conversation must hold no slot/worker yet: %+v", got)
	}

	// Persisted state carries the woken message and status (dirty-marked).
	persisted, err := st.LoadThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Status != ThoughtPending || !strings.Contains(persisted.Context, "follow-up") {
		t.Fatalf("persisted after Respond = %+v, want pending with message", persisted)
	}

	var wake, ack bool
	for _, ev := range rec.allEvents() {
		switch ev.Kind {
		case EventResumed:
			if ev.ThoughtID == "conv" {
				wake = true
			}
		case EventMessageRouted:
			if ev.ThoughtID == "conv" && ev.Delivery == string(PathRespond) && ev.Detail == Delivered {
				ack = true
			}
		}
	}
	if !wake {
		t.Error("Respond did not emit the wake event (EventResumed)")
	}
	if !ack {
		t.Error("Respond did not emit the delivery ack (EventMessageRouted, path respond)")
	}
}

// TestRespondWakesAtOwnPriorityAndArrivalPosition: waking is not a priority
// change and does not jump the band — the woken conversation is ordered by the
// existing (priority, created_at) comparator (ADR 0035 decision 4).
func TestRespondWakesAtOwnPriorityAndArrivalPosition(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 4, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}

	older := conversationThought("older", 4)
	older.CreatedAt = time.Now().UTC().Add(-2 * time.Hour)
	newer := conversationThought("newer", 4)
	newer.CreatedAt = time.Now().UTC().Add(-1 * time.Hour)
	for _, th := range []*Thought{older, newer} {
		if err := q.Enqueue(th); err != nil {
			t.Fatal(err)
		}
	}
	// Claim both so each can finish a turn and rest in awaiting_input.
	if first := claimOne(t, q); first.ID != "older" {
		t.Fatalf("first claim = %q, want older", first.ID)
	}
	if second := claimOne(t, q); second.ID != "newer" {
		t.Fatalf("second claim = %q, want newer", second.ID)
	}
	awaitInput(t, q, "older")
	awaitInput(t, q, "newer")

	// A lower-priority (numerically higher) thought queued behind them, older
	// arrival than both but a later band.
	lower := newThought("lower", 6)
	lower.CreatedAt = time.Now().UTC().Add(-3 * time.Hour)
	if err := q.Enqueue(lower); err != nil {
		t.Fatal(err)
	}

	// Wake the newer conversation first; the earlier arrival still goes first
	// within the band, and both outrank the lower band.
	if err := q.Respond("newer", "msg newer"); err != nil {
		t.Fatalf("Respond(newer): %v", err)
	}
	if err := q.Respond("older", "msg older"); err != nil {
		t.Fatalf("Respond(older): %v", err)
	}

	gotOlder, _ := q.GetThought("older")
	gotNewer, _ := q.GetThought("newer")
	if gotOlder.Priority != 4 || gotNewer.Priority != 4 {
		t.Fatalf("wake changed priority: older=%d newer=%d, want 4/4", gotOlder.Priority, gotNewer.Priority)
	}

	for _, want := range []string{"older", "newer", "lower"} {
		claimed := claimOne(t, q)
		if claimed.ID != want {
			t.Fatalf("claim = %q, want %q", claimed.ID, want)
		}
	}
}

// TestRespondRejectedOutsideAwaitingInput: Respond validates the lifecycle
// state, returns a lifecycle error naming the state, and leaves the thought
// untouched.
func TestRespondRejectedOutsideAwaitingInput(t *testing.T) {
	cases := []struct {
		name  string
		state ThoughtStatus
		setup func(t *testing.T, q *Queue, id string)
	}{
		{
			name:  "pending",
			state: ThoughtPending,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "running",
			state: ThoughtRunning,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
			},
		},
		{
			name:  "paused",
			state: ThoughtPaused,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
				if err := q.PauseWithCheckpoint(id, nil); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "failed",
			state: ThoughtFailed,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
				if err := q.Fail(id, "boom"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "complete",
			state: ThoughtComplete,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
				if err := q.Complete(id, "done"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "cancelled",
			state: ThoughtCancelled,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				if err := q.Cancel(id); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
			if err != nil {
				t.Fatal(err)
			}
			c.setup(t, q, "t1")

			before, err := q.GetThought("t1")
			if err != nil {
				t.Fatal(err)
			}
			if before.Status != c.state {
				t.Fatalf("test setup: status = %q, want %q", before.Status, c.state)
			}

			err = q.Respond("t1", "should-not-land")
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("Respond from %s: err = %v, want ErrInvalidTransition", c.state, err)
			}
			if !strings.Contains(err.Error(), string(c.state)) {
				t.Fatalf("Respond error %q does not name state %q", err.Error(), c.state)
			}

			after, err := q.GetThought("t1")
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != before.Status || after.Context != before.Context || after.Priority != before.Priority {
				t.Fatalf("rejected Respond mutated the thought: before=%+v after=%+v", before, after)
			}
			if strings.Contains(after.Context, "should-not-land") {
				t.Fatalf("rejected Respond appended to Context: %q", after.Context)
			}
		})
	}

	t.Run("unknown", func(t *testing.T) {
		q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		if err := q.Respond("ghost", "hello"); !errors.Is(err, ErrThoughtNotFound) {
			t.Fatalf("Respond(unknown): err = %v, want ErrThoughtNotFound", err)
		}
	})
}

// TestConversationHoldsNoSlotInAwaitingInput: entering awaiting_input frees
// the slot (like park does), and an awaiting conversation cannot be claimed by
// Dequeue even with a free slot (ADR 0050 decisions 3 and 8).
func TestConversationHoldsNoSlotInAwaitingInput(t *testing.T) {
	q, err := NewQueue(Config{
		MaxConcurrent:     1,
		ForegroundSlots:   1,
		SlotExhaustion:    PolicyQueue,
		ReconcileInterval: -1,
	}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimed := claimOne(t, q)
	if claimed.SlotID == "" {
		t.Fatal("a running conversation must hold its slot")
	}
	slots := q.Slots()
	if len(slots) != 1 || !slots[0].Foreground || slots[0].ThoughtID != "conv" {
		t.Fatalf("conversation did not claim the foreground slot: %+v", slots)
	}

	awaitInput(t, q, "conv")

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.SlotID != "" || got.WorkerID != "" {
		t.Fatalf("awaiting conversation still carries slot/worker: %+v", got)
	}
	for _, s := range q.Slots() {
		if s.ThoughtID != "" {
			t.Fatalf("awaiting conversation still holds slot: %+v", s)
		}
	}
	// Awaiting is non-claimable even though the slot is free.
	if t1, ok := q.Dequeue(); ok {
		t.Fatalf("awaiting conversation was claimed: %+v", t1)
	}

	// The freed slot is genuinely available to the next interactive thought.
	next := &Thought{ID: "next", Prompt: "next", Priority: 4, Status: ThoughtPending, Foreground: true}
	if err := q.Enqueue(next); err != nil {
		t.Fatal(err)
	}
	if gotNext := claimOne(t, q); gotNext.ID != "next" {
		t.Fatalf("claimed %q, want next (the freed slot)", gotNext.ID)
	}
}

// TestConversationMidRunInputAutoContinues: input arriving while running
// appends to Context and marks unconsumed; at turn end the conversation
// auto-continues to pending instead of going dormant. A later turn with no new
// input ends in awaiting_input. No steering bridge is registered, proving the
// Context append is the durable delivery path.
func TestConversationMidRunInputAutoContinues(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q) // running; no steering router wired

	path, err := q.RouteMessageWithPath("conv", "msg-2")
	if err != nil {
		t.Fatalf("RouteMessage(running conversation without bridge): %v", err)
	}
	if path != PathContextAppend {
		t.Fatalf("path = %q, want context-append", path)
	}
	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtRunning {
		t.Fatalf("mid-run message changed status: %q", got.Status)
	}
	if !strings.Contains(got.Context, "msg-2") {
		t.Fatalf("mid-run message not appended to Context: %q", got.Context)
	}

	if err := q.EndTurn("conv", "answer 1"); err != nil {
		t.Fatalf("EndTurn(conversation with unconsumed input): %v", err)
	}
	got, err = q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtPending {
		t.Fatalf("status after turn end with unconsumed input = %q, want pending (auto-continue)", got.Status)
	}
	if got.Priority != 4 {
		t.Fatalf("auto-continue changed priority: %d", got.Priority)
	}
	if got.SlotID != "" || got.WorkerID != "" {
		t.Fatalf("auto-continued conversation kept slot/worker: %+v", got)
	}

	// Next turn claims it again and sees the mid-run message in its Context.
	again := claimOne(t, q)
	if again.ID != "conv" || !strings.Contains(again.Context, "msg-2") {
		t.Fatalf("auto-continued claim = %+v, want conv carrying msg-2", again)
	}
	// No input during this turn: it now rests in awaiting_input.
	awaitInput(t, q, "conv")
	if t1, ok := q.Dequeue(); ok {
		t.Fatalf("awaiting conversation was claimed: %+v", t1)
	}
}

// TestPoolConversationEndsAwaitingInput: the worker's normal turn-end path is
// no longer unconditionally Complete for a conversation — it rests in
// awaiting_input after one turn and does not loop.
func TestPoolConversationEndsAwaitingInput(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	calls := 0
	p := NewPool(q, RunnerFunc(func(_ context0, t *Thought) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return nil
	}), 1)
	p.Start()
	defer p.StopAndWait()

	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		got, err := q.GetThought("conv")
		return err == nil && got.Status == ThoughtAwaitingInput
	}, "conversation should end its turn in awaiting_input")

	mu.Lock()
	n := calls
	mu.Unlock()
	if n != 1 {
		t.Fatalf("runner calls = %d, want 1 (no auto-continue without new input)", n)
	}
}

// TestPoolConversationAutoContinuesOnMidRunInput: with a real worker pool, a
// message routed mid-turn appends to Context and the conversation
// auto-continues into a second turn, then rests in awaiting_input.
func TestPoolConversationAutoContinuesOnMidRunInput(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	p := NewPool(q, RunnerFunc(func(_ context0, t *Thought) error {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			started <- struct{}{}
			<-release
		}
		return nil
	}), 1)
	p.Start()
	defer p.StopAndWait()

	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("runner never started the conversation turn")
	}

	path, err := q.RouteMessageWithPath("conv", "second message")
	if err != nil {
		t.Fatalf("RouteMessage mid-run: %v", err)
	}
	if path != PathContextAppend {
		t.Fatalf("path = %q, want context-append", path)
	}
	close(release)

	waitFor(t, func() bool {
		got, err := q.GetThought("conv")
		mu.Lock()
		n := calls
		mu.Unlock()
		return err == nil && n == 2 && got.Status == ThoughtAwaitingInput
	}, "conversation should auto-continue into a second turn then rest in awaiting_input")

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Context, "second message") {
		t.Fatalf("conversation never saw the mid-run message: %q", got.Context)
	}
}

// TestRouteMessageWakesAwaitingConversation: a routed message to an awaiting
// conversation takes the Respond delivery path (live state, not rejected).
func TestRouteMessageWakesAwaitingConversation(t *testing.T) {
	q, _ := routeQueue(t)
	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	awaitInput(t, q, "conv")

	rec := watchRouted(q)
	path, err := q.RouteMessageWithPath("conv", "wake up")
	if err != nil {
		t.Fatalf("RouteMessage(awaiting): %v", err)
	}
	if path != PathRespond {
		t.Fatalf("path = %q, want %q", path, PathRespond)
	}
	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtPending {
		t.Fatalf("status after routed wake = %q, want pending", got.Status)
	}
	if !strings.Contains(got.Context, "wake up") {
		t.Fatalf("routed wake did not append to Context: %q", got.Context)
	}
	ack := lastRouted(t, rec.list())
	if ack.ThoughtID != "conv" || ack.Delivery != string(PathRespond) || ack.Detail != Delivered {
		t.Fatalf("ack = %+v, want respond/delivered", ack)
	}
	if claimed := claimOne(t, q); claimed.ID != "conv" {
		t.Fatalf("claimed %q, want conv", claimed.ID)
	}
}

// TestConversationRoleMarker: IsConversation is the role marker (ADR 0050
// decision 9), and Enqueue normalizes a conversation to Foreground: true so
// the interactive lane follows automatically.
func TestConversationRoleMarker(t *testing.T) {
	cases := []struct {
		name    string
		thought *Thought
		want    bool
	}{
		{"nil", nil, false},
		{"no metadata", &Thought{ID: "a"}, false},
		{"unrelated role", &Thought{ID: "b", Metadata: map[string]string{MetadataRole: RoleVerification}}, false},
		{"memory cleanup", &Thought{ID: "c", Metadata: map[string]string{MetadataRole: RoleMemoryCleanup}}, false},
		{"conversation", &Thought{ID: "d", Metadata: map[string]string{MetadataRole: RoleConversation}}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.thought.IsConversation(); got != c.want {
				t.Fatalf("IsConversation() = %v, want %v", got, c.want)
			}
		})
	}

	t.Run("enqueue sets foreground", func(t *testing.T) {
		q, err := NewQueue(Config{
			MaxConcurrent:     1,
			ForegroundSlots:   1,
			SlotExhaustion:    PolicyQueue,
			ReconcileInterval: -1,
		}, NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		conv := conversationThought("conv", 4)
		if conv.Foreground {
			t.Fatal("test setup: conversation constructed without Foreground")
		}
		if err := q.Enqueue(conv); err != nil {
			t.Fatal(err)
		}
		got, err := q.GetThought("conv")
		if err != nil {
			t.Fatal(err)
		}
		if !got.Foreground {
			t.Fatal("Enqueue did not normalize a conversation to Foreground: true")
		}
		if !got.IsConversation() {
			t.Fatal("conversation role lost through Enqueue")
		}
		// The foreground reservation follows automatically: with the only
		// (foreground) slot free, the conversation can claim it.
		claimed := claimOne(t, q)
		slots := q.Slots()
		if claimed.ID != "conv" || claimed.SlotID == "" || !slots[0].Foreground || slots[0].ThoughtID != "conv" {
			t.Fatalf("conversation did not claim the reserved foreground slot: claimed=%+v slots=%+v", claimed, slots)
		}

		// A one-shot foreground thought has no conversation role, and a plain
		// thought stays non-foreground.
		oneShot := &Thought{ID: "one-shot", Prompt: "x", Priority: 4, Foreground: true}
		plain := &Thought{ID: "plain", Prompt: "x", Priority: 4}
		for _, th := range []*Thought{oneShot, plain} {
			if err := q.Enqueue(th); err != nil {
				t.Fatal(err)
			}
		}
		gotOne, _ := q.GetThought("one-shot")
		if gotOne.IsConversation() || !gotOne.Foreground {
			t.Fatalf("one-shot foreground thought mutated: %+v", gotOne)
		}
		gotPlain, _ := q.GetThought("plain")
		if gotPlain.IsConversation() || gotPlain.Foreground {
			t.Fatalf("plain thought mutated: %+v", gotPlain)
		}
	})
}

// TestRecoverAdoptsAwaitingInputAsAwaiting: crash recovery adopts an
// awaiting_input row as a dormant awaiting conversation — not as claimable
// pending work (ADR 0050 decision 8).
func TestRecoverAdoptsAwaitingInputAsAwaiting(t *testing.T) {
	st := NewMemoryStore()
	if err := st.SaveThought(&Thought{
		ID:         "conv",
		Prompt:     "chat",
		Priority:   4,
		Status:     ThoughtAwaitingInput,
		Foreground: true,
		Metadata:   map[string]string{MetadataRole: RoleConversation},
		SlotID:     "slot-1",
		WorkerID:   "worker-1",
	}); err != nil {
		t.Fatal(err)
	}

	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, st)
	if err != nil {
		t.Fatal(err)
	}

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtAwaitingInput {
		t.Fatalf("recovered status = %q, want awaiting_input", got.Status)
	}
	if got.SlotID != "" || got.WorkerID != "" {
		t.Fatalf("recovered awaiting conversation kept slot/worker: %+v", got)
	}
	if t1, ok := q.Dequeue(); ok {
		t.Fatalf("recovered awaiting conversation is claimable: %+v", t1)
	}
	for _, s := range q.Slots() {
		if s.ThoughtID != "" {
			t.Fatalf("recovered awaiting conversation holds a slot: %+v", s)
		}
	}

	// It is still wakable through Respond.
	if err := q.Respond("conv", "hello"); err != nil {
		t.Fatalf("Respond after recovery: %v", err)
	}
	if claimed := claimOne(t, q); claimed.ID != "conv" {
		t.Fatalf("claimed %q, want conv", claimed.ID)
	}
}

// TestReconcileAdoptsAwaitingInputAsAwaiting: the reconcile default trap is
// closed explicitly — an externally written awaiting_input row is adopted
// dormant, not resurrected as pending.
func TestReconcileAdoptsAwaitingInputAsAwaiting(t *testing.T) {
	st := newExtStore()
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 1}, st)
	defer stop()

	extWrite(st, &Thought{
		ID:         "ext-conv",
		Prompt:     "chat",
		Priority:   4,
		Status:     ThoughtAwaitingInput,
		Foreground: true,
		Metadata:   map[string]string{MetadataRole: RoleConversation},
		SlotID:     "slot-x",
		WorkerID:   "worker-dead",
	})

	// Assert in-memory adoption (GetThought falls back to the store for
	// unknown ids, which would mask a missing adoption).
	waitReconcile(t, 2*time.Second, func() bool {
		for _, tt := range q.GetThoughts() {
			if tt.ID == "ext-conv" && tt.Status == ThoughtAwaitingInput && tt.SlotID == "" {
				return true
			}
		}
		return false
	}, "awaiting conversation external adoption")

	if t1, ok := q.Dequeue(); ok {
		t.Fatalf("adopted awaiting conversation is claimable: %+v", t1)
	}
	for _, s := range q.Slots() {
		if s.ThoughtID != "" {
			t.Fatalf("adopted awaiting conversation holds a slot: %+v", s)
		}
	}

	if err := q.Respond("ext-conv", "hello"); err != nil {
		t.Fatalf("Respond after adoption: %v", err)
	}
	if claimed := claimOne(t, q); claimed.ID != "ext-conv" {
		t.Fatalf("claimed %q, want ext-conv", claimed.ID)
	}
}

// TestCancelRejectsAwaitingConversation: awaiting_input is not cancelled —
// ADR 0050 decision 8 says cancel is not a conversation's close path.
func TestCancelRejectsAwaitingConversation(t *testing.T) {
	q, _ := routeQueue(t)
	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	awaitInput(t, q, "conv")

	if err := q.Cancel("conv"); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Cancel(awaiting) err = %v, want ErrInvalidTransition", err)
	}
	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtAwaitingInput {
		t.Fatalf("status after rejected cancel = %q, want awaiting_input", got.Status)
	}
	// Still wakeable after the refused cancel.
	if err := q.Respond("conv", "still here"); err != nil {
		t.Fatalf("Respond after refused cancel: %v", err)
	}
}

// TestDeleteAwaitingConversation: an awaiting conversation is a dormant
// record like paused — removable, with the prior status in the delete ack.
func TestDeleteAwaitingConversation(t *testing.T) {
	q, _ := routeQueue(t)
	rec := &routeRecorder{}
	q.OnEvent(rec.record)

	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	awaitInput(t, q, "conv")

	if err := q.Delete("conv"); err != nil {
		t.Fatalf("Delete(awaiting): %v", err)
	}
	if _, err := q.GetThought("conv"); !errors.Is(err, ErrThoughtNotFound) {
		t.Fatalf("GetThought after delete: err = %v, want ErrThoughtNotFound", err)
	}
	var deleted []Event
	for _, ev := range rec.allEvents() {
		if ev.Kind == EventDeleted && ev.ThoughtID == "conv" {
			deleted = append(deleted, ev)
		}
	}
	if len(deleted) != 1 || deleted[0].Detail != string(ThoughtAwaitingInput) {
		t.Fatalf("delete ack = %+v, want prior status awaiting_input", deleted)
	}
}

// conversationPreemptSetup runs a lower-priority victim, lets a foreground
// conversation preempt it, parks the victim as a preemption victim, and
// claims the conversation so it is running.
func conversationPreemptSetup(t *testing.T) (*Queue, *routeRecorder) {
	t.Helper()
	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(newThought("victim", 4)); err != nil {
		t.Fatal(err)
	}
	if claimed := claimOne(t, q); claimed.ID != "victim" {
		t.Fatalf("claimed %q, want victim", claimed.ID)
	}
	if err := q.Enqueue(conversationThought("conv", 1)); err != nil {
		t.Fatal(err)
	}
	// The conversation strictly outranks the victim (p1 < p4), so its arrival
	// preempts the victim; the victim yields and the worker parks it with its
	// checkpoint and the handoff floor.
	if err := q.ParkWithHandoff("victim", []byte("cp"), ParkPreempted); err != nil {
		t.Fatalf("park victim: %v", err)
	}
	if claimed := claimOne(t, q); claimed.ID != "conv" {
		t.Fatalf("claimed %q, want conv", claimed.ID)
	}
	victim, err := q.GetThought("victim")
	if err != nil {
		t.Fatal(err)
	}
	if victim.Status != ThoughtPaused || victim.PreemptedBy != "conv" || !victim.IsPreemptionPark() {
		t.Fatalf("victim not a preemption park of conv: %+v", victim)
	}
	rec := &routeRecorder{}
	q.OnEvent(rec.record)
	return q, rec
}

// TestAwaitingInputReleasesPreemptionVictims: resting in awaiting_input with
// no unconsumed input opens the queue back up — the conversation gives up its
// preemption hold and its parked victim resumes to pending and is claimable.
func TestAwaitingInputReleasesPreemptionVictims(t *testing.T) {
	q, rec := conversationPreemptSetup(t)

	if err := q.EndTurn("conv", "turn 1"); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}
	parent, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if parent.Status != ThoughtAwaitingInput {
		t.Fatalf("conversation status = %q, want awaiting_input", parent.Status)
	}

	victim, err := q.GetThought("victim")
	if err != nil {
		t.Fatal(err)
	}
	if victim.Status != ThoughtPending {
		t.Fatalf("victim status = %q, want pending after the preemptor rests in awaiting_input", victim.Status)
	}
	if victim.PreemptedBy != "" || victim.ParkReason != "" {
		t.Fatalf("release edge not cleared: PreemptedBy=%q ParkReason=%q", victim.PreemptedBy, victim.ParkReason)
	}

	var sawAwaiting, sawVictimResumed bool
	for _, ev := range rec.allEvents() {
		switch {
		case ev.Kind == EventAwaitingInput && ev.ThoughtID == "conv":
			sawAwaiting = true
		case ev.Kind == EventResumed && ev.ThoughtID == "victim":
			sawVictimResumed = true
		}
	}
	if !sawAwaiting {
		t.Error("turn end did not emit EventAwaitingInput for the conversation")
	}
	if !sawVictimResumed {
		t.Error("releasing the victim did not emit EventResumed for it")
	}

	// The victim is claimable again (the awaited conversation is dormant).
	claimed := claimOne(t, q)
	if claimed.ID != "victim" {
		t.Fatalf("claimed %q, want the resumed victim", claimed.ID)
	}
	if string(claimed.Checkpoint) != "cp" {
		t.Fatalf("checkpoint lost on release: %q", claimed.Checkpoint)
	}
}

// TestAutoContinueKeepsPreemptionVictimsParked: the auto-continue path (turn
// ends with unconsumed input → pending) keeps the conversation's preemption
// hold — victims stay parked until the conversation completes.
func TestAutoContinueKeepsPreemptionVictimsParked(t *testing.T) {
	q, _ := conversationPreemptSetup(t)

	if err := q.RouteMessage("conv", "more work"); err != nil {
		t.Fatalf("RouteMessage mid-run: %v", err)
	}
	if err := q.EndTurn("conv", "turn 1"); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}
	parent, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if parent.Status != ThoughtPending {
		t.Fatalf("conversation status = %q, want pending (auto-continue)", parent.Status)
	}

	victim, err := q.GetThought("victim")
	if err != nil {
		t.Fatal(err)
	}
	if victim.Status != ThoughtPaused {
		t.Fatalf("victim status = %q, want paused (auto-continue keeps the preemption hold)", victim.Status)
	}
	if victim.PreemptedBy != "conv" {
		t.Fatalf("release edge cleared on auto-continue: PreemptedBy=%q", victim.PreemptedBy)
	}

	// Claiming returns the conversation, not the victim; completing the
	// conversation releases the victim as any preemptor's terminal state does.
	if claimed := claimOne(t, q); claimed.ID != "conv" {
		t.Fatalf("claimed %q, want conv", claimed.ID)
	}
	if err := q.Complete("conv", "done"); err != nil {
		t.Fatal(err)
	}
	victim, err = q.GetThought("victim")
	if err != nil {
		t.Fatal(err)
	}
	if victim.Status != ThoughtPending {
		t.Fatalf("victim status after preemptor completed = %q, want pending", victim.Status)
	}
}

// TestAwaitingConversationKeepsDependentsBlocked: an awaiting conversation is
// not complete, so its children stay blocked behind it until it finishes.
func TestAwaitingConversationKeepsDependentsBlocked(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	child := &Thought{
		ID:        "child",
		Prompt:    "follow-up",
		Priority:  4,
		Status:    ThoughtPending,
		DependsOn: []string{"conv"},
	}
	if err := q.Enqueue(child); err != nil {
		t.Fatalf("Enqueue child: %v", err)
	}

	if err := q.EndTurn("conv", "answer"); err != nil {
		t.Fatalf("EndTurn: %v", err)
	}
	parent, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if parent.Status != ThoughtAwaitingInput {
		t.Fatalf("parent status = %q, want awaiting_input", parent.Status)
	}
	gotChild, err := q.GetThought("child")
	if err != nil {
		t.Fatal(err)
	}
	if gotChild.Status != ThoughtPending {
		t.Fatalf("child status = %q, want pending (blocked, not failed)", gotChild.Status)
	}
	if t1, ok := q.Dequeue(); ok {
		t.Fatalf("child claimed while its parent is awaiting_input: %+v", t1)
	}

	// The parent's completion is what releases the edge, not its dormancy.
	if err := q.Respond("conv", "closing"); err != nil {
		t.Fatal(err)
	}
	if claimed := claimOne(t, q); claimed.ID != "conv" {
		t.Fatalf("claimed %q, want conv", claimed.ID)
	}
	if t1, ok := q.Dequeue(); ok {
		t.Fatalf("child claimed while its parent is still running: %+v", t1)
	}
	if err := q.Complete("conv", "done"); err != nil {
		t.Fatal(err)
	}
	if claimed := claimOne(t, q); claimed.ID != "child" {
		t.Fatalf("claimed %q, want child after parent completed", claimed.ID)
	}
}

// ── explicit close of an awaiting conversation (NAVI-665, ADR 0050) ─────

// TestCloseAwaitingCompletesConversation covers the explicit portal close
// contract (ADR 0050 decision 10): awaiting_input → complete (never
// cancelled), EventCompleted emitted with the closed detail, closed_by
// stamped and persisted, the record moved to terminal (no longer awaiting and
// not claimable), and the last turn's Result preserved.
func TestCloseAwaitingCompletesConversation(t *testing.T) {
	st := NewMemoryStore()
	q, err := NewQueue(Config{
		MaxConcurrent:     1,
		ForegroundSlots:   1,
		SlotExhaustion:    PolicyQueue,
		ReconcileInterval: -1,
		FlushInterval:     -1, // legacy sync so the markDirty write is observable
	}, st)
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	awaitInput(t, q, "conv")

	rec := &routeRecorder{}
	q.OnEvent(rec.record)

	if err := q.CloseAwaiting("conv", "portal"); err != nil {
		t.Fatalf("CloseAwaiting(awaiting): %v", err)
	}

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtComplete {
		t.Fatalf("status after CloseAwaiting = %q, want complete", got.Status)
	}
	if got.Status == ThoughtCancelled {
		t.Fatal("CloseAwaiting must never produce cancelled")
	}
	if got.Metadata[MetadataClosedBy] != "portal" {
		t.Fatalf("closed_by = %q, want portal", got.Metadata[MetadataClosedBy])
	}
	if got.Result != "turn done" {
		t.Fatalf("Result after CloseAwaiting = %q, want the last turn's result preserved", got.Result)
	}
	if got.SlotID != "" || got.WorkerID != "" {
		t.Fatalf("closed conversation holds a slot/worker: %+v", got)
	}

	// The closed record is terminal: it still appears in the snapshot as
	// complete, is gone from awaiting, and Dequeue cannot claim it.
	var sawComplete, sawAwaiting bool
	for _, th := range q.GetThoughts() {
		if th.ID != "conv" {
			continue
		}
		if th.Status == ThoughtComplete {
			sawComplete = true
		}
		if th.Status == ThoughtAwaitingInput {
			sawAwaiting = true
		}
	}
	if !sawComplete || sawAwaiting {
		t.Fatalf("snapshot after close: complete=%v awaiting=%v, want complete only", sawComplete, sawAwaiting)
	}
	if claimed, ok := q.Dequeue(); ok {
		t.Fatalf("closed conversation was claimable: %+v", claimed)
	}

	// Persisted through markDirty: the store row carries status and metadata.
	persisted, err := st.LoadThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if persisted.Status != ThoughtComplete || persisted.Metadata[MetadataClosedBy] != "portal" {
		t.Fatalf("persisted after CloseAwaiting = %+v, want complete with closed_by=portal", persisted)
	}

	var completed, cancelled bool
	for _, ev := range rec.allEvents() {
		if ev.ThoughtID != "conv" {
			continue
		}
		switch ev.Kind {
		case EventCompleted:
			completed = true
			if ev.Detail != DetailClosed {
				t.Errorf("EventCompleted detail = %q, want %q", ev.Detail, DetailClosed)
			}
		case EventCancelled:
			cancelled = true
		}
	}
	if !completed {
		t.Error("CloseAwaiting did not emit EventCompleted")
	}
	if cancelled {
		t.Error("CloseAwaiting emitted EventCancelled; close is complete, never cancelled")
	}
}

// TestCloseAwaitingRejectedOutsideAwaitingInput: the explicit close requires
// awaiting_input — every other state is rejected with a lifecycle error
// naming the state, and the record is not mutated.
func TestCloseAwaitingRejectedOutsideAwaitingInput(t *testing.T) {
	cases := []struct {
		name  string
		state ThoughtStatus
		setup func(t *testing.T, q *Queue, id string)
	}{
		{
			name:  "pending",
			state: ThoughtPending,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "running",
			state: ThoughtRunning,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
			},
		},
		{
			name:  "paused",
			state: ThoughtPaused,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
				if err := q.PauseWithCheckpoint(id, nil); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "failed",
			state: ThoughtFailed,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
				if err := q.Fail(id, "boom"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "complete",
			state: ThoughtComplete,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				claimOne(t, q)
				if err := q.Complete(id, "done"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:  "cancelled",
			state: ThoughtCancelled,
			setup: func(t *testing.T, q *Queue, id string) {
				t.Helper()
				if err := q.Enqueue(newThought(id, 4)); err != nil {
					t.Fatal(err)
				}
				if err := q.Cancel(id); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
			if err != nil {
				t.Fatal(err)
			}
			c.setup(t, q, "t1")

			before, err := q.GetThought("t1")
			if err != nil {
				t.Fatal(err)
			}
			if before.Status != c.state {
				t.Fatalf("test setup: status = %q, want %q", before.Status, c.state)
			}

			err = q.CloseAwaiting("t1", "portal")
			if !errors.Is(err, ErrInvalidTransition) {
				t.Fatalf("CloseAwaiting from %s: err = %v, want ErrInvalidTransition", c.state, err)
			}
			if !strings.Contains(err.Error(), string(c.state)) {
				t.Fatalf("CloseAwaiting error %q does not name state %q", err.Error(), c.state)
			}

			after, err := q.GetThought("t1")
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != before.Status {
				t.Fatalf("rejected CloseAwaiting mutated status: %q -> %q", before.Status, after.Status)
			}
			if _, stamped := after.Metadata[MetadataClosedBy]; stamped {
				t.Fatalf("rejected CloseAwaiting stamped closed_by: %v", after.Metadata)
			}
		})
	}

	t.Run("unknown", func(t *testing.T) {
		q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		if err := q.CloseAwaiting("ghost", "portal"); !errors.Is(err, ErrThoughtNotFound) {
			t.Fatalf("CloseAwaiting(unknown): err = %v, want ErrThoughtNotFound", err)
		}
	})
}

// TestCloseAwaitingRequiresSource: the close records who ended the
// conversation, so a blank source is rejected before any state changes.
func TestCloseAwaitingRequiresSource(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	awaitInput(t, q, "conv")

	rec := &routeRecorder{}
	q.OnEvent(rec.record)

	for _, source := range []string{"", "   "} {
		if err := q.CloseAwaiting("conv", source); err == nil {
			t.Fatalf("CloseAwaiting with source %q succeeded, want rejection", source)
		}
	}
	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtAwaitingInput {
		t.Fatalf("status after rejected close = %q, want awaiting_input", got.Status)
	}
	if _, stamped := got.Metadata[MetadataClosedBy]; stamped {
		t.Fatalf("rejected close stamped closed_by: %v", got.Metadata)
	}
	for _, ev := range rec.allEvents() {
		if ev.ThoughtID == "conv" && ev.Kind == EventCompleted {
			t.Fatal("rejected close emitted EventCompleted")
		}
	}
}

// TestCloseAwaitingReleasesDependents: completing the conversation through
// CloseAwaiting (not merely awaiting) is what releases its children.
func TestCloseAwaitingReleasesDependents(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	if err := q.Enqueue(&Thought{
		ID:        "child",
		Prompt:    "follow-up",
		Priority:  4,
		Status:    ThoughtPending,
		DependsOn: []string{"conv"},
	}); err != nil {
		t.Fatal(err)
	}
	awaitInput(t, q, "conv")
	if claimed, ok := q.Dequeue(); ok {
		t.Fatalf("child claimed while parent is awaiting_input: %+v", claimed)
	}

	if err := q.CloseAwaiting("conv", "portal"); err != nil {
		t.Fatalf("CloseAwaiting: %v", err)
	}
	if claimed := claimOne(t, q); claimed.ID != "child" {
		t.Fatalf("claimed %q, want child after CloseAwaiting completed the parent", claimed.ID)
	}
}

// TestPoolRunsDependentWhenAwaitingConversationClosed: a real worker pool
// wakes on the completion CloseAwaiting emits, so a child released by the
// close runs without any other event (closing happens outside a worker's own
// turn loop, unlike Complete).
func TestPoolRunsDependentWhenAwaitingConversationClosed(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	ran := map[string]int{}
	p := NewPool(q, RunnerFunc(func(_ context0, t *Thought) error {
		mu.Lock()
		ran[t.ID]++
		mu.Unlock()
		return nil
	}), 1)
	p.Start()
	defer p.StopAndWait()

	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		got, err := q.GetThought("conv")
		return err == nil && got.Status == ThoughtAwaitingInput
	}, "conversation should rest in awaiting_input")

	if err := q.Enqueue(&Thought{
		ID: "child", Prompt: "follow-up", Priority: 4,
		Status: ThoughtPending, DependsOn: []string{"conv"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.CloseAwaiting("conv", "portal"); err != nil {
		t.Fatalf("CloseAwaiting: %v", err)
	}
	waitFor(t, func() bool {
		got, err := q.GetThought("child")
		mu.Lock()
		n := ran["child"]
		mu.Unlock()
		return err == nil && got.Status == ThoughtComplete && n == 1
	}, "child should run once CloseAwaiting completes its parent")
}

// TestAwaitingConversationIsNotSweptByReconcileOrTime: there is NO idle sweep
// (ADR 0050 decision 10) — an awaiting conversation stays awaiting_input
// across reconcile ticks and however old the record is, until a portal
// explicitly closes it.
func TestAwaitingConversationIsNotSweptByReconcileOrTime(t *testing.T) {
	st := NewMemoryStore()
	q, err := NewQueue(Config{
		MaxConcurrent:     1,
		SlotExhaustion:    PolicyQueue,
		ReconcileInterval: 5 * time.Millisecond,
		FlushInterval:     -1,
	}, st)
	if err != nil {
		t.Fatal(err)
	}
	// A conversation created a year ago, as if it had sat idle for a year.
	conv := conversationThought("conv", 4)
	conv.CreatedAt = time.Now().UTC().Add(-365 * 24 * time.Hour)
	if err := q.Enqueue(conv); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	awaitInput(t, q, "conv")

	rec := &routeRecorder{}
	q.OnEvent(rec.record)

	// Let the only daemon timer the queue has (the reconcile loop) tick
	// repeatedly while the conversation sits idle: no pass may close or
	// resurrect it.
	stop := q.StartReconcile()
	time.Sleep(100 * time.Millisecond)
	stop()
	q.reconcileOnce()

	got, err := q.GetThought("conv")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtAwaitingInput {
		t.Fatalf("status after reconcile ticks = %q, want awaiting_input (no idle sweep)", got.Status)
	}
	if _, stamped := got.Metadata[MetadataClosedBy]; stamped {
		t.Fatalf("an idle pass stamped closed_by: %v", got.Metadata)
	}
	if claimed, ok := q.Dequeue(); ok {
		t.Fatalf("awaiting conversation became claimable: %+v", claimed)
	}
	for _, ev := range rec.allEvents() {
		if ev.ThoughtID != "conv" {
			continue
		}
		if ev.Kind == EventCompleted || ev.Kind == EventCancelled {
			t.Fatalf("an idle pass emitted terminal event %q for an awaiting conversation", ev.Kind)
		}
	}
	// Only an explicit close ends it.
	if err := q.CloseAwaiting("conv", "portal"); err != nil {
		t.Fatalf("CloseAwaiting after idle ticks: %v", err)
	}
}
