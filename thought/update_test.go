package thought

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// ── the graph mutation seam (ADR 0051) ─────────────────────────────────
//
// Queue.Update is the one update surface; UpdateDependencies and
// InsertBetween route through the same validation. These tests pin the
// Enqueue-equivalent dependency validation, the state eligibility rule,
// batch atomicity against the candidate graph, implicit-edge preservation,
// and the post-unlock EventGraphChanged contract.

func ptrInt(v int) *int       { return &v }
func ptrStr(v string) *string { return &v }

// eventRecorder collects queue events for assertions.
type eventRecorder struct {
	mu     sync.Mutex
	events []Event
}

func (r *eventRecorder) record(ev Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
}

func (r *eventRecorder) matching(kind EventKind, id string) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Event
	for _, ev := range r.events {
		if ev.Kind == kind && (id == "" || ev.ThoughtID == id) {
			out = append(out, ev)
		}
	}
	return out
}

func (r *eventRecorder) saw(kind EventKind, id string) bool {
	return len(r.matching(kind, id)) > 0
}

func enqueueAll(t *testing.T, q *Queue, ts ...*Thought) {
	t.Helper()
	for _, x := range ts {
		if err := q.Enqueue(x); err != nil {
			t.Fatalf("Enqueue(%s): %v", x.ID, err)
		}
	}
}

func thoughtDeps(t *testing.T, q *Queue, id string) []string {
	t.Helper()
	got, err := q.GetThought(id)
	if err != nil {
		t.Fatalf("GetThought(%s): %v", id, err)
	}
	return got.DependsOn
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestUpdateDependenciesReplacesExplicitSet is the dependency-only seam:
// valid rewires replace the set, [] clears it, and the door's own checks
// refuse an unknown id, a self-dependency and a cycle naming what closes
// it.
func TestUpdateDependenciesReplacesExplicitSet(t *testing.T) {
	q := depQueue(t)
	rec := &eventRecorder{}
	q.OnEvent(rec.record)

	enqueueAll(t, q,
		newThought("a", 4),
		newThought("b", 4),
		withDeps(newThought("c", 4), "b"),
	)

	// Replace the explicit set.
	if err := q.UpdateDependencies("b", []string{"a"}); err != nil {
		t.Fatalf("UpdateDependencies: %v", err)
	}
	if got := thoughtDeps(t, q, "b"); !sameStrings(got, []string{"a"}) {
		t.Fatalf("b.DependsOn = %v, want [a]", got)
	}
	evs := rec.matching(EventGraphChanged, "b")
	if len(evs) != 1 {
		t.Fatalf("EventGraphChanged for b = %d events, want 1", len(evs))
	}
	if !strings.Contains(evs[0].Detail, "a") {
		t.Fatalf("EventGraphChanged detail = %q, want the new dependency set", evs[0].Detail)
	}

	// [] clears the explicit set.
	if err := q.UpdateDependencies("b", []string{}); err != nil {
		t.Fatalf("clear UpdateDependencies: %v", err)
	}
	if got := thoughtDeps(t, q, "b"); len(got) != 0 {
		t.Fatalf("cleared b.DependsOn = %v, want empty", got)
	}
	// A nil set clears too — UpdateDependencies is the whole replacement.
	if err := q.UpdateDependencies("b", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if err := q.UpdateDependencies("b", nil); err != nil {
		t.Fatal(err)
	}
	if got := thoughtDeps(t, q, "b"); len(got) != 0 {
		t.Fatalf("nil-cleared b.DependsOn = %v, want empty", got)
	}
	if err := q.UpdateDependencies("ghost", []string{"a"}); !errors.Is(err, ErrThoughtNotFound) {
		t.Fatal("unknown target id must be ErrThoughtNotFound")
	}

	// Unknown dependency id names the id and leaves the record unchanged.
	err := q.UpdateDependencies("b", []string{"ghost"})
	if err == nil || !errors.Is(err, ErrThoughtNotFound) {
		t.Fatalf("unknown dependency err = %v, want ErrThoughtNotFound", err)
	}
	if !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("unknown dependency err = %v, want it to name ghost", err)
	}
	if got := thoughtDeps(t, q, "b"); len(got) != 0 {
		t.Fatalf("rejected rewire changed b.DependsOn to %v", got)
	}

	// Self-dependency is refused and leaves the record unchanged.
	// (c depends on b, so give c a distinct self edge test.)
	if err := q.UpdateDependencies("c", []string{"c"}); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Fatalf("self-dependency err = %v, want refusal naming itself", err)
	}
	if got := thoughtDeps(t, q, "c"); !sameStrings(got, []string{"b"}) {
		t.Fatalf("rejected self-dependency changed c.DependsOn to %v", got)
	}

	// Cycle: a -> c -> b -> a would close. The error names an id on the
	// edge that closes it and leaves the record unchanged.
	err = q.UpdateDependencies("b", []string{"c"})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("cycle err = %v, want a cycle rejection", err)
	}
	if !strings.Contains(err.Error(), "c") {
		t.Fatalf("cycle err = %v, want it to name what closes the cycle", err)
	}
	if got := thoughtDeps(t, q, "b"); len(got) != 0 {
		t.Fatalf("rejected cycle changed b.DependsOn to %v", got)
	}
}

