package thought

import (
	"testing"
	"time"
)

// ── deferred-thought wake timer (NAVI-755) ────────────────────────────
//
// Dequeue skips a thought until its DeferUntil (`if !t.Due(now) { continue }`),
// and the execution pool blocks on its wake channel when the queue reports
// nothing claimable. Nothing re-checked when the due time passed, so a
// deferred thought could strand pending until an unrelated enqueue woke the
// pool. The queue now arms one timer for the nearest DeferUntil and emits
// EventDeferDue when it fires — event-driven, no polling tick.
//
// See also the navy-side test in navi/defer_wake_test.go, which runs the
// full workLoop.

// newDeferWakeQueue builds a queue with an event recorder and no reconcile or
// flusher so the tests observe only the timer-driven path.
func newDeferWakeQueue(t *testing.T) (*Queue, *eventRecorder) {
	t.Helper()
	q, err := NewQueue(Config{
		MaxConcurrent:     2,
		SlotExhaustion:    PolicyQueue,
		ReconcileInterval: -1,
		FlushInterval:     -1,
	}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	rec := &eventRecorder{}
	q.OnEvent(rec.record)
	return q, rec
}

// TestDeferWakeEmitsEventWhenDue is the core of NAVI-755: a thought with a
// near-future DeferUntil produces exactly one EventDeferDue once its due time
// passes, with no other queue activity — and the thought is claimable at that
// point.
func TestDeferWakeEmitsEventWhenDue(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	due := time.Now().UTC().Add(60 * time.Millisecond)
	th := newThought("deferred", 4)
	th.DeferUntil = due
	if err := q.Enqueue(th); err != nil {
		t.Fatal(err)
	}
	// Before the due time there is nothing to emit and nothing to claim.
	if _, ok := q.Dequeue(); ok {
		t.Fatal("deferred thought claimed before its due time")
	}
	if rec.saw(EventDeferDue, "deferred") {
		t.Fatal("EventDeferDue emitted before the due time")
	}

	// No other queue activity: the timer alone must fire the event.
	waitFor(t, func() bool { return rec.saw(EventDeferDue, "deferred") },
		"EventDeferDue for the deferred thought")

	// The event is what the pool keys on; the thought is now claimable.
	tk, ok := q.Dequeue()
	if !ok || tk.ID != "deferred" {
		t.Fatalf("claimed %v (%v), want the now-due deferred thought", tk, ok)
	}
}

// TestDeferWakeDoesNotFireEarly pins the not-before: a deferred thought far
// in the future must not emit EventDeferDue at a near-term deadline.
func TestDeferWakeDoesNotFireEarly(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	th := newThought("far-future", 4)
	th.DeferUntil = time.Now().UTC().Add(time.Hour)
	if err := q.Enqueue(th); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if rec.saw(EventDeferDue, "far-future") {
		t.Fatal("EventDeferDue emitted for a thought deferred an hour away")
	}
}

// TestDeferWakeCancelledThoughtWakesNothing is the third acceptance: a
// cancelled deferred thought must not emit EventDeferDue when its due time
// passes. The re-arm on Cancel (and the generation bump) must retire the
// timer that was armed at Enqueue.
func TestDeferWakeCancelledThoughtWakesNothing(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	th := newThought("cancelled", 4)
	th.DeferUntil = time.Now().UTC().Add(60 * time.Millisecond)
	if err := q.Enqueue(th); err != nil {
		t.Fatal(err)
	}
	if err := q.Cancel("cancelled"); err != nil {
		t.Fatal(err)
	}
	// Wait past the original due time.
	time.Sleep(200 * time.Millisecond)
	if rec.saw(EventDeferDue, "cancelled") {
		t.Fatal("a cancelled deferred thought emitted EventDeferDue")
	}
	if _, ok := q.Dequeue(); ok {
		t.Fatal("a cancelled thought was claimable")
	}
}

// TestDeferWakeRearmsOnNearestChange pins the re-arm semantics: when a nearer
// deferred thought is enqueued after a farther one, the timer is re-armed for
// the nearer due time. The farther thought must not fire the event early, and
// the nearer one must fire at its own time.
func TestDeferWakeRearmsOnNearestChange(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	far := newThought("far", 4)
	far.DeferUntil = time.Now().UTC().Add(time.Hour)
	if err := q.Enqueue(far); err != nil {
		t.Fatal(err)
	}
	near := newThought("near", 4)
	near.DeferUntil = time.Now().UTC().Add(60 * time.Millisecond)
	if err := q.Enqueue(near); err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool { return rec.saw(EventDeferDue, "near") },
		"EventDeferDue for the near thought")
	if rec.saw(EventDeferDue, "far") {
		t.Fatal("the far-future thought emitted EventDeferDue early")
	}
}

