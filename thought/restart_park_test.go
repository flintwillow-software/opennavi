package thought

import (
	"strings"
	"testing"
	"time"
)

// ── NAVI-727: a shutdown park is interrupted, not deliberate ───────────────
//
// A graceful restart used to leave the queue wedged: workLoop drained every
// claimable pending thought after the run's ctx was cancelled, and runOne's
// ctx-cancel branch parked each one (PauseWithCheckpoint → ParkDeliberate).
// On restart, reconciliation keeps `paused` paused, so the whole queue stayed
// parked — the running thought's checkpoint never resumed either.
//
// The split: a park the runtime makes when shutting down is ParkInterrupted
// (the process that stamped it is gone, so recovery resumes it); a park a
// person or the navi chose is ParkDeliberate (stays paused across a restart).

// TestInterruptedParkIsResumedOnRestart: a thought the runtime parked while
// shutting down comes back claimable in a fresh queue over the same store.
func TestInterruptedParkIsResumedOnRestart(t *testing.T) {
	store := NewMemoryStore()
	q1, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1, FlushInterval: -1}, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := q1.Enqueue(newThought("t1", 4)); err != nil {
		t.Fatal(err)
	}
	if got, ok := q1.Dequeue(); !ok || got.ID != "t1" {
		t.Fatalf("Dequeue = %v (ok=%v), want t1", got, ok)
	}
	// What runOne does on ctx cancel: park with the checkpoint, as interrupted.
	if err := q1.ParkWithHandoff("t1", []byte("navicp1:[]"), ParkInterrupted); err != nil {
		t.Fatal(err)
	}
	got1, err := q1.GetThought("t1")
	if err != nil {
		t.Fatal(err)
	}
	if got1.Status != ThoughtPaused || got1.ParkReason != ParkInterrupted {
		t.Fatalf("after interrupted park: status=%s reason=%s, want paused/interrupted", got1.Status, got1.ParkReason)
	}

	// A fresh queue over the same store is the restart.
	q2, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1, FlushInterval: -1}, store)
	if err != nil {
		t.Fatal(err)
	}
	got2, err := q2.GetThought("t1")
	if err != nil {
		t.Fatal(err)
	}
	if got2.Status != ThoughtPending {
		t.Fatalf("after restart: status = %s, want pending (an interrupted park is resumed)", got2.Status)
	}
	if got2.ParkReason != "" {
		t.Errorf("after restart: park_reason = %q, want cleared", got2.ParkReason)
	}
	claimed, ok := q2.Dequeue()
	if !ok || claimed.ID != "t1" {
		t.Fatalf("after restart Dequeue = %v (ok=%v), want the resumed t1", claimed, ok)
	}
	if want := "navicp1:[]"; string(claimed.Checkpoint) != want {
		t.Errorf("checkpoint after restart = %q, want %q (the interrupted park keeps it)", claimed.Checkpoint, want)
	}
	// The handoff floor names the shutdown, not a preemption by urgent work.
	if !strings.Contains(got2.HandoffNote, "shut down") {
		t.Errorf("shutdown handoff note = %q, want it to name the shutdown", got2.HandoffNote)
	}
	if strings.Contains(got2.HandoffNote, "more urgent work") {
		t.Errorf("shutdown handoff note = %q, must not read as a preemption", got2.HandoffNote)
	}
}

// TestDeliberateParkVariantsSurviveRestart: a thoughts_update / ParkWithReason
// pause is as deliberate as PauseWithCheckpoint — none of them is resumed by a
// restart.
func TestDeliberateParkVariantsSurviveRestart(t *testing.T) {
	for name, pause := range map[string]func(*Queue, string) error{
		"shelf (ParkWithReason)": func(q *Queue, id string) error { return q.ParkWithReason(id, "not actionable: an echo") },
		"update pause": func(q *Queue, id string) error {
			return q.Update(ThoughtUpdate{ID: id, Action: ActionPause, Reason: "superseded"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := NewMemoryStore()
			q1, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1, FlushInterval: -1}, store)
			if err != nil {
				t.Fatal(err)
			}
			if err := q1.Enqueue(newThought("shelf", 4)); err != nil {
				t.Fatal(err)
			}
			if _, ok := q1.Dequeue(); !ok {
				t.Fatal("expected to claim shelf")
			}
			if err := pause(q1, "shelf"); err != nil {
				t.Fatal(err)
			}
			q2, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1, FlushInterval: -1}, store)
			if err != nil {
				t.Fatal(err)
			}
			got, err := q2.GetThought("shelf")
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != ThoughtPaused {
				t.Fatalf("after restart: status = %s, want paused (%s must survive)", got.Status, name)
			}
		})
	}
}