// TestUpdateDependenciesUnblocksAndFailsDeadDependents: a valid rewire
// makes a blocked thought claimable by removing its unmet edge, and an
// added edge to a thought that is already failed fails the pending
// dependent (ADR 0015 decision 4).
func TestUpdateDependenciesUnblocksAndFailsDeadDependents(t *testing.T) {
	q := depQueue(t)

	// A deferred blocker is pending but never claimable, so the dependent
	// stays blocked until the rewire removes the edge.
	blocker := newThought("blocker", 5)
	blocker.DeferUntil = time.Now().UTC().Add(time.Hour)
	enqueueAll(t, q, blocker, withDeps(newThought("waiter", 4), "blocker"))

	if claimed, ok := q.Dequeue(); ok {
		t.Fatalf("blocked waiter claimed: %s", claimed.ID)
	}
	if err := q.UpdateDependencies("waiter", []string{}); err != nil {
		t.Fatalf("rewire waiter: %v", err)
	}
	claimed, ok := q.Dequeue()
	if !ok || claimed.ID != "waiter" {
		t.Fatalf("after clearing the unmet edge, claim = %v (ok=%v), want waiter", claimed, ok)
	}

	// A dead dependency added to a pending thought fails it rather than
	// leaving it blocked forever.
	q2 := depQueue(t)
	enqueueAll(t, q2, newThought("dead", 4))
	if _, ok := q2.Dequeue(); !ok {
		t.Fatal("dead not claimable")
	}
	if err := q2.Fail("dead", "boom"); err != nil {
		t.Fatalf("Fail: %v", err)
	}
	enqueueAll(t, q2, newThought("healthy", 4))
	if err := q2.UpdateDependencies("healthy", []string{"dead"}); err != nil {
		t.Fatalf("adding dead dependency: %v", err)
	}
	if got := statusOf(t, q2, "healthy"); got != ThoughtFailed {
		t.Fatalf("dependent status after adding a dead dependency = %s, want failed", got)
	}
}

