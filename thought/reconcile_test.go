package thought

import (
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// ── NAVI-336: store-reconcile loop ───────────────────────────────────

// extStore simulates a cross-process writer: the test saves rows
// directly (as `navi enqueue` would), and the running queue adopts
// them via the reconcile loop.
type extStore struct {
	mu       sync.Mutex
	thoughts map[string]*Thought
}

func newExtStore() *extStore {
	return &extStore{thoughts: map[string]*Thought{}}
}

func (m *extStore) SaveThought(t *Thought) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.thoughts[t.ID] = t.Clone()
	return nil
}

func (m *extStore) LoadThoughts() ([]*Thought, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Thought, 0, len(m.thoughts))
	for _, t := range m.thoughts {
		out = append(out, t.Clone())
	}
	return out, nil
}

func (m *extStore) LoadThought(id string) (*Thought, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.thoughts[id]
	if !ok {
		return nil, ErrThoughtNotFound
	}
	return t.Clone(), nil
}

func (m *extStore) DeleteThought(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.thoughts, id)
	return nil
}

// extWrite persists a thought row directly — the `navi enqueue`
// shape: a separate process writing the store with no in-process
// event.
func extWrite(s *extStore, t *Thought) {
	_ = s.SaveThought(t)
}

func waitReconcile(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func reconcileQueue(t *testing.T, cfg Config, st *extStore) (*Queue, func()) {
	t.Helper()
	if cfg.ReconcileInterval == 0 {
		cfg.ReconcileInterval = 20 * time.Millisecond // test cadence
	}
	q, err := NewQueue(cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	stop := q.StartReconcile()
	return q, stop
}

// TestReconcileAdoptsExternalPending: a thought persisted by an
// external process while the queue runs is adopted within a tick —
// it joins pending, an EventEnqueued fires (observers/TUI see it
// identically to an in-process enqueue), and Dequeue claims it.
func TestReconcileAdoptsExternalPending(t *testing.T) {
	st := newExtStore()
	rec := &routeRecorder{}
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()
	q.OnEvent(rec.record)

	// External door writes the store while the queue is running (after
	// the loop's startup reconcile pass — the adoption under test is
	// the ticker path, like a real second-terminal enqueue).
	time.Sleep(60 * time.Millisecond)
	extWrite(st, &Thought{ID: "ext-1", Prompt: "from CLI", Priority: 4, Status: ThoughtPending})

	// Adopted within a tick: IN MEMORY (not just the store fallback —
	// GetThought falls back to the store for unknown ids) AND its enqueue
	// event emitted. Wait for BOTH together: the adoption and its event are
	// collected under the queue lock but the event is emitted only after the
	// lock is released, so observing the thought alone can beat the event by
	// a scheduling quantum — the race this test used to lose.
	waitReconcile(t, 2*time.Second, func() bool {
		inMemory := false
		for _, tt := range q.GetThoughts() {
			if tt.ID == "ext-1" && tt.Status == ThoughtPending {
				inMemory = true
			}
		}
		if !inMemory {
			return false
		}
		for _, ev := range rec.allEvents() {
			if ev.Kind == EventEnqueued && ev.ThoughtID == "ext-1" && strings.Contains(ev.Detail, "external-adopted") {
				return true
			}
		}
		return false
	}, "external thought adoption and its enqueue event")

	acks := rec.allEvents()
	found := false
	for _, ev := range acks {
		if ev.Kind == EventEnqueued && ev.ThoughtID == "ext-1" && strings.Contains(ev.Detail, "external-adopted") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no external-adopted enqueue event: %+v", acks)
	}

	// The pool claims it like any other pending thought.
	claimed, ok := q.Dequeue()
	if !ok || claimed.ID != "ext-1" {
		t.Fatalf("external thought not claimable: %+v", claimed)
	}
}

// TestReconcileHonorsExternalDeferUntil: an externally deferred
// thought joins pending but is NOT claimable until due.
func TestReconcileHonorsExternalDeferUntil(t *testing.T) {
	st := newExtStore()
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()

	extWrite(st, &Thought{
		ID: "ext-def", Prompt: "later", Priority: 4, Status: ThoughtPending,
		DeferUntil: time.Now().UTC().Add(2 * time.Hour),
	})

	waitReconcile(t, 2*time.Second, func() bool {
		got, err := q.GetThought("ext-def")
		return err == nil && got.Status == ThoughtPending
	}, "deferred external adoption")

	// Not claimable while deferred.
	if claimed, ok := q.Dequeue(); ok {
		t.Fatalf("deferred external thought claimed before due: %+v", claimed)
	}
}

// TestReconcileNoDuplicateAdoptionAfterRestart: restart crash recovery
// parks the queue's own rows in memory; the reconcile loop must NOT
// re-adopt them (queue-owned rows reconciled to themselves).
func TestReconcileNoDuplicateAdoptionAfterRestart(t *testing.T) {
	st := newExtStore()
	// First queue persists two thoughts through normal Enqueue.
	q1, err := NewQueue(Config{MaxConcurrent: 2, ReconcileInterval: -1, FlushInterval: -1}, st)
	if err != nil {
		t.Fatal(err)
	}
	if err := q1.Enqueue(&Thought{ID: "own-1", Prompt: "a", Priority: 4, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if err := q1.Enqueue(&Thought{ID: "own-2", Prompt: "b", Priority: 4, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}

	// Second queue (fresh restart) over the same store, reconcile on.
	q2, err := NewQueue(Config{MaxConcurrent: 2}, st)
	if err != nil {
		t.Fatal(err)
	}
	rec := &routeRecorder{}
	q2.OnEvent(rec.record)
	stop := q2.StartReconcile()
	defer stop()

	// After several ticks: exactly one copy of each thought — the
	// recovered one (crash recovery) is the same id the reconcile loop
	// would adopt; no duplicates, no spurious events.
	time.Sleep(100 * time.Millisecond)
	seen := map[string]int{}
	for _, t := range q2.GetThoughts() {
		seen[t.ID]++
	}
	for _, id := range []string{"own-1", "own-2"} {
		if seen[id] != 1 {
			t.Fatalf("thought %s appears %d times after restart+reconcile, want 1", id, seen[id])
		}
	}
	enqueued := 0
	for _, ev := range rec.allEvents() {
		if ev.Kind == EventEnqueued && strings.Contains(ev.Detail, "external-adopted") {
			enqueued++
		}
	}
	if enqueued != 0 {
		t.Fatalf("reconcile re-adopted queue-owned rows (%d events)", enqueued)
	}
}

// TestReconcileTerminalSkipped: externally-persisted terminal rows are
// adopted into the terminal list (inspection), not pending.
func TestReconcileTerminalSkipped(t *testing.T) {
	st := newExtStore()
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()

	extWrite(st, &Thought{ID: "ext-done", Prompt: "old", Priority: 4, Status: ThoughtComplete})

	waitReconcile(t, 2*time.Second, func() bool {
		got, err := q.GetThought("ext-done")
		return err == nil && got.Status == ThoughtComplete
	}, "terminal adoption")

	// Terminal: not claimable.
	if claimed, ok := q.Dequeue(); ok && claimed.ID == "ext-done" {
		t.Fatal("terminal thought was claimed")
	}
}

// TestReconcileRunningAdoptsAsPending: an externally-written running
// row reaching a live queue is a crash artifact for THIS queue —
// adopted as pending for recovery (same transition recover() makes).
func TestReconcileRunningAdoptsAsPending(t *testing.T) {
	st := newExtStore()
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()

	extWrite(st, &Thought{ID: "ext-run", Prompt: "orphaned", Priority: 4, Status: ThoughtRunning, SlotID: "slot-x", WorkerID: "worker-dead"})

	waitReconcile(t, 2*time.Second, func() bool {
		got, err := q.GetThought("ext-run")
		return err == nil && got.Status == ThoughtPending
	}, "running-artifact adoption (running → pending)")

	got, _ := q.GetThought("ext-run")
	if got.SlotID != "" || got.WorkerID != "" {
		t.Fatalf("crash-artifact slots not cleared: %+v", got)
	}
}

// TestReconcileFailedAdoptsAwaitingRetry: externally-persisted failed
// thoughts join pending awaiting Retry — adopting them as
// claimable pending would dodge the failure record.
func TestReconcileFailedAdoptsAwaitingRetry(t *testing.T) {
	st := newExtStore()
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()

	extWrite(st, &Thought{ID: "ext-fail", Prompt: "flaky", Priority: 4, Status: ThoughtFailed})

	waitReconcile(t, 2*time.Second, func() bool {
		got, err := q.GetThought("ext-fail")
		return err == nil && got.Status == ThoughtFailed
	}, "failed external adoption")
}

// TestReconcileDisabledWhenNegative: a negative cadence opts out —
// no adoption ever (embedded/tested queues with no external writers).
func TestReconcileDisabledWhenNegative(t *testing.T) {
	st := newExtStore()
	q, err := NewQueue(Config{MaxConcurrent: 2, ReconcileInterval: -1}, st)
	if err != nil {
		t.Fatal(err)
	}
	stop := q.StartReconcile()
	defer stop()

	extWrite(st, &Thought{ID: "never", Prompt: "x", Priority: 4, Status: ThoughtPending})
	time.Sleep(80 * time.Millisecond)

	// Disabled: the row is NOT in the queue's memory (not claimable).
	// GetThought still finds the raw store row by its store-fallback
	// 'store passthrough, not adoption'.
	for _, tt := range q.GetThoughts() {
		if tt.ID == "never" {
			t.Fatalf("disabled reconcile adopted external rows: %+v", tt)
		}
	}
	if claimed, ok := q.Dequeue(); ok && claimed.ID == "never" {
		t.Fatal("disabled reconcile: external row claimed")
	}
}

// TestReconcileEmitsOutsideLock: the adopt path must not hold q.mu
// while emitting — a handler that re-enters the queue (GetThought)
// completes instead of deadlocking (the #280 discipline).
func TestReconcileEmitsOutsideLock(t *testing.T) {
	st := newExtStore()
	q, err := NewQueue(Config{MaxConcurrent: 2}, st)
	if err != nil {
		t.Fatal(err)
	}
	q.OnEvent(func(ev Event) {
		if ev.Kind == EventEnqueued && ev.Detail == "external-adopted" {
			// Re-entry: would deadlock if the event source held q.mu.
			_, _ = q.GetThought(ev.ThoughtID)
		}
	})
	stop := q.StartReconcile()
	defer stop()

	extWrite(st, &Thought{ID: "p1", Prompt: "x", Priority: 4, Status: ThoughtPending})

	done := make(chan struct{})
	go func() {
		waitReconcile(t, 2*time.Second, func() bool {
			got, err := q.GetThought("p1")
			return err == nil && got.Status == ThoughtPending
		}, "adoption with re-entering handler")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile deadlocked — event emitted under q.mu")
	}
}

// TestReconcileAssemblesAdoptedThoughts: a thought adopted from an external
// writer gets the creation-time context assembly, exactly as an in-process
// Enqueue does (ADR 0013 decision 2).
//
// Without this, an externally enqueued thought runs with NO assembled context:
// no personality, no skills, and no injected memory. The transcript then has no
// system entry at all, because the runner takes that entry from the thought's
// Assembled field (navi/runner.go, persistConversation).
//
// Found on navi-dock: two thoughts enqueued via `navi enqueue -db` completed
// with `assembled` empty and a two-entry transcript (user, assistant) where a
// real run has the system entry first.
func TestReconcileAssemblesAdoptedThoughts(t *testing.T) {
	st := newExtStore()
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()

	// The navi installs its assembler on the queue; the queue must run it on
	// EVERY path that admits a thought, not only Enqueue.
	var assembled []string
	q.SetAssembler(func(t *Thought) error {
		t.Assembled = "you are a navi"
		assembled = append(assembled, t.ID)
		return nil
	})

	time.Sleep(60 * time.Millisecond) // let the startup pass settle
	extWrite(st, &Thought{ID: "ext-assemble", Prompt: "from CLI", Priority: 4, Status: ThoughtPending})

	waitReconcile(t, 2*time.Second, func() bool {
		for _, tt := range q.GetThoughts() {
			if tt.ID == "ext-assemble" && tt.Status == ThoughtPending {
				return true
			}
		}
		return false
	}, "external thought adoption")

	got, err := q.GetThought("ext-assemble")
	if err != nil {
		t.Fatal(err)
	}
	if got.Assembled != "you are a navi" {
		t.Fatalf("adopted thought has no assembled context: %q (assembler ran for %v)",
			got.Assembled, assembled)
	}
}

// TestReconcileDoesNotReassembleAdoptedThoughts: a thought that already carries
// assembled context is adopted as-is. Assembly is fixed at enqueue (ADR 0013
// decision 2), so re-running the assembler on adoption would change a thought's
// context after the fact — and on restart it would let today's memory leak into
// yesterday's queued work.
func TestReconcileDoesNotReassembleAdoptedThoughts(t *testing.T) {
	st := newExtStore()
	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()

	calls := 0
	q.SetAssembler(func(t *Thought) error {
		calls++
		t.Assembled = "REASSEMBLED"
		return nil
	})

	time.Sleep(60 * time.Millisecond)
	extWrite(st, &Thought{
		ID: "ext-fixed", Prompt: "from CLI", Priority: 4, Status: ThoughtPending,
		Assembled: "fixed at enqueue",
	})

	waitReconcile(t, 2*time.Second, func() bool {
		for _, tt := range q.GetThoughts() {
			if tt.ID == "ext-fixed" {
				return true
			}
		}
		return false
	}, "adoption of an already-assembled thought")

	got, err := q.GetThought("ext-fixed")
	if err != nil {
		t.Fatal(err)
	}
	if got.Assembled != "fixed at enqueue" {
		t.Fatalf("assembled context was rewritten on adoption: %q", got.Assembled)
	}
	if calls != 0 {
		t.Fatalf("assembler ran %d times for an already-assembled thought, want 0", calls)
	}
}

// ── NAVI-708 rework round 2: the paused-adoption re-rank ────────────────

// sliceStore is extStore with a DETERMINISTIC LoadThoughts: rows come back in
// insertion order rather than in Go map order, so a test can choose the exact
// order reconcileOnce's adoption switch walks. extStore's map range is not a
// defect there — nothing it pins depends on that order — but adoption order
// is exactly what the test below pins, so it needs this.
type sliceStore struct {
	mu       sync.Mutex
	thoughts []*Thought
}

func newSliceStore() *sliceStore { return &sliceStore{} }

func (s *sliceStore) SaveThought(t *Thought) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, row := range s.thoughts {
		if row.ID == t.ID {
			s.thoughts[i] = t.Clone()
			return nil
		}
	}
	s.thoughts = append(s.thoughts, t.Clone())
	return nil
}

func (s *sliceStore) LoadThoughts() ([]*Thought, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Thought, 0, len(s.thoughts))
	for _, t := range s.thoughts {
		out = append(out, t.Clone())
	}
	return out, nil
}

func (s *sliceStore) LoadThought(id string) (*Thought, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.thoughts {
		if t.ID == id {
			return t.Clone(), nil
		}
	}
	return nil, ErrThoughtNotFound
}

func (s *sliceStore) DeleteThought(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, t := range s.thoughts {
		if t.ID == id {
			s.thoughts = append(s.thoughts[:i], s.thoughts[i+1:]...)
			return nil
		}
	}
	return nil
}

// pendingOrder reads the pending slice's ids under the queue lock.
func pendingOrder(q *Queue) []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]string, 0, len(q.pending))
	for _, t := range q.pending {
		out = append(out, t.ID)
	}
	return out
}