// TestResumedThoughtParksDeliberatelyAfterRestart: resuming an interrupted
// thought clears the interrupted reason, so a LATER deliberate pause on the
// same thought is not resurrected on the next restart (a stale ParkInterrupted
// would have).
func TestResumedThoughtParksDeliberatelyAfterRestart(t *testing.T) {
	store := NewMemoryStore()
	cfg := Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1, FlushInterval: -1}
	q1, err := NewQueue(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := q1.Enqueue(newThought("t", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q1.Dequeue(); !ok {
		t.Fatal("expected to claim t")
	}
	if err := q1.ParkWithHandoff("t", []byte("navicp1:[]"), ParkInterrupted); err != nil {
		t.Fatal(err)
	}
	if err := q1.Resume("t"); err != nil {
		t.Fatal(err)
	}
	got, _ := q1.GetThought("t")
	if got.ParkReason != "" {
		t.Fatalf("park_reason after Resume = %q, want cleared", got.ParkReason)
	}
	if _, ok := q1.Dequeue(); !ok {
		t.Fatal("expected to claim t after resume")
	}
	if err := q1.PauseWithCheckpoint("t", nil); err != nil {
		t.Fatal(err)
	}

	q2, err := NewQueue(cfg, store)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := q2.GetThought("t")
	if after.Status != ThoughtPaused {
		t.Fatalf("after restart status = %s, want paused (the later pause was deliberate)", after.Status)
	}
	if after.ParkReason != ParkDeliberate {
		t.Errorf("after restart park_reason = %q, want %q", after.ParkReason, ParkDeliberate)
	}
}

// TestDeliberateParkSurvivesRestart: a park someone chose (a shelf, an
// operator pause, the model's thoughts_update) stays paused across a restart —
// the queue must not resurrect work someone stopped (ADR 0035 decision 8).
func TestDeliberateParkSurvivesRestart(t *testing.T) {
	store := NewMemoryStore()
	q1, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1, FlushInterval: -1}, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := q1.Enqueue(newThought("shelf", 4)); err != nil {
		t.Fatal(err)
	}
	if _, ok := q1.Dequeue(); !ok {
		t.Fatal("expected to claim shelf")
	}
	if err := q1.PauseWithCheckpoint("shelf", nil); err != nil {
		t.Fatal(err)
	}

	q2, err := NewQueue(Config{MaxConcurrent: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1, FlushInterval: -1}, store)
	if err != nil {
		t.Fatal(err)
	}
	got, err := q2.GetThought("shelf")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != ThoughtPaused {
		t.Fatalf("after restart: status = %s, want paused (a deliberate park survives)", got.Status)
	}
	if gc, ok := q2.Dequeue(); ok && gc.ID == "shelf" {
		t.Fatal("a deliberately parked thought must not be claimable after a restart")
	}
}

// TestReconcileResumesInterruptedParkOnStartup: the datastore-bound navi path
// adopts persisted rows through reconcileOnce rather than recover(), so the
// same rule must hold there: interrupted → pending, deliberate → paused.
func TestReconcileResumesInterruptedParkOnStartup(t *testing.T) {
	st := newExtStore()
	// Rows a previous process left behind.
	extWrite(st, &Thought{ID: "interrupted", Prompt: "was running", Priority: 4, Status: ThoughtPaused, ParkReason: ParkInterrupted})
	extWrite(st, &Thought{ID: "deliberate", Prompt: "shelved", Priority: 4, Status: ThoughtPaused, ParkReason: ParkDeliberate})

	q, stop := reconcileQueue(t, Config{MaxConcurrent: 2}, st)
	defer stop()

	waitReconcile(t, 2*time.Second, func() bool {
		got, err := q.GetThought("interrupted")
		return err == nil && got.Status == ThoughtPending
	}, "interrupted park resumed to pending")
	gotI, _ := q.GetThought("interrupted")
	if gotI.ParkReason != "" {
		t.Errorf("resumed thought park_reason = %q, want cleared", gotI.ParkReason)
	}

	gotD, err := q.GetThought("deliberate")
	if err != nil {
		t.Fatal(err)
	}
	if gotD.Status != ThoughtPaused {
		t.Errorf("deliberate park status after reconcile = %s, want paused", gotD.Status)
	}
	if claimed, ok := q.Dequeue(); ok && claimed.ID == "deliberate" {
		t.Fatal("a deliberately parked thought must not be claimable")
	}
}