// TestUpdateStateEligibility pins ADR 0051 decision 5: pending, running,
// paused and failed records are editable; complete and cancelled are
// immutable and refused naming their state; a failed thought can be edited
// and reopened with retry; a running edit does not un-run it.
func TestUpdateStateEligibility(t *testing.T) {
	t.Run("pending editable", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("p", 4), newThought("up", 4))
		if err := q.Update(ThoughtUpdate{
			ID:        "p",
			DependsOn: []string{"up"},
			Priority:  ptrInt(2),
			Prompt:    ptrStr("new prompt"),
			Context:   ptrStr("new context"),
			Metadata:  map[string]string{"k": "v"},
		}); err != nil {
			t.Fatalf("Update(pending): %v", err)
		}
		got, err := q.GetThought("p")
		if err != nil {
			t.Fatal(err)
		}
		if got.Prompt != "new prompt" || got.Context != "new context" || got.Priority != 2 {
			t.Fatalf("pending edit not applied: %+v", got)
		}
		if !sameStrings(got.DependsOn, []string{"up"}) {
			t.Fatalf("pending deps = %v, want [up]", got.DependsOn)
		}
		if got.Metadata["k"] != "v" {
			t.Fatalf("pending metadata merge = %v", got.Metadata)
		}
	})

	t.Run("paused editable", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("pz", 4))
		if _, ok := q.Dequeue(); !ok {
			t.Fatal("pz not claimable")
		}
		if err := q.PauseWithCheckpoint("pz", []byte("cp")); err != nil {
			t.Fatal(err)
		}
		if err := q.Update(ThoughtUpdate{ID: "pz", Prompt: ptrStr("parked edit"), Priority: ptrInt(2)}); err != nil {
			t.Fatalf("Update(paused): %v", err)
		}
		got, _ := q.GetThought("pz")
		if got.Status != ThoughtPaused || got.Prompt != "parked edit" || got.Priority != 2 {
			t.Fatalf("paused edit = %+v, want still paused with new prompt/priority", got)
		}
	})

	t.Run("complete immutable", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("done", 4))
		if _, ok := q.Dequeue(); !ok {
			t.Fatal("done not claimable")
		}
		if err := q.Complete("done", "ok"); err != nil {
			t.Fatal(err)
		}
		before, _ := q.GetThought("done")
		err := q.Update(ThoughtUpdate{ID: "done", Prompt: ptrStr("rewrite")})
		if err == nil || !strings.Contains(err.Error(), "complete") {
			t.Fatalf("Update(complete) err = %v, want state-naming refusal", err)
		}
		if derr := q.UpdateDependencies("done", []string{}); derr == nil || !strings.Contains(derr.Error(), "complete") {
			t.Fatalf("UpdateDependencies(complete) err = %v, want state-naming refusal", derr)
		}
		after, _ := q.GetThought("done")
		if after.Prompt != before.Prompt || after.UpdatedAt != before.UpdatedAt {
			t.Fatalf("complete record changed: before=%+v after=%+v", before, after)
		}
	})

	t.Run("cancelled immutable", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("cx", 4))
		if err := q.Cancel("cx"); err != nil {
			t.Fatal(err)
		}
		before, _ := q.GetThought("cx")
		err := q.Update(ThoughtUpdate{ID: "cx", Prompt: ptrStr("rewrite")})
		if err == nil || !strings.Contains(err.Error(), "cancelled") {
			t.Fatalf("Update(cancelled) err = %v, want state-naming refusal", err)
		}
		after, _ := q.GetThought("cx")
		if after.Prompt != before.Prompt || after.UpdatedAt != before.UpdatedAt {
			t.Fatalf("cancelled record changed: before=%+v after=%+v", before, after)
		}
	})

	t.Run("failed editable and retry reopens", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("f", 4))
		if _, ok := q.Dequeue(); !ok {
			t.Fatal("f not claimable")
		}
		if err := q.Fail("f", "boom"); err != nil {
			t.Fatal(err)
		}
		// Fix the failed stage's prompt while it is failed.
		if err := q.Update(ThoughtUpdate{ID: "f", Prompt: ptrStr("fixed prompt")}); err != nil {
			t.Fatalf("Update(failed): %v", err)
		}
		got, _ := q.GetThought("f")
		if got.Status != ThoughtFailed || got.Prompt != "fixed prompt" {
			t.Fatalf("failed edit = %+v, want failed status and new prompt", got)
		}
		// Reopen via the lifecycle action on the same seam.
		if err := q.Update(ThoughtUpdate{ID: "f", Action: ActionRetry}); err != nil {
			t.Fatalf("Update(retry): %v", err)
		}
		got, _ = q.GetThought("f")
		if got.Status != ThoughtPending {
			t.Fatalf("status after retry = %s, want pending", got.Status)
		}
		claimed, ok := q.Dequeue()
		if !ok || claimed.ID != "f" || claimed.Prompt != "fixed prompt" {
			t.Fatalf("retried thought claim = %+v (ok=%v), want f with fixed prompt", claimed, ok)
		}
	})

	t.Run("running editable without un-running", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("up", 4))
		if _, ok := q.Dequeue(); !ok {
			t.Fatal("up not claimable")
		}
		if err := q.Complete("up", "done"); err != nil {
			t.Fatal(err)
		}
		enqueueAll(t, q, newThought("r", 4))
		claimed, ok := q.Dequeue()
		if !ok || claimed.ID != "r" {
			t.Fatalf("claim = %v (ok=%v), want r", claimed, ok)
		}
		if err := q.Update(ThoughtUpdate{
			ID:        "r",
			Prompt:    ptrStr("edited while running"),
			DependsOn: []string{"up"},
		}); err != nil {
			t.Fatalf("Update(running): %v", err)
		}
		got, _ := q.GetThought("r")
		if got.Status != ThoughtRunning {
			t.Fatalf("running edit changed status to %s", got.Status)
		}
		if got.Prompt != "edited while running" {
			t.Fatalf("running prompt = %q", got.Prompt)
		}
		if !sameStrings(got.DependsOn, []string{"up"}) {
			t.Fatalf("running edges = %v, want [up] visible immediately", got.DependsOn)
		}
		// The worker's claim clone is untouched by the record edit.
		if claimed.Prompt != "task r" {
			t.Fatalf("claim clone prompt = %q, want the original", claimed.Prompt)
		}
		// It is not re-queued: only the deferred/pending work would claim.
		if extra, ok := q.Dequeue(); ok {
			t.Fatalf("running thought re-queued as %s", extra.ID)
		}
	})

	t.Run("lifecycle actions dispatch to the existing paths", func(t *testing.T) {
		q := depQueue(t)
		rec := &eventRecorder{}
		q.OnEvent(rec.record)
		enqueueAll(t, q, newThought("run", 4))
		if _, ok := q.Dequeue(); !ok {
			t.Fatal("run not claimable")
		}
		if err := q.Update(ThoughtUpdate{ID: "run", Action: ActionCancel}); err == nil {
			t.Fatal("cancel of a running thought must be refused (pause first)")
		}
		if err := q.Update(ThoughtUpdate{ID: "run", Action: ActionPause, Reason: "shelving"}); err != nil {
			t.Fatalf("pause action: %v", err)
		}
		got, _ := q.GetThought("run")
		if got.Status != ThoughtPaused || got.ParkNote != "shelving" {
			t.Fatalf("after pause action: status=%s note=%q", got.Status, got.ParkNote)
		}
		if !rec.saw(EventPaused, "run") {
			t.Error("pause action did not emit EventPaused")
		}
		if err := q.Update(ThoughtUpdate{ID: "run", Action: ActionResume}); err != nil {
			t.Fatalf("resume action: %v", err)
		}
		got, _ = q.GetThought("run")
		if got.Status != ThoughtPending {
			t.Fatalf("status after resume action = %s, want pending", got.Status)
		}
		if !rec.saw(EventResumed, "run") {
			t.Error("resume action did not emit EventResumed")
		}
		if err := q.Update(ThoughtUpdate{ID: "run", Action: ActionCancel}); err != nil {
			t.Fatalf("cancel action: %v", err)
		}
		if !rec.saw(EventCancelled, "run") {
			t.Error("cancel action did not emit EventCancelled")
		}
		if err := q.Update(ThoughtUpdate{ID: "run", Action: ActionRetry}); err == nil {
			t.Fatal("retry must be refused for a cancelled thought")
		}
	})
}

