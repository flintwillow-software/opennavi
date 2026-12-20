package thought

import (
	"context"
	"sync"
	"testing"
	"time"
)

// ── NAVI-666: cross-lane preemption and foreground reservation ──────────
//
// ADR 0050 decision 7: a strictly-higher-priority non-foreground thought may
// preempt a lower-priority foreground thought, and preemption is exempt from
// the slot-type reservation for the preemptor's claim. The exemption is
// narrow — on the claim path (the preemptor may take the foreground slot its
// victim vacated, for that run), NOT in findSlotFor, so ordinary scheduling
// keeps the reservation intact.

// foregroundSlotOf returns the ID of the queue's foreground slot and the ID
// of the thought holding it (empty if free).
func foregroundSlotOf(t *testing.T, q *Queue) (slotID, holder string) {
	t.Helper()
	for _, s := range q.Slots() {
		if s.Foreground {
			if slotID != "" {
				t.Fatalf("expected one foreground slot, found at least %q and %q", slotID, s.ID)
			}
			slotID, holder = s.ID, s.ThoughtID
		}
	}
	if slotID == "" {
		t.Fatal("queue has no foreground slot")
	}
	return slotID, holder
}

// TestNonForegroundPreemptsForegroundAndClaimsVacatedSlot is the end-to-end
// trace through the queue: a p0 non-foreground thought preempts a p4
// foreground thought that holds the reserved slot and the normal slot is busy,
// the victim parks with its checkpoint and handoff floor, and the preemptor is
// claimed onto the vacated foreground slot. When the preemptor completes, the
// victim auto-resumes on the foreground slot, while an ordinary pending
// non-foreground thought still cannot claim that free foreground slot.
func TestNonForegroundPreemptsForegroundAndClaimsVacatedSlot(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, ForegroundSlots: 1, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}

	// Occupy the normal slot with a higher-priority non-foreground thought,
	// so the foreground thought is the lowest-priority running victim.
	if err := q.Enqueue(&Thought{ID: "fill", Prompt: "daemon", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if claimed, ok := q.Dequeue(); !ok || claimed.ID != "fill" {
		t.Fatalf("fill claim = %+v, %v", claimed, ok)
	}

	// The p4 foreground victim claims the reserved foreground slot.
	victim := &Thought{ID: "fg-victim", Prompt: "interactive", Priority: 4, Status: ThoughtPending, Foreground: true}
	if err := q.Enqueue(victim); err != nil {
		t.Fatal(err)
	}
	claimedVictim, ok := q.Dequeue()
	if !ok || claimedVictim.ID != "fg-victim" {
		t.Fatalf("fg-victim claim = %+v, %v", claimedVictim, ok)
	}
	fgSlot, holder := foregroundSlotOf(t, q)
	if holder != "fg-victim" || claimedVictim.SlotID != fgSlot {
		t.Fatalf("foreground slot %q held by %q (victim slot %q), want fg-victim", fgSlot, holder, claimedVictim.SlotID)
	}

	// p0 non-foreground arrival: no free slot, strictly higher priority than
	// the foreground victim → p0 cancels it.
	if err := q.Enqueue(&Thought{ID: "urgent", Prompt: "outage", Priority: 0, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	preempted, _ := q.GetThought("fg-victim")
	if !preempted.PreemptRequested || preempted.PreemptedBy != "urgent" {
		t.Fatalf("p0 non-foreground did not preempt the p4 foreground thought: %+v", preempted)
	}

	// Before the victim yields, the slot is still occupied — the preemptor
	// must not claim anything yet.
	if claimed, ok := q.Dequeue(); ok {
		t.Fatalf("preemptor claimed while the victim still holds the slot: %+v", claimed)
	}

	// The worker yields: parks the victim with its checkpoint and the
	// runtime handoff floor, freeing the foreground slot.
	if err := q.ParkWithHandoff("fg-victim", []byte("cp"), ParkPreempted); err != nil {
		t.Fatal(err)
	}
	parked, _ := q.GetThought("fg-victim")
	if parked.Status != ThoughtPaused || !parked.IsPreemptionPark() {
		t.Fatalf("victim is not a preemption park: %+v", parked)
	}
	if string(parked.Checkpoint) != "cp" {
		t.Fatalf("victim checkpoint = %q, want cp", string(parked.Checkpoint))
	}
	if parked.HandoffNote == "" {
		t.Fatal("victim parked without the handoff floor")
	}

	// A pending ordinary non-foreground thought still cannot claim the free
	// foreground slot (findSlotFor is untouched); the urgent preemptor is
	// the only thought granted the vacated slot.
	if err := q.Enqueue(&Thought{ID: "other", Prompt: "ordinary", Priority: 3, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	q.mu.Lock()
	ordinary := q.findSlotFor(q.mustPending(t, "other"))
	exempt := q.preemptClaimSlotFor(q.mustPending(t, "urgent"))
	q.mu.Unlock()
	if ordinary != "" {
		t.Fatalf("ordinary non-foreground thought got slot %q from findSlotFor; the reservation must hold", ordinary)
	}
	if exempt != fgSlot {
		t.Fatalf("preemptor's claim exemption = %q, want the vacated foreground slot %q", exempt, fgSlot)
	}

	// The preemptor claims the vacated foreground slot and runs.
	claimed, ok := q.Dequeue()
	if !ok || claimed.ID != "urgent" {
		t.Fatalf("preemptor claim = %+v, %v, want urgent on the vacated foreground slot", claimed, ok)
	}
	if claimed.Foreground {
		t.Fatal("test setup: the preemptor must be non-foreground")
	}
	if claimed.SlotID != fgSlot {
		t.Fatalf("preemptor slot = %q, want the vacated foreground slot %q", claimed.SlotID, fgSlot)
	}
	if _, holder := foregroundSlotOf(t, q); holder != "urgent" {
		t.Fatalf("foreground slot holder = %q, want urgent", holder)
	}

	// The exemption is spent on that claim: when the preemptor completes the
	// victim auto-resumes onto the foreground slot, and the ordinary pending
	// thought (p3, more urgent than the p4 victim) is still not offered the
	// free foreground slot — the reservation outranks backlog priority.
	if err := q.Complete("urgent", "done"); err != nil {
		t.Fatal(err)
	}
	resumed, _ := q.GetThought("fg-victim")
	if resumed.Status != ThoughtPending {
		t.Fatalf("victim status after preemptor completion = %q, want pending (auto-resumed)", resumed.Status)
	}
	next, ok := q.Dequeue()
	if !ok || next.ID != "fg-victim" {
		t.Fatalf("next claim = %+v, %v; want the resumed foreground victim (ordinary non-foreground thought must not take the reserved slot)", next, ok)
	}
	if next.SlotID != fgSlot || string(next.Checkpoint) != "cp" {
		t.Fatalf("resumed victim = slot %q checkpoint %q, want slot %q checkpoint cp", next.SlotID, string(next.Checkpoint), fgSlot)
	}
}

// mustPending returns the queue's pending thought with the given id. Caller
// holds q.mu.
func (q *Queue) mustPending(t *testing.T, id string) *Thought {
	t.Helper()
	th, _ := q.findIn(q.pending, id)
	if th == nil {
		t.Fatalf("thought %q is not pending", id)
	}
	return th
}

// TestNonForegroundSteerPreemptionClaimsVacatedForegroundSlot: the p1+ steer
// band crosses the foreground boundary the same way as the p0 cancel band —
// the steered victim parks, the preemptor's claim takes the vacated slot, and
// the exemption is not a permanent widening of the foreground reservation.
func TestNonForegroundSteerPreemptionClaimsVacatedForegroundSlot(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, ForegroundSlots: 1, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "fill", Prompt: "daemon", Priority: 1, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("fill claim failed")
	}
	if err := q.Enqueue(&Thought{ID: "fg-victim", Prompt: "interactive", Priority: 4, Status: ThoughtPending, Foreground: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("fg-victim claim failed")
	}
	fgSlot, _ := foregroundSlotOf(t, q)

	// p2 non-foreground: strictly higher than the p4 foreground victim →
	// steers it (not cancels).
	if err := q.Enqueue(&Thought{ID: "respond", Prompt: "urgent-ish", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	victim, _ := q.GetThought("fg-victim")
	if victim.PreemptRequested || !victim.SteerRequested || victim.PreemptedBy != "respond" {
		t.Fatalf("p2 non-foreground must steer the p4 foreground thought: %+v", victim)
	}
	if err := q.ParkWithHandoff("fg-victim", []byte("cp"), ParkPreempted); err != nil {
		t.Fatal(err)
	}
	claimed, ok := q.Dequeue()
	if !ok || claimed.ID != "respond" || claimed.SlotID != fgSlot {
		t.Fatalf("steer preemptor claim = %+v, %v; want respond on vacated foreground slot %q", claimed, ok, fgSlot)
	}

	// After this run the preemptor is ordinary scheduling again: even if it
	// is parked and resumed, it cannot claim a foreground slot as a
	// non-foreground thought.
	if err := q.Pause("respond"); err != nil {
		t.Fatal(err)
	}
	// Free the normal slot so the resumed preemptor has somewhere ordinary
	// to go, and take the foreground slot with a foreground thought.
	if err := q.Pause("fill"); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "fg-next", Prompt: "interactive next", Priority: 4, Status: ThoughtPending, Foreground: true}); err != nil {
		t.Fatal(err)
	}
	if err := q.Resume("respond"); err != nil {
		t.Fatal(err)
	}
	if err := q.Resume("fill"); err != nil {
		t.Fatal(err)
	}
	// fg-next takes the reserved foreground slot; fill/respond take normal
	// capacity; the exemption was consumed and did not leak.
	got := map[string]string{}
	for i := 0; i < 2; i++ {
		c, ok := q.Dequeue()
		if !ok {
			t.Fatalf("claim %d: nothing claimable", i)
		}
		got[c.ID] = c.SlotID
	}
	if got["fg-next"] != fgSlot {
		t.Fatalf("fg-next slot = %q, want the reserved foreground slot %q", got["fg-next"], fgSlot)
	}
	if _, ok := q.Dequeue(); ok {
		t.Fatal("a third thought claimed into a full queue")
	}
}

// TestForegroundReservationStandsAgainstSameOrLowerPriorityNonForeground:
// the cross-lane preemption rule only ever applies to a STRICTLY higher
// priority. Equal or lower priority non-foreground arrivals do not preempt a
// foreground thought, and a normal thought cannot claim a free foreground slot.
func TestForegroundReservationStandsAgainstSameOrLowerPriorityNonForeground(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, ForegroundSlots: 1, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "fg", Prompt: "interactive", Priority: 4, Status: ThoughtPending, Foreground: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("fg claim failed")
	}

	equal := &Thought{ID: "equal", Prompt: "same priority", Priority: 4, Status: ThoughtPending}
	if victim := q.preemptCandidate(equal); victim != "" {
		t.Fatalf("equal-priority non-foreground picked victim %q, want none", victim)
	}
	lower := &Thought{ID: "lower", Prompt: "lower priority", Priority: 6, Status: ThoughtPending}
	if victim := q.preemptCandidate(lower); victim != "" {
		t.Fatalf("lower-priority non-foreground picked victim %q, want none", victim)
	}
	if err := q.Enqueue(equal); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(lower); err != nil {
		t.Fatal(err)
	}
	got, _ := q.GetThought("fg")
	if got.PreemptRequested || got.SteerRequested || got.PreemptedBy != "" {
		t.Fatalf("equal/lower priority non-foreground preempted the foreground thought: %+v", got)
	}
}

// TestPoolNonForegroundPreemptsForegroundThought: the same cross-lane
// preemption end-to-end through the worker Pool. A p0 non-foreground thought
// preempts a running p4 foreground thought (cancelling its run), the worker
// parks the victim with its checkpoint, and the preemptor is claimed and runs
// on the foreground slot the victim vacated.
func TestPoolNonForegroundPreemptsForegroundThought(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, ForegroundSlots: 1, SlotExhaustion: PolicyQueue, ReconcileInterval: -1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	fgSlot, _ := foregroundSlotOf(t, q)

	started := make(chan string, 8)
	urgentSlot := make(chan string, 1)
	type resumedRun struct{ slot, checkpoint string }
	resumed := make(chan resumedRun, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	calls := map[string]int{}
	var events []Event
	q.OnEvent(func(ev Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	deadline := time.After(5 * time.Second)

	p := NewPool(q, RunnerFunc(func(ctx context.Context, th *Thought) error {
		started <- th.ID
		mu.Lock()
		calls[th.ID]++
		n := calls[th.ID]
		mu.Unlock()
		switch th.ID {
		case "fg-victim":
			if n == 1 {
				<-ctx.Done()
				th.Checkpoint = []byte("cp")
				return ctx.Err()
			}
			// The auto-resumed second run: report the slot and checkpoint
			// the queue handed back.
			resumed <- resumedRun{slot: th.SlotID, checkpoint: string(th.Checkpoint)}
			return nil
		case "urgent":
			urgentSlot <- th.SlotID
			return nil
		default: // fill: occupy the normal slot until the test ends
			<-release
			return nil
		}
	}), 2)
	p.Start()
	defer p.StopAndWait()
	defer close(release)

	if err := q.Enqueue(&Thought{ID: "fill", Prompt: "daemon", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "fg-victim", Prompt: "interactive", Priority: 4, Status: ThoughtPending, Foreground: true}); err != nil {
		t.Fatal(err)
	}
	// Wait until both slots are occupied: the normal slot by fill, the
	// foreground slot by fg-victim.
	running := map[string]bool{}
	for len(running) < 2 {
		select {
		case id := <-started:
			running[id] = true
		case <-deadline:
			t.Fatalf("runners did not start both thoughts: %v", running)
		}
	}
	if !running["fill"] || !running["fg-victim"] {
		t.Fatalf("running set = %v, want fill and fg-victim", running)
	}
	if _, holder := foregroundSlotOf(t, q); holder != "fg-victim" {
		t.Fatalf("foreground slot held by %q, want fg-victim", holder)
	}

	// p0 non-foreground arrival preempts the p4 foreground victim.
	if err := q.Enqueue(&Thought{ID: "urgent", Prompt: "outage", Priority: 0, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}

	// Wait for the preemptor to run on the freed foreground slot and then
	// complete, which auto-resumes the victim onto the same slot.
	select {
	case slot := <-urgentSlot:
		if slot != fgSlot {
			t.Fatalf("preemptor ran on slot %q, want the vacated foreground slot %q", slot, fgSlot)
		}
	case <-deadline:
		t.Fatal("preemptor never ran on the freed foreground slot")
	}
	waitFor(t, func() bool {
		got, err := q.GetThought("urgent")
		return err == nil && got.Status == ThoughtComplete
	}, "preemptor should complete")

	select {
	case got := <-resumed:
		if got.slot != fgSlot {
			t.Fatalf("resumed victim slot = %q, want the foreground slot %q", got.slot, fgSlot)
		}
		if got.checkpoint != "cp" {
			t.Fatalf("resumed victim checkpoint = %q, want cp", got.checkpoint)
		}
	case <-deadline:
		t.Fatal("victim never auto-resumed after its preemptor completed")
	}

	// The victim's park was a preemption park, recorded on the event stream
	// while the preemptor ran.
	mu.Lock()
	var sawPaused, sawCompleted bool
	for _, ev := range events {
		switch {
		case ev.Kind == EventPaused && ev.ThoughtID == "fg-victim" && ev.Detail == string(ParkPreempted):
			sawPaused = true
		case ev.Kind == EventCompleted && ev.ThoughtID == "urgent":
			sawCompleted = true
		}
	}
	mu.Unlock()
	if !sawPaused {
		t.Fatal("victim was not parked as a preemption victim by its worker")
	}
	if !sawCompleted {
		t.Fatal("preemptor completion was not observed")
	}
	waitFor(t, func() bool {
		got, err := q.GetThought("fg-victim")
		return err == nil && got.Status == ThoughtComplete && got.PreemptedBy == ""
	}, "victim should finish its auto-resumed run with the release edge cleared")
}
