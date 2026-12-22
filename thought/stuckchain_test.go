package thought

import (
	"sync"
	"testing"
)

// ── the stuck-chain signal (NAVI-709, ADR 0015 decision 3) ─────────────────
//
// A paused dependency is not complete, so a parked thought blocks every
// thought waiting on it. A deliberate park never auto-resumes, so a chain
// whose predecessor parked deliberately is dead until someone resumes or
// rewires it — the 2026-12-22 deadlock was silent and was found by reading the
// database. `Queue.parkLocked` now emits EventDependentsBlocked naming the
// dependents, so the stuck chain is observable at park time. (The structural
// question — whether a deliberate park should release the implicit creator
// edge — is NAVI-709's design decision and is not made here.)

// stuckChainObserver captures events generically while re-entering the queue,
// the NAVI-67 contract (emit must run without q.mu held).
func stuckChainObserver() (*Queue, func() []Event) {
	var mu sync.Mutex
	var events []Event
	q, _ := NewQueue(Config{
		MaxConcurrent:     1,
		SlotExhaustion:    PolicyQueue,
		ReconcileInterval: -1,
		FlushInterval:     -1,
	}, NewMemoryStore())
	q.OnEvent(func(ev Event) {
		_ = q.GetThoughts()
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	return q, func() []Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]Event(nil), events...)
	}
}

func findEvent(events []Event, kind EventKind, id string) (Event, bool) {
	for _, ev := range events {
		if ev.Kind == kind && ev.ThoughtID == id {
			return ev, true
		}
	}
	return Event{}, false
}

// TestDeliberateParkEmitsBlockedDependents is the repro: a parent runs, a
// child depends on it (as `thoughts_create` sets the implicit creator edge,
// or a model declares depends_on explicitly), and the parent is parked
// deliberately. The queue emits EventDependentsBlocked naming the child, so
// the stuck chain is observable immediately rather than discovered later by
// reading the store.
func TestDeliberateParkEmitsBlockedDependents(t *testing.T) {
	q, events := stuckChainObserver()

	if err := q.Enqueue(&Thought{ID: "parent", Prompt: "parent task", Priority: 0}); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "child", Prompt: "successor", Priority: 1,
		DependsOn: []string{"parent"},
		Metadata:  map[string]string{MetadataImplicitDep: "parent"}}); err != nil {
		t.Fatal(err)
	}
	got, ok := q.Dequeue()
	if !ok || got.ID != "parent" {
		t.Fatalf("Dequeue = %v (ok=%v), want parent", got, ok)
	}

	if err := q.Update(ThoughtUpdate{ID: "parent", Action: ActionPause, Reason: "context budget reached; successor queued"}); err != nil {
		t.Fatal(err)
	}

	ev, found := findEvent(events(), EventDependentsBlocked, "parent")
	if !found {
		t.Fatal("a deliberate park with a dependent emitted no EventDependentsBlocked")
	}
	if ev.Detail != "[child]" {
		t.Errorf("EventDependentsBlocked detail = %q, want %q", ev.Detail, "[child]")
	}

	// The child is still pending and blocked on the paused parent — that is
	// the deadlock the signal surfaces (the structural fix is NAVI-709).
	child, err := q.GetThought("child")
	if err != nil {
		t.Fatal(err)
	}
	if child.Status != ThoughtPending {
		t.Errorf("child status = %s, want pending (blocked, not cancelled)", child.Status)
	}
	if _, ok := q.Dequeue(); ok {
		t.Error("the blocked child must not be claimable while its parent is paused")
	}
}

// TestDeliberateParkDetailIsSortedAndComplete pins the detail encoding: two
// dependents come out as "[a b]" sorted, regardless of enqueue order.
func TestDeliberateParkDetailIsSortedAndComplete(t *testing.T) {
	q, events := stuckChainObserver()
	if err := q.Enqueue(&Thought{ID: "parent", Prompt: "parent", Priority: 0}); err != nil {
		t.Fatal(err)
	}
	// Enqueue the dependents in reverse alphabetical order.
	for _, id := range []string{"zchild", "achild"} {
		if err := q.Enqueue(&Thought{ID: id, Prompt: "successor " + id, Priority: 1,
			DependsOn: []string{"parent"},
			Metadata:  map[string]string{MetadataImplicitDep: "parent"}}); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "parent" {
		t.Fatalf("Dequeue = %v (ok=%v), want parent", got, ok)
	}
	if err := q.Update(ThoughtUpdate{ID: "parent", Action: ActionPause, Reason: "budget"}); err != nil {
		t.Fatal(err)
	}
	ev, found := findEvent(events(), EventDependentsBlocked, "parent")
	if !found {
		t.Fatal("no EventDependentsBlocked emitted")
	}
	if ev.Detail != "[achild zchild]" {
		t.Errorf("detail = %q, want %q", ev.Detail, "[achild zchild]")
	}
}

// TestParkWithoutDependentsEmitsNoBlockedSignal: a shelf with nothing waiting
// on it is not a stuck chain — no EventDependentsBlocked.
func TestParkWithoutDependentsEmitsNoBlockedSignal(t *testing.T) {
	q, events := stuckChainObserver()

	if err := q.Enqueue(&Thought{ID: "shelf", Prompt: "not actionable", Priority: 0}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("expected to claim shelf")
	}
	if err := q.Update(ThoughtUpdate{ID: "shelf", Action: ActionPause, Reason: "not actionable: an echo"}); err != nil {
		t.Fatal(err)
	}
	if _, found := findEvent(events(), EventDependentsBlocked, "shelf"); found {
		t.Error("a park with no dependents must not emit EventDependentsBlocked")
	}
}

// TestPreemptedParkWithDependentStillSignals: a preemption park blocks its
// dependents too while it lasts (ADR 0015 decision 3), so the event is honest
// for that path as well. The victim's runner parks it via ParkWithHandoff
// after the steer/cancel request.
func TestPreemptedParkWithDependentStillSignals(t *testing.T) {
	q, events := stuckChainObserver()

	if err := q.Enqueue(&Thought{ID: "victim", Prompt: "chain head", Priority: 4}); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "next", Prompt: "stage 2", Priority: 4,
		DependsOn: []string{"victim"},
		Metadata:  map[string]string{MetadataImplicitDep: "victim"}}); err != nil {
		t.Fatal(err)
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "victim" {
		t.Fatalf("Dequeue = %v (ok=%v), want victim", got, ok)
	}
	if err := q.ParkWithHandoff("victim", nil, ParkPreempted); err != nil {
		t.Fatal(err)
	}
	ev, found := findEvent(events(), EventDependentsBlocked, "victim")
	if !found {
		t.Fatal("a preemption park with a dependent emitted no EventDependentsBlocked")
	}
	if ev.Detail != "[next]" {
		t.Errorf("EventDependentsBlocked detail = %q, want %q", ev.Detail, "[next]")
	}
}