// TestUpdateBatchAtomicAndCandidateValidation pins ADR 0051 decision 3:
// a valid batch commits atomically; one rejected entry leaves every
// thought unchanged; duplicate ids are refused; and validation runs
// against the candidate graph (a cycle only the combination closes is
// caught, while a combination that is valid is not rejected against the
// stale graph).
func TestUpdateBatchAtomicAndCandidateValidation(t *testing.T) {
	t.Run("valid batch commits atomically", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("a", 4), newThought("b", 4), newThought("c", 4))
		if err := q.Update(
			ThoughtUpdate{ID: "b", DependsOn: []string{"a"}},
			ThoughtUpdate{ID: "c", DependsOn: []string{"b"}, Prompt: ptrStr("stage c")},
		); err != nil {
			t.Fatalf("batch: %v", err)
		}
		if got := thoughtDeps(t, q, "b"); !sameStrings(got, []string{"a"}) {
			t.Fatalf("b.DependsOn = %v, want [a]", got)
		}
		if got := thoughtDeps(t, q, "c"); !sameStrings(got, []string{"b"}) {
			t.Fatalf("c.DependsOn = %v, want [b]", got)
		}
		gotC, _ := q.GetThought("c")
		if gotC.Prompt != "stage c" {
			t.Fatalf("c.Prompt = %q", gotC.Prompt)
		}
	})

	t.Run("one rejected entry leaves every thought unchanged", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("a", 4), newThought("b", 4), newThought("c", 4))
		beforeB, _ := q.GetThought("b")
		beforeC, _ := q.GetThought("c")
		err := q.Update(
			ThoughtUpdate{ID: "b", Prompt: ptrStr("should not land")},
			ThoughtUpdate{ID: "c", DependsOn: []string{"ghost"}},
		)
		if err == nil {
			t.Fatal("batch with an unknown dependency was accepted")
		}
		afterB, _ := q.GetThought("b")
		afterC, _ := q.GetThought("c")
		if afterB.Prompt != beforeB.Prompt || afterB.UpdatedAt != beforeB.UpdatedAt {
			t.Fatalf("valid entry committed despite rejected batch: %+v", afterB)
		}
		if !sameStrings(afterC.DependsOn, beforeC.DependsOn) || afterC.UpdatedAt != beforeC.UpdatedAt {
			t.Fatalf("rejected entry changed c: %+v", afterC)
		}
	})

	t.Run("cycle only the combination closes is caught", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("x", 4), newThought("y", 4))
		err := q.Update(
			ThoughtUpdate{ID: "x", DependsOn: []string{"y"}},
			ThoughtUpdate{ID: "y", DependsOn: []string{"x"}},
		)
		if err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("combination cycle err = %v, want cycle rejection", err)
		}
		if got := thoughtDeps(t, q, "x"); len(got) != 0 {
			t.Fatalf("rejected batch changed x.DependsOn to %v", got)
		}
		if got := thoughtDeps(t, q, "y"); len(got) != 0 {
			t.Fatalf("rejected batch changed y.DependsOn to %v", got)
		}
	})

	t.Run("combination valid under candidate graph is accepted", func(t *testing.T) {
		// t2 depends on t1, t3 depends on t2. Swapping t2's edge to t1
		// while t1 takes t2 closes a cycle against the stale graph, but
		// the batch leaves an acyclic chain t1 <- t2 <- t3 with t2 cleared.
		q := depQueue(t)
		enqueueAll(t, q,
			newThought("t1", 4),
			withDeps(newThought("t2", 4), "t1"),
			withDeps(newThought("t3", 4), "t2"),
		)
		if err := q.Update(
			ThoughtUpdate{ID: "t2", DependsOn: []string{}},
			ThoughtUpdate{ID: "t1", DependsOn: []string{"t2"}},
		); err != nil {
			t.Fatalf("candidate-valid batch rejected: %v", err)
		}
		if got := thoughtDeps(t, q, "t2"); len(got) != 0 {
			t.Fatalf("t2.DependsOn = %v, want cleared", got)
		}
		if got := thoughtDeps(t, q, "t1"); !sameStrings(got, []string{"t2"}) {
			t.Fatalf("t1.DependsOn = %v, want [t2]", got)
		}
	})

	t.Run("duplicate ids refused", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("a", 4))
		err := q.Update(
			ThoughtUpdate{ID: "a", Prompt: ptrStr("one")},
			ThoughtUpdate{ID: "a", Prompt: ptrStr("two")},
		)
		if err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("duplicate id batch err = %v, want refusal", err)
		}
		got, _ := q.GetThought("a")
		if got.Prompt != "task a" {
			t.Fatalf("duplicate batch changed a.Prompt to %q", got.Prompt)
		}
	})
}

