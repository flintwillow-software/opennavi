package thought

import (
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

// ── NAVI-708 / ADR 0055: the derived ranking ────────────────────────────
//
// The rank is derived, never stored: these tests pin the two properties the
// issue asks for — a half-done chain outranks a fresh peer at equal urgency,
// and nothing in the rebalance touches the stored, editable Priority.

// chainNext builds a pending thought that belongs to the chain headed by
// root: its lineage names root as the first (and only) ancestor, which is
// what makes it a sibling of the running head rather than a fresh peer.
func chainNext(id, root string, prio int, created time.Time) *Thought {
	t := newThought(id, prio)
	t.Lineage = []string{root}
	t.CreatedAt = created
	return t
}

// TestRebalanceRanksHalfDoneChainAheadOfFreshPeer: the whole point of the
// rebalance. Two p1 thoughts, one the next stage of a chain whose head is
// running and one fresh; the chain's next stage is claimed first, and the
// fresh peer is not starved — it is second, not dropped.
func TestRebalanceRanksHalfDoneChainAheadOfFreshPeer(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 3, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()

	head := newThought("head", 1)
	head.CreatedAt = base
	if err := q.Enqueue(head); err != nil {
		t.Fatal(err)
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "head" {
		t.Fatalf("head not claimed: %v %v", got, ok)
	}

	// The fresh peer arrives FIRST and is older, so arrival alone would put
	// it ahead; the chain bonus has to overcome that.
	fresh := newThought("fresh", 1)
	fresh.CreatedAt = base.Add(time.Second)
	if err := q.Enqueue(fresh); err != nil {
		t.Fatal(err)
	}
	next := chainNext("next", "head", 1, base.Add(2*time.Second))
	if err := q.Enqueue(next); err != nil {
		t.Fatal(err)
	}

	got, ok := q.Dequeue()
	if !ok {
		t.Fatal("nothing claimable")
	}
	if got.ID != "next" {
		t.Fatalf("claimed %q first; a half-done chain's next stage outranks a fresh peer at equal urgency", got.ID)
	}
	second, ok := q.Dequeue()
	if !ok || second.ID != "fresh" {
		t.Fatalf("second claim = %v, %v; the fresh peer must still be scheduled", second, ok)
	}
}

// TestRebalanceLeavesStoredPriorityUntouched: Priority is user-visible state
// (BumpPriority writes it; ADR 0035 decision 6). The rebalance is derived
// state only, so every thought's Priority is byte-identical across a
// recompute — including after a BumpPriority, which is just another state
// change that triggers a fresh rebalance.
func TestRebalanceLeavesStoredPriorityUntouched(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 3, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	for i, p := range []int{1, 1, 4, 9} {
		tk := newThought(fmt.Sprintf("t%d", i), p)
		tk.CreatedAt = base.Add(time.Duration(i) * time.Second)
		if err := q.Enqueue(tk); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("nothing claimable")
	}
	// A chain sibling of the running thought, and an explicit bump.
	sib := chainNext("sib", "t0", 1, base.Add(time.Minute))
	if err := q.Enqueue(sib); err != nil {
		t.Fatal(err)
	}
	if err := q.BumpPriority("t2", 0); err != nil {
		t.Fatal(err)
	}

	before := map[string]int{}
	q.mu.Lock()
	for _, tk := range q.pending {
		before[tk.ID] = tk.Priority
	}
	q.rebalanceLocked()
	q.sortPending()
	for _, tk := range q.pending {
		if tk.Priority != before[tk.ID] {
			t.Errorf("%s Priority changed %d → %d; the rebalance must never write stored Priority", tk.ID, before[tk.ID], tk.Priority)
		}
	}
	q.mu.Unlock()

	// And the explicit bump is still what the user sees.
	got, err := q.GetThought("t2")
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 0 {
		t.Fatalf("BumpPriority result lost: Priority = %d, want 0", got.Priority)
	}
}

// TestRebalanceLockedIsIdempotent: recomputing from the same snapshot yields
// the same ranks, which is what makes concurrent enqueues safe — each
// enqueue recomputes from scratch under q.mu, so there is no delta to lose.
func TestRebalanceLockedIsIdempotent(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	head := newThought("head", 2)
	head.CreatedAt = base
	if err := q.Enqueue(head); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("head not claimable")
	}
	for i := 0; i < 3; i++ {
		tk := chainNext(fmt.Sprintf("n%d", i), "head", 2, base.Add(time.Duration(i)*time.Second))
		if err := q.Enqueue(tk); err != nil {
			t.Fatal(err)
		}
	}
	q.Enqueue(newThought("fresh", 2))

	q.mu.Lock()
	q.rebalanceLocked()
	first := make(map[string]rank, len(q.ranks))
	for k, v := range q.ranks {
		first[k] = v
	}
	q.rebalanceLocked()
	second := make(map[string]rank, len(q.ranks))
	for k, v := range q.ranks {
		second[k] = v
	}
	pendingIDs := make([]string, 0, len(q.pending))
	for _, tk := range q.pending {
		pendingIDs = append(pendingIDs, tk.ID)
	}
	q.mu.Unlock()

	if !reflect.DeepEqual(first, second) {
		t.Fatalf("rebalanceLocked is not idempotent:\nfirst  %+v\nsecond %+v", first, second)
	}
	if len(first) != len(pendingIDs) {
		t.Fatalf("ranks has %d entries for %d pending thoughts: %v", len(first), len(pendingIDs), pendingIDs)
	}
	for _, id := range pendingIDs {
		if _, ok := first[id]; !ok {
			t.Errorf("pending %s has no rank", id)
		}
	}
}

// TestDerivedRankDoesNotWidenPreemptionOrSlotEligibility: the rebalance is an
// ORDER change only. A derived-rank winner at equal priority must never
// preempt an equal-priority runner (ADR 0035 decision 10), and a reserved
// slot is never granted to a thought that did not qualify for it
// (reservedSlotBand is a capacity policy, not an urgency statement).
//
// The parts are ordered so that no enqueue ever takes the preempt path. In
// (a), (b) and (d) every pending thought is p4 and the runner is p4, so
// findSlotFor finds nothing free and preemptCandidate finds no strictly-higher
// victim — that is what makes their "claims nothing" assertions meaningful
// rather than a restatement of whatever the code happens to do.
//
// Part (c), run last, is NOT a no-preempt claim: its arrivals are p3, and a p3
// IS `high`, so findSlotFor does offer them the free reserved slot-1. What (c)
// pins is the FILL ORDER of that reserved slot between two equally eligible
// thoughts — rank decides, not urgency.
func TestDerivedRankDoesNotWidenPreemptionOrSlotEligibility(t *testing.T) {
	// slot-1 is Reserved, slot-2 is normal. A p4 is not `high`, so
	// findSlotFor never offers it the reserved slot-1 — that is the
	// load-bearing fact. head takes slot-2, and each part below pins one edge
	// of it.
	q, err := NewQueue(Config{MaxConcurrent: 2, PrioritySlots: 1, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()

	head := newThought("head", 4)
	head.CreatedAt = base
	if err := q.Enqueue(head); err != nil {
		t.Fatal(err)
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "head" {
		t.Fatalf("head not claimed: %v %v; a p4 skips the reserved slot-1 and takes slot-2", got, ok)
	}

	// (a) The chain's next stage: best derived rank in the queue and equal
	// urgency to the runner. It must not preempt, and it must not be claimable
	// while the only slot it could use is occupied.
	next := chainNext("next", "head", 4, base.Add(time.Second))
	if err := q.Enqueue(next); err != nil {
		t.Fatal(err)
	}
	victim, err := q.GetThought("head")
	if err != nil {
		t.Fatal(err)
	}
	if victim.PreemptedBy != "" || victim.PreemptRequested || victim.SteerRequested {
		t.Fatalf("a derived-rank winner at equal priority preempted the runner: %+v", victim)
	}
	if _, ok := q.Dequeue(); ok {
		t.Fatal("claimed while the only free slot was occupied — the rank must not widen slot eligibility")
	}

	// (b) The chain bonus is the strongest rank signal there is, and it must
	// not widen eligibility either: deep carries bonus 0 and still cannot be
	// claimed, and neither p4 arrival preempts the equal-priority runner.
	deep := chainNext("deep", "head", 4, base.Add(2*time.Second))
	if err := q.Enqueue(deep); err != nil {
		t.Fatal(err)
	}
	peer4 := newThought("peer4", 4)
	peer4.CreatedAt = base.Add(3 * time.Second)
	if err := q.Enqueue(peer4); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); ok {
		t.Fatal("claimed while the only free slot was occupied — a chain bonus must not widen slot eligibility")
	}
	victim, err = q.GetThought("head")
	if err != nil {
		t.Fatal(err)
	}
	if victim.PreemptedBy != "" || victim.PreemptRequested || victim.SteerRequested {
		t.Fatalf("an equal-priority arrival preempted the runner: %+v", victim)
	}

	// (d) Now the slot genuinely frees. head is PAUSED but still live —
	// rebalanceLocked counts q.paused — so next and deep both carry bonus 0
	// and peer4 carries 1; next is the older of the two bonus-0 thoughts, so
	// arrival decides between them.
	if err := q.PauseWithCheckpoint("head", nil); err != nil {
		t.Fatal(err)
	}
	got, ok := q.Dequeue()
	if !ok || got.ID != "next" {
		t.Fatalf("after the slot freed, dequeue = %v, %v; want next (bonus 0, older than deep)", got, ok)
	}

	// (c) LAST, with next holding slot-2 so slot-1 is free. A p3 IS `high`, so
	// findSlotFor offers both p3 arrivals the free reserved slot-1 and no
	// preempt path runs: reserved eligibility is granted by urgency alone and
	// then filled in rank order — head is paused-but-live, so sib3 is bonus 0
	// and peer3 bonus 1.
	sib3 := chainNext("sib3", "head", 3, base.Add(4*time.Second))
	if err := q.Enqueue(sib3); err != nil {
		t.Fatal(err)
	}
	peer3 := newThought("peer3", 3)
	peer3.CreatedAt = base.Add(5 * time.Second)
	if err := q.Enqueue(peer3); err != nil {
		t.Fatal(err)
	}
	got, ok = q.Dequeue()
	if !ok || got.ID != "sib3" {
		t.Fatalf("the reserved slot was not filled in rank order: got %v, %v; want sib3 (p3, bonus 0) ahead of peer3 (p3, bonus 1)", got, ok)
	}
}

// TestRebalanceUnderConcurrentEnqueues: the acceptance criterion's second
// half. Many enqueues race; every one serializes on q.mu and recomputes from
// a settled snapshot, so the queue ends with a rank for every pending
// thought, the same ranks a quiet recompute produces, and every explicitly
// set Priority intact.
func TestRebalanceUnderConcurrentEnqueues(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 4, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	head := newThought("head", 3)
	head.CreatedAt = base
	if err := q.Enqueue(head); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("head not claimable")
	}

	const n = 24
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("c%d", i)
			var tk *Thought
			if i%2 == 0 {
				tk = chainNext(id, "head", 3, base.Add(time.Duration(i)*time.Millisecond))
			} else {
				tk = newThought(id, 3)
				tk.CreatedAt = base.Add(time.Duration(i) * time.Millisecond)
			}
			if err := q.Enqueue(tk); err != nil {
				t.Errorf("enqueue %s: %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	q.mu.Lock()
	pendingIDs := make([]string, 0, len(q.pending))
	prios := map[string]int{}
	for _, tk := range q.pending {
		pendingIDs = append(pendingIDs, tk.ID)
		prios[tk.ID] = tk.Priority
	}
	live := make(map[string]rank, len(q.ranks))
	for k, v := range q.ranks {
		live[k] = v
	}
	got := len(q.ranks)
	q.rebalanceLocked()
	want := make(map[string]rank, len(q.ranks))
	for k, v := range q.ranks {
		want[k] = v
	}
	q.mu.Unlock()

	if got != len(pendingIDs) || got != n {
		t.Fatalf("ranks has %d entries for %d pending (want %d): %v", got, len(pendingIDs), n, pendingIDs)
	}
	// Every explicitly-set Priority survived the concurrent rebalances.
	for id, p := range prios {
		if p != 3 {
			t.Errorf("%s Priority = %d, want 3 — a concurrent rebalance clobbered it", id, p)
		}
	}
	if len(want) != len(pendingIDs) {
		t.Fatalf("quiet recompute produced %d ranks for %d pending", len(want), len(pendingIDs))
	}

	// (i) Non-vacuity: the ranks the concurrent enqueues settled on must be the
	// ranks a quiet recompute from the same pending set produces. Without this
	// the per-id checks below could pass on a map that was never recomputed.
	if !reflect.DeepEqual(live, want) {
		t.Fatalf("live ranks diverge from a quiet recompute:\nlive  %+v\nwant %+v", live, want)
	}

	// (ii) Per-id content: the rebalance derives the chain bonus and never
	// touches the stored urgency — even i is a chain sibling of the running
	// head, so it carries bonus 0; an odd i is a fresh peer and carries 1.
	for id, r := range live {
		var i int
		if _, err := fmt.Sscanf(id, "c%d", &i); err != nil {
			t.Fatalf("unexpected id %q: %v", id, err)
		}
		if r.urgency != 3 {
			t.Errorf("%s: urgency = %d, want 3 — a concurrent rebalance clobbered the stored priority", id, r.urgency)
		}
		wantBonus := 1
		if i%2 == 0 {
			wantBonus = 0 // even i is a chain sibling: lineage head, which is live
		}
		if r.chainBonus != wantBonus {
			t.Errorf("%s: chainBonus = %d, want %d", id, r.chainBonus, wantBonus)
		}
	}

	// (iii) ORDER, not just membership: the chain siblings must sort ahead of
	// every fresh peer, whatever interleaving the enqueues took.
	if len(pendingIDs) != n {
		t.Fatalf("pending has %d ids, want %d: %v", len(pendingIDs), n, pendingIDs)
	}
	seenOdd := false
	for _, id := range pendingIDs {
		var i int
		fmt.Sscanf(id, "c%d", &i)
		if i%2 == 1 {
			seenOdd = true
		} else if seenOdd {
			t.Errorf("even %s ranks behind an odd id: %v", id, pendingIDs)
		}
	}
}