// TestPausedAdoptionReranksThePendingSiblings pins ITEM A: adopting a PAUSED
// thought must re-rank the pending queue, exactly as adopting a pending one
// does.
//
// A paused thought is LIVE for the chain bonus (rebalanceLocked counts
// len(q.running)+len(q.paused) and loops q.paused): its pending siblings go
// from "fresh peer" (bonus 1) to "half-done chain" (bonus 0) the moment the
// row is adopted. reconcileOnce's ThoughtPaused branch only appended to
// q.paused, so every already-ranked pending thought kept its stale rank and
// the stale ORDER — reachable whenever the store hands rows over in an order
// that puts a pending sibling before its paused head.
//
// The paused head cannot simply be seeded before NewQueue: NewQueue's recover
// rewrites ThoughtRunning|ThoughtPaused rows to PENDING (queue.go, the
// `case ThoughtRunning, ThoughtPaused:` arm), so a pre-seeded paused row is
// adopted as pending and never reaches the adoption switch at all. The head
// therefore arrives AFTER construction, through the public Recover →
// reconcileOnce path, with the pending siblings already in the slice.
//
// b (the sibling, bonus 0 once the head is live) is OLDER than d (the fresh
// peer, bonus 1 either way), so the two orders are distinguishable: the
// re-rank must put b first. Dequeue is deliberately not used — it re-ranks
// before claiming and would mask the defect.
func TestPausedAdoptionReranksThePendingSiblings(t *testing.T) {
	store := newSliceStore()
	base := time.Now().UTC()

	// Seeded before NewQueue: recover adopts both as pending. b is the head's
	// next stage, d a fresh peer created EARLIER than b.
	b := chainNext("b", "head", 1, base.Add(2*time.Second))
	if err := store.SaveThought(b); err != nil {
		t.Fatal(err)
	}
	d := newThought("d", 1)
	d.CreatedAt = base.Add(time.Second)
	if err := store.SaveThought(d); err != nil {
		t.Fatal(err)
	}

	q, err := NewQueue(Config{MaxConcurrent: 3, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, store)
	if err != nil {
		t.Fatal(err)
	}
	// No live member for either lineage: both are fresh peers, so arrival
	// decides and the older d leads.
	if got := pendingOrder(q); !reflect.DeepEqual(got, []string{"d", "b"}) {
		t.Fatalf("precondition: pending = %v, want [d b] before the paused head is adopted", got)
	}

	// head arrives out-of-process, already PAUSED, through the public Recover.
	head := newThought("head", 1)
	head.Status = ThoughtPaused
	head.CreatedAt = base
	if err := store.SaveThought(head); err != nil {
		t.Fatal(err)
	}
	q.Recover()

	// The adopted head is live, so b is now the next stage of a half-done
	// chain (bonus 0) and must lead, outranking the older fresh peer d.
	if got := pendingOrder(q); !reflect.DeepEqual(got, []string{"b", "d"}) {
		t.Fatalf("pending = %v after a paused thought was adopted; adopting it makes b's chain half-done, so the pending queue must be re-ranked to [b d]", got)
	}
}