// TestInsertBetween pins ADR 0051 decision 6: new stage placed between
// upstream and downstream in one lock, both records changed together, no
// observer seeing the half-graph; refusal when downstream does not depend
// on the split ids, for duplicate ids, unknown downstream and immutable
// downstream; and candidate cycle validation.
func TestInsertBetween(t *testing.T) {
	t.Run("places the stage between upstream and downstream in one lock", func(t *testing.T) {
		q := depQueue(t)
		rec := &eventRecorder{}
		var observed struct {
			mu         sync.Mutex
			downstream []string
			newPresent bool
		}
		q.OnEvent(func(ev Event) {
			rec.record(ev)
			// The first event the new stage causes is its EventEnqueued.
			// If the enqueue were emitted before the rewire, a reentrant
			// observer would read the half-graph here.
			if ev.Kind == EventEnqueued && ev.ThoughtID == "mid" {
				all := q.GetThoughts()
				observed.mu.Lock()
				for _, x := range all {
					if x.ID == "d" {
						observed.downstream = append([]string(nil), x.DependsOn...)
					}
					if x.ID == "mid" {
						observed.newPresent = true
					}
				}
				observed.mu.Unlock()
			}
		})
		enqueueAll(t, q,
			newThought("u", 4),
			withDeps(newThought("d", 4), "u"),
		)

		if err := q.InsertBetween("d", newThought("mid", 4)); err != nil {
			t.Fatalf("InsertBetween: %v", err)
		}
		mid, err := q.GetThought("mid")
		if err != nil {
			t.Fatalf("new stage missing: %v", err)
		}
		if mid.Status != ThoughtPending {
			t.Fatalf("new stage status = %s, want pending", mid.Status)
		}
		if !sameStrings(mid.DependsOn, []string{"u"}) {
			t.Fatalf("new stage DependsOn = %v, want [u]", mid.DependsOn)
		}
		if got := thoughtDeps(t, q, "d"); !sameStrings(got, []string{"mid"}) {
			t.Fatalf("downstream DependsOn = %v, want [mid]", got)
		}

		observed.mu.Lock()
		downstreamAtEnqueue := append([]string(nil), observed.downstream...)
		newPresent := observed.newPresent
		observed.mu.Unlock()
		if !sameStrings(downstreamAtEnqueue, []string{"mid"}) {
			t.Fatalf("observer saw half-graph at EventEnqueued: d.DependsOn = %v, want [mid]", downstreamAtEnqueue)
		}
		if !newPresent {
			t.Fatal("observer at EventEnqueued did not see the new stage")
		}
		if !rec.saw(EventEnqueued, "mid") {
			t.Error("InsertBetween did not emit EventEnqueued for the new stage")
		}
		if !rec.saw(EventGraphChanged, "d") {
			t.Error("InsertBetween did not emit EventGraphChanged for the downstream")
		}
	})

	t.Run("both records are persisted", func(t *testing.T) {
		store := NewMemoryStore()
		q, err := NewQueue(Config{
			MaxConcurrent:     2,
			SlotExhaustion:    PolicyQueue,
			ReconcileInterval: -1,
			FlushInterval:     -1, // synchronous: dirty writes hit the store now
		}, store)
		if err != nil {
			t.Fatal(err)
		}
		enqueueAll(t, q, newThought("u", 4), withDeps(newThought("d", 4), "u"))
		if err := q.InsertBetween("d", newThought("mid", 4)); err != nil {
			t.Fatalf("InsertBetween: %v", err)
		}
		storedMid, err := store.LoadThought("mid")
		if err != nil {
			t.Fatalf("new stage not persisted: %v", err)
		}
		if !sameStrings(storedMid.DependsOn, []string{"u"}) {
			t.Fatalf("stored new stage DependsOn = %v, want [u]", storedMid.DependsOn)
		}
		storedD, err := store.LoadThought("d")
		if err != nil {
			t.Fatal(err)
		}
		if !sameStrings(storedD.DependsOn, []string{"mid"}) {
			t.Fatalf("stored downstream DependsOn = %v, want [mid]", storedD.DependsOn)
		}
	})

	t.Run("refuses when downstream does not depend on the split ids", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q,
			newThought("u", 4),
			newThought("other", 4),
			withDeps(newThought("d", 4), "u"),
		)
		newStage := withDeps(newThought("mid", 4), "other")
		if err := q.InsertBetween("d", newStage); err == nil {
			t.Fatal("InsertBetween accepted a stage the downstream does not depend on")
		}
		if _, err := q.GetThought("mid"); !errors.Is(err, ErrThoughtNotFound) {
			t.Fatalf("refused stage was enqueued anyway: err=%v", err)
		}
		if got := thoughtDeps(t, q, "d"); !sameStrings(got, []string{"u"}) {
			t.Fatalf("refused InsertBetween changed d.DependsOn to %v", got)
		}
		// A downstream with no explicit dependencies has nothing to split.
		enqueueAll(t, q, newThought("solo", 4))
		if err := q.InsertBetween("solo", newThought("mid2", 4)); err == nil {
			t.Fatal("InsertBetween accepted an empty split set")
		}
	})

	t.Run("refuses unknown downstream, duplicate new id, and immutable downstream", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("u", 4), withDeps(newThought("d", 4), "u"))
		if err := q.InsertBetween("ghost", newThought("mid", 4)); !errors.Is(err, ErrThoughtNotFound) {
			t.Fatalf("unknown downstream err = %v, want ErrThoughtNotFound", err)
		}
		if err := q.InsertBetween("d", newThought("u", 4)); !errors.Is(err, ErrDuplicateID) {
			t.Fatalf("duplicate new id err = %v, want ErrDuplicateID", err)
		}

		// A complete downstream is immutable (decision 5).
		q2 := depQueue(t)
		enqueueAll(t, q2, newThought("u", 4), withDeps(newThought("d", 4), "u"))
		if _, ok := q2.Dequeue(); !ok {
			t.Fatal("u not claimable")
		}
		if err := q2.Complete("u", "done"); err != nil {
			t.Fatal(err)
		}
		if _, ok := q2.Dequeue(); !ok {
			t.Fatal("d not claimable after u completed")
		}
		if err := q2.Complete("d", "done"); err != nil {
			t.Fatal(err)
		}
		err := q2.InsertBetween("d", newThought("mid", 4))
		if err == nil || !strings.Contains(err.Error(), "complete") {
			t.Fatalf("InsertBetween on complete downstream err = %v, want state-naming refusal", err)
		}
		if _, gerr := q2.GetThought("mid"); !errors.Is(gerr, ErrThoughtNotFound) {
			t.Fatalf("refused stage was enqueued: err=%v", gerr)
		}
	})

	t.Run("refuses a cycle introduced by the inserted stage", func(t *testing.T) {
		q := depQueue(t)
		enqueueAll(t, q, newThought("u", 4), withDeps(newThought("d", 4), "u"))
		// mid depends on u (matches the split) AND on d, while d is about
		// to depend on mid — a cycle only the candidate graph catches.
		newStage := withDeps(newThought("mid", 4), "u", "d")
		err := q.InsertBetween("d", newStage)
		if err == nil || !strings.Contains(err.Error(), "cycle") {
			t.Fatalf("cycle InsertBetween err = %v, want cycle rejection", err)
		}
		if _, gerr := q.GetThought("mid"); !errors.Is(gerr, ErrThoughtNotFound) {
			t.Fatalf("refused stage was enqueued: err=%v", gerr)
		}
		if got := thoughtDeps(t, q, "d"); !sameStrings(got, []string{"u"}) {
			t.Fatalf("refused InsertBetween changed d.DependsOn to %v", got)
		}
	})
}

