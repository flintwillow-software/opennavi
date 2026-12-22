package thought

import (
	"strings"
	"testing"
)

// ── the deliberate-park deadlock (NAVI-709) ─────────────────────────────
//
// ADR 0052's mid-run pivot idiom is: create the successor, then park
// yourself. The successor names its creator as a dependency (explicitly, or
// implicitly through the NAVI-657 creator edge in tool/thoughts/thoughts.go),
// and the creator then parks with a stated reason. A deliberate park is not
// "complete" — depsSatisfied (queue.go) accepts only ThoughtComplete — so the
// successor can never be claimed.
//
// The fix is to make that stall VISIBLE, not to release the dependent: a
// deliberate park is a hand-off and the parked thought can be resumed, so
// failing the dependents would foreclose the resume. EventChainStalled
// reports the pending dependents of a park (NAVI-709, option 2).

// TestDeliberateParkReportsItsStrandedDependents is the queue-level repro of
// the ADR 0052 pivot: parent creates the successor that names the parent, then
// parks deliberately. The park must emit EventChainStalled naming the
// successor, and the successor must stay pending — blocked, not failed.
func TestDeliberateParkReportsItsStrandedDependents(t *testing.T) {
	q := depQueue(t)

	var events []Event
	q.OnEvent(func(ev Event) { events = append(events, ev) })

	parent := newThought("pivot-parent", 2)
	if err := q.Enqueue(parent); err != nil {
		t.Fatal(err)
	}
	// The parent is claimed, i.e. actively running, when it queues its
	// successor.
	claimed, ok := q.Dequeue()
	if !ok || claimed.ID != "pivot-parent" {
		t.Fatalf("parent not claimable: %v (ok=%v)", claimed, ok)
	}

	successor := withDeps(newThought("pivot-successor", 2), "pivot-parent")
	if err := q.Enqueue(successor); err != nil {
		t.Fatal(err)
	}

	// The pivot: park deliberately, with a reason, exactly as ADR 0036
	// decision 5 describes. The parent will be resumed later — it is not
	// finished.
	if err := q.ParkWithReason("pivot-parent", "yielding to more urgent work"); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(t, q, "pivot-parent"); got != ThoughtPaused {
		t.Fatalf("parent status = %q, want %q", got, ThoughtPaused)
	}

	// (i) The park is REPORTED: an EventChainStalled names the parked
	// thought in ThoughtID and the stranded dependent in Detail.
	var stalled *Event
	for i := range events {
		if events[i].Kind == EventChainStalled {
			stalled = &events[i]
		}
	}
	if stalled == nil {
		t.Fatalf("no EventChainStalled emitted for the park; events=%v", kinds(events))
	}
	if stalled.ThoughtID != "pivot-parent" {
		t.Fatalf("EventChainStalled ThoughtID = %q, want the parked pivot-parent", stalled.ThoughtID)
	}
	if !strings.Contains(stalled.Detail, "pivot-successor") {
		t.Fatalf("EventChainStalled Detail = %q, want it to name the stranded dependent pivot-successor", stalled.Detail)
	}
	// The reason distinguishes a deliberate park from a preemption.
	if !strings.Contains(stalled.Detail, string(ParkDeliberate)) {
		t.Fatalf("EventChainStalled Detail = %q, want it to carry the park reason %q", stalled.Detail, ParkDeliberate)
	}

	// (ii) The dependent is REPORTED, never failed: it must still be
	// pending, because the parent can be resumed.
	if got := statusOf(t, q, "pivot-successor"); got != ThoughtPending {
		t.Fatalf("successor status = %q, want %q (a park reports, it does not fail)", got, ThoughtPending)
	}

	// (iii) It is still correctly reported as blocked — contrast with
	// propagateFailure, which fails dependents of a failed/cancelled
	// dependency. The stall is visible through UnmetDependencies too.
	unmet := UnmetDependencies(successor, q.GetThoughts())
	if len(unmet) != 1 || unmet[0] != "pivot-parent" {
		t.Fatalf("UnmetDependencies(successor) = %v, want [pivot-parent]", unmet)
	}
}

// TestPausedChainClearsWhenTheParentResumes pins the other half of the
// contract: resuming and completing the parent does release the successor,
// so the report is about a stall that a resume can clear — not about
// dependency edges in general, and not a terminal outcome.
func TestPausedChainClearsWhenTheParentResumes(t *testing.T) {
	q := depQueue(t)

	parent := newThought("pivot-parent-2", 2)
	if err := q.Enqueue(parent); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("parent not claimable")
	}
	if err := q.Enqueue(withDeps(newThought("pivot-successor-2", 2), "pivot-parent-2")); err != nil {
		t.Fatal(err)
	}
	if err := q.ParkWithReason("pivot-parent-2", "yielding"); err != nil {
		t.Fatal(err)
	}

	// Resume and finish the parent.
	if err := q.Resume("pivot-parent-2"); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("resumed parent not claimable")
	}
	if err := q.Complete("pivot-parent-2", "stage done"); err != nil {
		t.Fatal(err)
	}
	next, ok := q.Dequeue()
	if !ok || next.ID != "pivot-successor-2" {
		t.Fatalf("after the parent completed, claim = %v (ok=%v), want the successor", next, ok)
	}
}

// TestParkWithNoDependentsEmitsNoStall pins that the common park — one with
// nothing waiting on it — stays quiet: no chain_stalled noise.
func TestParkWithNoDependentsEmitsNoStall(t *testing.T) {
	q := depQueue(t)

	var events []Event
	q.OnEvent(func(ev Event) { events = append(events, ev) })

	if err := q.Enqueue(newThought("lone-parent", 2)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("parent not claimable")
	}
	if err := q.ParkWithReason("lone-parent", "yielding"); err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if ev.Kind == EventChainStalled {
			t.Fatalf("EventChainStalled emitted for a park with no dependents: %q", ev.Detail)
		}
	}
}

func kinds(events []Event) []EventKind {
	out := make([]EventKind, 0, len(events))
	for _, ev := range events {
		out = append(out, ev.Kind)
	}
	return out
}
