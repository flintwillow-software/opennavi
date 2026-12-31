package thought

import (
	"testing"
	"time"
)

// ── NAVI-724: the priority-reserved lane ────────────────────────────────
//
// Config.PrioritySlots carves a reserved *head* out of the slot pool: the
// first PrioritySlots slots are Reserved, and findSlotFor offers one of them
// to a thought whose EffectivePriority() <= reservedSlotBand (3) — the band
// is INCLUSIVE (p1..p3 eligible, p4+ not). Eligibility is a capacity policy,
// unrelated to preemption (reservedSlotBand's doc comment; ADR 0035 removed
// the fixed preemption threshold).
//
// The composition this pins is the one Bastilli runs (NAVI-706): MaxConcurrent
// 2, PrioritySlots 1, ForegroundSlots 0. The pool is [slot-1 Reserved,
// slot-2 ordinary]. An eligible thought takes the Reserved slot first; a p4+
// thought can only ever take the ordinary slot.
//
// The lane is what lets a p1 arrival claim a slot while a p3 runs, instead of
// parking the p3 to make room: the running p3's PreemptedBy stays empty.
//
// The boundary test pins the inclusive edge the issue asked about: a p3
// thought CAN claim a Reserved slot, a p4 thought CANNOT.

// reservedSlotNavi is the NAVI-706 composition: two slots, one reserved for
// the priority lane, no foreground lane. With MaxConcurrent 2 and
// PrioritySlots 1 the pool is [slot-1 Reserved, slot-2 ordinary].
func reservedSlotNavi(t *testing.T) *Queue {
	t.Helper()
	q, err := NewQueue(Config{
		MaxConcurrent:  2,
		PrioritySlots:  1,
		SlotExhaustion: PolicyQueue,
	}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// TestPriorityReservedLane: a p1 arrival claims a slot while a p3 is running
// and the running p3 is NOT parked (PreemptedBy stays empty). The p3 took the
// Reserved slot (it is in the band) and the p1 claims the ordinary slot-2 —
// either way the arrival starts without preempting the running work.
func TestPriorityReservedLane(t *testing.T) {
	q := reservedSlotNavi(t)
	base := time.Now().UTC()

	// The ordinary work: a p3 runs. It is in the reserved band, so it takes
	// the Reserved head slot-1.
	running := newThought("running-p3", 3)
	running.CreatedAt = base
	if err := q.Enqueue(running); err != nil {
		t.Fatal(err)
	}
	got, ok := q.Dequeue()
	if !ok || got.ID != "running-p3" {
		t.Fatalf("running-p3 not claimed: %v %v", got, ok)
	}
	if got.SlotID != "slot-1" {
		t.Fatalf("the running p3 took %s, want the Reserved slot-1", got.SlotID)
	}

	// The arrival: a p1, while slot-1 is held and the ordinary slot-2 is
	// free.
	arrival := newThought("arrival-p1", 1)
	arrival.CreatedAt = base.Add(time.Second)
	if err := q.Enqueue(arrival); err != nil {
		t.Fatal(err)
	}

	// The running p3 must not be parked: the arrival has a slot of its own.
	victim, err := q.GetThought("running-p3")
	if err != nil {
		t.Fatal(err)
	}
	if victim.PreemptedBy != "" || victim.PreemptRequested || victim.SteerRequested {
		t.Fatalf("a p1 arrival preempted the running p3 instead of using a free slot: %+v", victim)
	}

	// And the arrival is claimable.
	claimed, ok := q.Dequeue()
	if !ok || claimed.ID != "arrival-p1" {
		t.Fatalf("the p1 arrival did not claim the free slot: %v %v", claimed, ok)
	}
	if claimed.SlotID != "slot-2" {
		t.Fatalf("the p1 arrival claimed %s, want the ordinary slot-2", claimed.SlotID)
	}
}

// TestReservedSlotBandBoundary pins the inclusive edge of the eligibility
// band: a p3 thought CAN claim a Reserved slot (reservedSlotBand is
// inclusive), a p4 thought CANNOT — it is offered ordinary capacity only.
func TestReservedSlotBandBoundary(t *testing.T) {
	// p3: eligible. With both slots free it takes the Reserved head slot-1.
	t.Run("p3 can claim the reserved slot", func(t *testing.T) {
		q := reservedSlotNavi(t)
		base := time.Now().UTC()

		p3 := newThought("eligible-p3", 3)
		p3.CreatedAt = base
		if err := q.Enqueue(p3); err != nil {
			t.Fatal(err)
		}
		got, ok := q.Dequeue()
		if !ok || got.ID != "eligible-p3" {
			t.Fatalf("p3 not claimed: %v %v", got, ok)
		}
		if got.SlotID != "slot-1" {
			t.Fatalf("p3 took %s, want the Reserved slot-1 (band is inclusive)", got.SlotID)
		}
	})

	// p4: not eligible. With both slots free it takes the ordinary slot-2;
	// with slot-2 held it is not claimable at all — findSlotFor skips the
	// Reserved slot-1 for a p4.
	t.Run("p4 cannot claim the reserved slot", func(t *testing.T) {
		q := reservedSlotNavi(t)
		base := time.Now().UTC()

		// An eligible p1 takes the Reserved slot-1, so the ordinary slot-2
		// is the only free slot.
		runner := newThought("runner-p1", 1)
		runner.CreatedAt = base
		if err := q.Enqueue(runner); err != nil {
			t.Fatal(err)
		}
		if got, ok := q.Dequeue(); !ok || got.ID != "runner-p1" || got.SlotID != "slot-1" {
			t.Fatalf("runner-p1 not in the Reserved slot: %v %v", got, ok)
		}

		// A p4 may use the ordinary slot-2 (it is not the reserved slot).
		p4 := newThought("ineligible-p4", 4)
		p4.CreatedAt = base.Add(time.Second)
		if err := q.Enqueue(p4); err != nil {
			t.Fatal(err)
		}
		got, ok := q.Dequeue()
		if !ok || got.ID != "ineligible-p4" {
			t.Fatalf("p4 not claimed: %v %v", got, ok)
		}
		if got.SlotID != "slot-2" {
			t.Fatalf("a p4 thought took %s — the Reserved slot is for p1..p3 only", got.SlotID)
		}

		// Now both slots are held; a second p4 must not claim a Reserved
		// slot, and none is free anyway — this pins that p4 is never
		// offered slot-1.
		p4b := newThought("ineligible-p4b", 4)
		p4b.CreatedAt = base.Add(2 * time.Second)
		if err := q.Enqueue(p4b); err != nil {
			t.Fatal(err)
		}
		if got, ok := q.Dequeue(); ok {
			t.Fatalf("a p4 thought claimed %s while no ordinary slot was free", got.SlotID)
		}
	})
}

// TestReservedSlotBandIsInclusive: the boundary is p3 (yes) / p4 (no) — the
// band's exclusive edge. A p4 thought with a free ordinary slot claims that
// slot; it never claims the Reserved one. This is the same property the
// boundary test pins, stated against findSlotFor directly so the eligibility
// table is visible in one place.
func TestReservedSlotBandIsInclusive(t *testing.T) {
	q := reservedSlotNavi(t)
	for _, tc := range []struct {
		prio int
		want string
	}{
		{1, "slot-1"},
		{2, "slot-1"},
		{3, "slot-1"},
		{4, "slot-2"},
		{5, "slot-2"},
	} {
		tt := newThought("probe", tc.prio)
		if got := q.findSlotFor(tt); got != tc.want {
			t.Errorf("priority %d: findSlotFor = %q, want %q (band is p1..p3 inclusive)", tc.prio, got, tc.want)
		}
	}
}