// TestImplicitCreatorEdgeSurvivesRewireAndIsProtected pins ADR 0051
// decision 7: the explicit set is replaced but the queue re-adds the
// implicit creator edge, the implicit_dep tag is untouched and not
// writable through metadata (MergeMetadata or Update), and the implicit
// edge stays invisible to thought.Plan.
func TestImplicitCreatorEdgeSurvivesRewireAndIsProtected(t *testing.T) {
	q := depQueue(t)
	// parent is an interior stage (it depends on upstream), not the root of
	// its own split, so the implicit edge stays out of plan membership
	// (ADR 0052 decision 8, NAVI-679).
	parent := withDeps(newThought("parent", 4), "upstream")
	child := withDeps(newThought("child", 4), "parent", "up")
	child.Metadata = map[string]string{MetadataImplicitDep: "parent"}
	enqueueAll(t, q, newThought("upstream", 4), parent, newThought("up", 4), newThought("other", 4), child)

	// Rewire the explicit set: parent (implicit) is re-added.
	if err := q.UpdateDependencies("child", []string{"other"}); err != nil {
		t.Fatalf("rewire child: %v", err)
	}
	got, _ := q.GetThought("child")
	if !sameStrings(got.DependsOn, []string{"other", "parent"}) {
		t.Fatalf("child.DependsOn = %v, want explicit [other] plus implicit parent", got.DependsOn)
	}
	if got.Metadata[MetadataImplicitDep] != "parent" {
		t.Fatalf("implicit_dep tag changed to %q", got.Metadata[MetadataImplicitDep])
	}

	// Clearing the explicit set leaves the creator gate alone.
	if err := q.UpdateDependencies("child", []string{}); err != nil {
		t.Fatalf("clear child explicit deps: %v", err)
	}
	got, _ = q.GetThought("child")
	if !sameStrings(got.DependsOn, []string{"parent"}) {
		t.Fatalf("after clear child.DependsOn = %v, want [parent]", got.DependsOn)
	}

	// Naming the creator explicitly dedupes to one edge; the tag survives.
	if err := q.UpdateDependencies("child", []string{"parent", "other"}); err != nil {
		t.Fatalf("rewire child naming creator: %v", err)
	}
	got, _ = q.GetThought("child")
	if !sameStrings(got.DependsOn, []string{"parent", "other"}) {
		t.Fatalf("child.DependsOn = %v, want [parent other] without duplication", got.DependsOn)
	}

	// The implicit edge is invisible to plan membership in both directions.
	all := q.GetThoughts()
	if plan := Plan(got, all); len(plan) != 2 {
		t.Fatalf("Plan(child) members = %d, want 2 (child + explicit other only; implicit parent skipped)", len(plan))
	}

	// implicit_dep is queue-owned: refused through MergeMetadata and Update,
	// whether setting or attempting to clear it.
	for _, merge := range []map[string]string{
		{MetadataImplicitDep: "someone-else"},
		{MetadataImplicitDep: ""},
	} {
		err := q.MergeMetadata("child", merge)
		if err == nil || !strings.Contains(err.Error(), MetadataImplicitDep) {
			t.Fatalf("MergeMetadata(%v) err = %v, want refusal naming implicit_dep", merge, err)
		}
		if err := q.Update(ThoughtUpdate{ID: "child", Metadata: merge}); err == nil || !strings.Contains(err.Error(), MetadataImplicitDep) {
			t.Fatalf("Update(Metadata %v) err = %v, want refusal naming implicit_dep", merge, err)
		}
	}
	if err := q.Update(ThoughtUpdate{ID: "child", Metadata: map[string]string{MetadataOrigin: OriginSelf}}); err == nil {
		t.Fatal("Update accepted the queue-owned origin tag")
	}
	got, _ = q.GetThought("child")
	if got.Metadata[MetadataImplicitDep] != "parent" {
		t.Fatalf("after refused writes implicit_dep = %q, want parent", got.Metadata[MetadataImplicitDep])
	}

	// InsertBetween splits the explicit set only: the implicit creator edge
	// stays with the downstream and is not inherited by the new stage.
	if err := q.InsertBetween("child", newThought("mid", 4)); err != nil {
		t.Fatalf("InsertBetween child: %v", err)
	}
	mid, _ := q.GetThought("mid")
	if !sameStrings(mid.DependsOn, []string{"other"}) {
		t.Fatalf("new stage DependsOn = %v, want downstream's explicit set only", mid.DependsOn)
	}
	got, _ = q.GetThought("child")
	if !sameStrings(got.DependsOn, []string{"mid", "parent"}) {
		t.Fatalf("downstream after InsertBetween DependsOn = %v, want [mid parent]", got.DependsOn)
	}
	if got.Metadata[MetadataImplicitDep] != "parent" {
		t.Fatalf("InsertBetween lost implicit_dep tag: %v", got.Metadata)
	}
}