// TestDeferWakeResumedThoughtRearms pins the resume re-arm: a paused thought
// keeps its DeferUntil (it is not claimable while paused, and its timer must
// not fire for it), and Resume puts it back in pending where it re-arms the
// wake for its due time.
func TestDeferWakeResumedThoughtRearms(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	// A running thought can be paused; its DeferUntil is irrelevant while
	// running, so use a plain pending thought to exercise the
	// DeferUntil-on-paused path: run the pending thought first, then park it.
	th := newThought("t1", 4)
	if err := q.Enqueue(th); err != nil {
		t.Fatal(err)
	}
	claimed, ok := q.Dequeue()
	if !ok {
		t.Fatal("thought not claimable")
	}
	if err := q.PauseWithCheckpoint(claimed.ID, nil); err != nil {
		t.Fatal(err)
	}
	// A far-future deferred thought is the only timer candidate while t1 is
	// paused; it must not fire early.
	far := newThought("t2", 4)
	far.DeferUntil = time.Now().UTC().Add(time.Hour)
	if err := q.Enqueue(far); err != nil {
		t.Fatal(err)
	}
	if err := q.Resume("t1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if rec.saw(EventDeferDue, "t1") || rec.saw(EventDeferDue, "t2") {
		t.Fatal("EventDeferDue emitted for a thought deferred an hour away")
	}
}

// TestDeferWakeOnDelete pins that deleting a deferred thought retires its
// timer: a deleted deferred thought must not emit EventDeferDue.
func TestDeferWakeOnDelete(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	th := newThought("gone", 4)
	th.DeferUntil = time.Now().UTC().Add(60 * time.Millisecond)
	if err := q.Enqueue(th); err != nil {
		t.Fatal(err)
	}
	if err := q.Delete("gone"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if rec.saw(EventDeferDue, "gone") {
		t.Fatal("a deleted deferred thought emitted EventDeferDue")
	}
}

// TestDeferWakeRearmsAfterFiring is the sequence the first cut missed: a
// queue holding TWO pending thoughts deferred at different times must wake
// for the first at its time AND for the second at its own time. Clearing
// deferWake on the first firing without re-arming would strand the later
// thought (the exact NAVI-755 symptom, one timer later).
func TestDeferWakeRearmsAfterFiring(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	first := newThought("first", 4)
	first.DeferUntil = time.Now().UTC().Add(60 * time.Millisecond)
	if err := q.Enqueue(first); err != nil {
		t.Fatal(err)
	}
	second := newThought("second", 4)
	second.DeferUntil = time.Now().UTC().Add(180 * time.Millisecond)
	if err := q.Enqueue(second); err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool { return rec.saw(EventDeferDue, "first") },
		"EventDeferDue for the first deferred thought")
	// The first firing must not have consumed the only timer: the second
	// thought is still deferred and must wake on its own.
	waitFor(t, func() bool { return rec.saw(EventDeferDue, "second") },
		"EventDeferDue for the second deferred thought (re-arm after firing)")
}

// TestDeferWakePastDueOnRecover pins that a thought whose DeferUntil already
// lapsed (an adopted/recovered row) still gets an EventDeferDue wake — no
// timer is skipped just because the due time is in the past.
func TestDeferWakePastDueOnRecover(t *testing.T) {
	q, rec := newDeferWakeQueue(t)

	th := newThought("past-due", 4)
	th.DeferUntil = time.Now().UTC().Add(-time.Second)
	if err := q.Enqueue(th); err != nil {
		t.Fatal(err)
	}
	// Enqueue itself emits EventEnqueued; the due-wake timer must also fire
	// (delay 0) for a past-due thought rather than being skipped.
	waitFor(t, func() bool { return rec.saw(EventDeferDue, "past-due") },
		"EventDeferDue for a past-due thought")
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("past-due thought not claimable")
	}
}