// TestEventGraphChangedEmittedAfterUnlock pins the emit contract for the
// new event: an observer that re-enters the queue from the handler must
// not deadlock, and it observes the committed state (NAVI-67).
func TestEventGraphChangedEmittedAfterUnlock(t *testing.T) {
	q := depQueue(t)
	var mu sync.Mutex
	var graphEvents []Event
	q.OnEvent(func(ev Event) {
		// Re-enter the queue the way a portal or gateway handler does.
		_ = q.GetThoughts()
		_, _ = q.GetThought(ev.ThoughtID)
		if ev.Kind == EventGraphChanged {
			mu.Lock()
			graphEvents = append(graphEvents, ev)
			mu.Unlock()
		}
	})
	enqueueAll(t, q, newThought("a", 4), newThought("b", 4))

	noHang(t, "Update", func() error {
		return q.Update(ThoughtUpdate{ID: "b", DependsOn: []string{"a"}, Prompt: ptrStr("rewritten")})
	})
	noHang(t, "UpdateDependencies", func() error {
		return q.UpdateDependencies("b", []string{"a"})
	})
	noHang(t, "InsertBetween", func() error {
		return q.InsertBetween("b", newThought("mid", 4))
	})

	mu.Lock()
	defer mu.Unlock()
	var bEvents []Event
	for _, ev := range graphEvents {
		if ev.ThoughtID == "b" {
			bEvents = append(bEvents, ev)
		}
	}
	// Update, UpdateDependencies and InsertBetween each emit for b.
	if len(bEvents) < 3 {
		t.Fatalf("EventGraphChanged for b = %d events, want at least 3: %+v", len(bEvents), bEvents)
	}
	if !strings.Contains(bEvents[0].Detail, "depends_on") || !strings.Contains(bEvents[0].Detail, "prompt") {
		t.Fatalf("first detail = %q, want depends_on and prompt named", bEvents[0].Detail)
	}

	// A refused mutation emits nothing: complete is immutable.
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("a not claimable")
	}
	if err := q.Complete("a", "done"); err != nil {
		t.Fatal(err)
	}
	before := len(graphEvents)
	if err := q.Update(ThoughtUpdate{ID: "a", Prompt: ptrStr("nope")}); err == nil {
		t.Fatal("Update(complete) accepted")
	}
	if got := len(graphEvents); got != before {
		t.Fatalf("refused update emitted %d EventGraphChanged", got-before)
	}
}
