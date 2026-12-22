package thought

import (
	"testing"
)

// ── NAVI-707: chain-aware victim choice on a preemption tie ─────────────
//
// ADR 0035 decision 2 fixes WHO is preemptable: only a strictly
// lower-priority victim. When several running thoughts share that lowest
// priority, the scheduler used to fall through to the slot-type tiebreak
// (preferNormalSlotVictim) and pick whichever one it happened to reach
// first. For two equally-parkable victims that is the wrong choice when one
// of them is the head of a chain whose predecessors already completed:
// parking a mid-chain head throws away the work behind it, while parking a
// fresh head costs one warm-up.
//
// preferVictimOnTie breaks that tie by chainDepth — the number of
// transitive DependsOn predecessors that have reached complete. It is a
// TIEBREAK ONLY: it is consulted between two victims of equal (lowest)
// priority, never in place of the strict priority rule, and equal depths
// still fall through to the slot-type preference.
//
// chainDepth reads DependsOn, and only DependsOn. MetadataImplicitDep
// ("implicit_dep") is the CREATOR ID of an implicit scheduling edge (the
// creator is also named in DependsOn); it is thought.Plan, not the scheduler,
// that skips such an edge, and ADR 0015 decision 3 is about a completion
// satisfying a dependency. The tag must never contribute depth: a thought
// whose explicit chain is already satisfied must not look mid-chain because a
// stale implicit edge points at something complete.

// TestPreemptTiebreakPrefersFreshVictim is the core NAVI-707 case. Two
// equally-low-priority victims are running — "child", the head of a chain
// whose predecessor "pred" already completed, and "fresh", a standalone
// thought with no chain behind it — and both sit on normal slots, so the
// slot-type tiebreak cannot separate them. A p1 arrival must park "fresh":
// one warm-up lost, against discarding pred's completed work.
func TestPreemptTiebreakPrefersFreshVictim(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}

	// pred runs to completion first, so the dependency is satisfied when
	// child arrives and child's depth is 1 from the moment it is queued.
	if err := q.Enqueue(&Thought{ID: "pred", Prompt: "pred", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if claimed, ok := q.Dequeue(); !ok || claimed.ID != "pred" {
		t.Fatalf("pred claim = %+v, %v", claimed, ok)
	}
	if err := q.Complete("pred", "done"); err != nil {
		t.Fatal(err)
	}

	// child depends on the completed pred; fresh has no chain at all.
	child := &Thought{
		ID: "child", Prompt: "child", Priority: 2, Status: ThoughtPending,
		Metadata:  map[string]string{"identifier": "NAVI-707"},
		DependsOn: []string{"pred"},
	}
	if err := q.Enqueue(child); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "fresh", Prompt: "fresh", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"child", "fresh"} {
		claimed, ok := q.Dequeue()
		if !ok || claimed.ID != want {
			t.Fatalf("claim = %+v, %v; want %s", claimed, ok, want)
		}
	}

	// The depths the tiebreak reads: child 1 (pred completed), fresh 0.
	q.mu.Lock()
	childTh, okChild := q.findByID("child")
	freshTh, okFresh := q.findByID("fresh")
	gotChild, gotFresh := 0, 0
	if okChild {
		gotChild = chainDepth(childTh, q.findByID)
	}
	if okFresh {
		gotFresh = chainDepth(freshTh, q.findByID)
	}
	q.mu.Unlock()
	if !okChild || !okFresh {
		t.Fatal("child and fresh must both be resolvable while running")
	}
	if gotChild != 1 {
		t.Fatalf("chainDepth(child) = %d, want 1 (pred completed)", gotChild)
	}
	if gotFresh != 0 {
		t.Fatalf("chainDepth(fresh) = %d, want 0 (no dependencies)", gotFresh)
	}

	// SETUP CONSTRAINT: after the two claims at MaxConcurrent=2 the running
	// set holds exactly child and fresh. Enqueueing another thought here
	// would run preemption and park a victim before the assertion below, so
	// the candidate is built as a bare value and never enqueued.
	urgent := &Thought{ID: "urgent", Prompt: "urgent", Priority: 1, Status: ThoughtPending}
	q.mu.Lock()
	victim := q.preemptCandidate(urgent)
	q.mu.Unlock()
	if victim != "fresh" {
		t.Fatalf("tiebreak picked %q, want fresh (chainDepth 0 vs child's 1)", victim)
	}
}

// TestPreemptTiebreakStillYieldsToStrictPriority: the chain tiebreak is a
// preference between equal-priority victims, never a guard. A p0 arrival
// preempts the mid-chain victim when that is the only one available — a
// completed predecessor does not make a thought un-preemptable.
func TestPreemptTiebreakStillYieldsToStrictPriority(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}

	if err := q.Enqueue(&Thought{ID: "pred", Prompt: "pred", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if claimed, ok := q.Dequeue(); !ok || claimed.ID != "pred" {
		t.Fatalf("pred claim = %+v, %v", claimed, ok)
	}
	if err := q.Complete("pred", "done"); err != nil {
		t.Fatal(err)
	}

	child := &Thought{
		ID: "child", Prompt: "child", Priority: 2, Status: ThoughtPending,
		Metadata:  map[string]string{"identifier": "NAVI-707"},
		DependsOn: []string{"pred"},
	}
	if err := q.Enqueue(child); err != nil {
		t.Fatal(err)
	}
	if claimed, ok := q.Dequeue(); !ok || claimed.ID != "child" {
		t.Fatalf("child claim = %+v, %v", claimed, ok)
	}

	// Sanity: this victim really is mid-chain, so the test would catch a
	// tiebreak that accidentally became a guard.
	q.mu.Lock()
	running, okRun := q.findByID("child")
	depth := 0
	if okRun {
		depth = chainDepth(running, q.findByID)
	}
	victim := q.preemptCandidate(&Thought{ID: "outage", Prompt: "outage", Priority: 0})
	q.mu.Unlock()

	if depth != 1 {
		t.Fatalf("chainDepth(child) = %d, want 1; the fixture is not mid-chain", depth)
	}
	if victim != "child" {
		t.Fatalf("p0 preemptor picked %q, want child (strict priority beats the chain preference)", victim)
	}
}

// TestEqualPriorityStillNeverPreempts: two equally urgent things do not
// outrank each other (ADR 0035 decision 2), and chain depth does not change
// that. A p2 arrival against two running p2 victims — one fresh, one
// mid-chain — picks nothing, whichever it would have preferred.
func TestEqualPriorityStillNeverPreempts(t *testing.T) {
	// MaxConcurrent=3: two normal slots for the victims, and a third held
	// by a higher-priority filler so the arrival has no free slot and would
	// preempt if it were allowed to.
	q, err := NewQueue(Config{MaxConcurrent: 3}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}

	// The p1 filler claims first, and sorts ahead of everything else.
	if err := q.Enqueue(&Thought{ID: "filler", Prompt: "filler", Priority: 1, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if claimed, ok := q.Dequeue(); !ok || claimed.ID != "filler" {
		t.Fatalf("filler claim = %+v, %v", claimed, ok)
	}

	if err := q.Enqueue(&Thought{ID: "pred", Prompt: "pred", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if claimed, ok := q.Dequeue(); !ok || claimed.ID != "pred" {
		t.Fatalf("pred claim = %+v, %v", claimed, ok)
	}
	if err := q.Complete("pred", "done"); err != nil {
		t.Fatal(err)
	}

	child := &Thought{
		ID: "child", Prompt: "child", Priority: 2, Status: ThoughtPending,
		Metadata:  map[string]string{"identifier": "NAVI-707"},
		DependsOn: []string{"pred"},
	}
	if err := q.Enqueue(child); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "fresh", Prompt: "fresh", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"child", "fresh"} {
		claimed, ok := q.Dequeue()
		if !ok || claimed.ID != want {
			t.Fatalf("claim = %+v, %v; want %s", claimed, ok, want)
		}
	}

	q.mu.Lock()
	victim := q.preemptCandidate(&Thought{ID: "peer", Prompt: "peer", Priority: 2, Status: ThoughtPending})
	q.mu.Unlock()
	if victim != "" {
		t.Fatalf("equal-priority arrival picked victim %q, want no victim", victim)
	}
}

// TestChainDepthSemantics pins what chainDepth counts, case by case:
//
//   - a completed predecessor counts, and the walk continues through it
//     (an all-complete two-link chain is depth 2, not 1);
//   - a predecessor that has NOT completed counts for nothing and is not
//     walked through: a paused predecessor makes its dependent look fresh,
//     because the chain behind it is unreachable through an incomplete edge;
//   - a dependency the lookup cannot resolve counts for nothing — a missing
//     edge is not investment.
func TestChainDepthSemantics(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 1}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(id string) (*Thought, bool) { return q.findByID(id) }

	// ── an all-complete two-link chain is depth 2 ─────────────────────
	// root → mid → head, each completed in turn, then head runs.
	if err := q.Enqueue(&Thought{ID: "root", Prompt: "root", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("root claim failed")
	}
	if err := q.Complete("root", "done"); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "mid", Prompt: "mid", Priority: 2, Status: ThoughtPending, DependsOn: []string{"root"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("mid claim failed")
	}
	if err := q.Complete("mid", "done"); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "head", Prompt: "head", Priority: 2, Status: ThoughtPending, DependsOn: []string{"mid"}}); err != nil {
		t.Fatal(err)
	}

	q.mu.Lock()
	head, okHead := q.findByID("head")
	gotHead := 0
	if okHead {
		gotHead = chainDepth(head, lookup)
	}
	q.mu.Unlock()
	if !okHead {
		t.Fatal("head must resolve while pending")
	}
	if gotHead != 2 {
		t.Fatalf("chainDepth(all-complete two-link chain) = %d, want 2", gotHead)
	}

	// ── a PAUSED predecessor is not counted, and not walked through ───
	// A paused thought is reached by parking a running one; Pause,
	// ParkWithReason and ParkWithHandoff all require a running thought.
	if _, ok := q.Dequeue(); !ok { // head is the only pending thought
		t.Fatal("head claim failed")
	}
	if err := q.Pause("head"); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "after-pause", Prompt: "after-pause", Priority: 2, Status: ThoughtPending, DependsOn: []string{"head"}}); err != nil {
		t.Fatal(err)
	}

	q.mu.Lock()
	pausedHead, okPaused := q.findByID("head")
	afterPause, okAfter := q.findByID("after-pause")
	gotPaused, gotAfter := 0, 0
	if okPaused {
		gotPaused = chainDepth(pausedHead, lookup)
	}
	if okAfter {
		gotAfter = chainDepth(afterPause, lookup)
	}
	q.mu.Unlock()
	if !okPaused || !okAfter {
		t.Fatal("head and after-pause must both resolve")
	}
	if pausedHead.Status != ThoughtPaused {
		t.Fatalf("head status = %s, want %s (the fixture must park it)", pausedHead.Status, ThoughtPaused)
	}
	// Pausing head does not erase the chain already behind it: head keeps
	// depth 2 (mid and root are complete). What the pause changes is the
	// view through head — after-pause sits behind an incomplete edge.
	if gotPaused != 2 {
		t.Fatalf("chainDepth(head with an all-complete chain behind it) = %d, want 2", gotPaused)
	}
	if gotAfter != 0 {
		t.Fatalf("chainDepth(dependent of a paused thought) = %d, want 0 (an incomplete edge is not walked through)", gotAfter)
	}

	// ── a missing dependency is not investment ────────────────────────
	// Built as a bare value, never enqueued: validateDeps would reject an
	// unknown dependency id at the door.
	orphan := &Thought{
		ID: "orphan", Prompt: "orphan", Priority: 2, Status: ThoughtPending,
		DependsOn: []string{"no-such-thought"},
	}
	if got := chainDepth(orphan, lookup); got != 0 {
		t.Fatalf("chainDepth(missing dependency) = %d, want 0", got)
	}

	// Defensive edges: a nil thought, a nil lookup, and a self-cycle each
	// resolve to 0 rather than panicking or recursing forever.
	if got := chainDepth(nil, lookup); got != 0 {
		t.Fatalf("chainDepth(nil thought) = %d, want 0", got)
	}
	if got := chainDepth(orphan, nil); got != 0 {
		t.Fatalf("chainDepth(nil lookup) = %d, want 0", got)
	}
	if got := chainDepth(&Thought{ID: "self", DependsOn: []string{"self"}}, lookup); got != 0 {
		t.Fatalf("chainDepth(self-dependency) = %d, want 0", got)
	}

	// —— implicit_dep is a TAG, not the edge: the depth is real ———————
	// A real implicit creator child: its creator "creator" (completed just
	// below, with no chain of its own) is named in DependsOn, and the
	// implicit_dep tag merely records that same creator. The depth 1 comes
	// from that real DependsOn edge — the tag on its own contributes
	// nothing, which is why a thought whose explicit chain is satisfied
	// cannot look mid-chain on a stale tag.
	if err := q.Enqueue(&Thought{ID: "creator", Prompt: "creator", Priority: 2, Status: ThoughtPending}); err != nil {
		t.Fatal(err)
	}
	if _, ok := q.Dequeue(); !ok {
		t.Fatal("creator claim failed")
	}
	if err := q.Complete("creator", "done"); err != nil {
		t.Fatal(err)
	}
	implicit := &Thought{
		ID: "child-of-creator", Prompt: "child-of-creator", Priority: 2, Status: ThoughtPending,
		DependsOn: []string{"creator"},
		Metadata:  map[string]string{MetadataImplicitDep: "creator"},
	}
	if got := chainDepth(implicit, lookup); got != 1 {
		t.Fatalf("chainDepth(real creator edge to a complete creator) = %d, want 1", got)
	}
	// The tag without the edge is depth 0: strip DependsOn and the walk sees
	// nothing, because only DependsOn is read.
	taggedOnly := &Thought{
		ID: "tagged-only", Prompt: "tagged-only", Priority: 2, Status: ThoughtPending,
		Metadata: map[string]string{MetadataImplicitDep: "creator"},
	}
	if got := chainDepth(taggedOnly, lookup); got != 0 {
		t.Fatalf("chainDepth(implicit_dep tag with no DependsOn) = %d, want 0 (only DependsOn is read)", got)
	}
}

// TestPreemptTiebreakDepthBeatsSlotType pins the ORDER of the tiebreak: chain
// depth is primary, slot type only a strict secondary at equal depth. The two
// victims are arranged so the old slot-type-first rule and the new depth-first
// rule disagree: "foreground-fresh" holds the foreground slot and has NO chain
// behind it, while "normal-deep" holds a normal slot and is the head of a chain
// whose predecessor already completed. A non-foreground p1 arrival must park
// the FRESH victim — the old rule preferred the normal slot regardless of
// depth, which parked the mid-chain head and threw away the completed
// predecessor's work. The check runs in both insertion orders, so the scan
// order cannot decide it.
func TestPreemptTiebreakDepthBeatsSlotType(t *testing.T) {
	build := func(t *testing.T, foregroundFirst bool) *Queue {
		t.Helper()
		// One normal slot (index 0) and one foreground slot (index 1).
		q, err := NewQueue(Config{MaxConcurrent: 2, ForegroundSlots: 1}, NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		// pred completes first, so normal-deep has a real chain behind it.
		if err := q.Enqueue(&Thought{ID: "pred", Prompt: "pred", Priority: 2, Status: ThoughtPending}); err != nil {
			t.Fatal(err)
		}
		if claimed, ok := q.Dequeue(); !ok || claimed.ID != "pred" {
			t.Fatalf("pred claim = %+v, %v", claimed, ok)
		}
		if err := q.Complete("pred", "done"); err != nil {
			t.Fatal(err)
		}

		foregroundFresh := &Thought{ID: "foreground-fresh", Prompt: "ff", Priority: 2, Status: ThoughtPending, Foreground: true}
		normalDeep := &Thought{
			ID: "normal-deep", Prompt: "nd", Priority: 2, Status: ThoughtPending,
			DependsOn: []string{"pred"},
		}
		order := []*Thought{foregroundFresh, normalDeep}
		if !foregroundFirst {
			order = []*Thought{normalDeep, foregroundFresh}
		}
		for _, th := range order {
			if err := q.Enqueue(th); err != nil {
				t.Fatal(err)
			}
		}
		claimed := map[string]bool{}
		for i := 0; i < 2; i++ {
			c, ok := q.Dequeue()
			if !ok {
				t.Fatal("expected two claims")
			}
			claimed[c.ID] = true
		}
		if !claimed["foreground-fresh"] || !claimed["normal-deep"] {
			t.Fatalf("both victims must be running, got %v", claimed)
		}
		return q
	}

	for _, foregroundFirst := range []bool{true, false} {
		q := build(t, foregroundFirst)

		// The depths the tiebreak reads, and the slot kinds it must not let
		// outrank them.
		q.mu.Lock()
		ff, okFF := q.findByID("foreground-fresh")
		nd, okND := q.findByID("normal-deep")
		ffDepth, ndDepth := 0, 0
		if okFF {
			ffDepth = chainDepth(ff, q.findByID)
		}
		if okND {
			ndDepth = chainDepth(nd, q.findByID)
		}
		q.mu.Unlock()
		if !okFF || !okND {
			t.Fatal("both victims must resolve while running")
		}
		if ffDepth != 0 || ndDepth != 1 {
			t.Fatalf("depths = (%d, %d), want (0, 1): the fixture must separate depth from slot type", ffDepth, ndDepth)
		}

		// A non-foreground p1 arrival. Built bare and never enqueued, so the
		// running set is exactly the two victims.
		urgent := &Thought{ID: "urgent", Prompt: "urgent", Priority: 1, Status: ThoughtPending}
		q.mu.Lock()
		victim := q.preemptCandidate(urgent)
		q.mu.Unlock()
		if victim != "foreground-fresh" {
			t.Fatalf("foregroundFirst=%v: tiebreak picked %q, want foreground-fresh (depth is primary, slot type only secondary)", foregroundFirst, victim)
		}
	}
}

// TestPreemptTiebreakEqualDepthFallsBackToNormalSlot pins the EQUAL-depth arm
// of the tiebreak: when both victims are equally fresh, chain depth cannot
// separate them, so the choice falls through to the slot-type preference.
// "foreground-fresh" holds the foreground slot and "normal-fresh" a normal
// slot, both with no chain behind them; a non-foreground p1 arrival must park
// the NORMAL-slot victim — whose freed slot it can claim by ordinary
// scheduling — rather than the foreground-slot one, which it only reaches
// through the cross-lane claim exemption. Without the fallthrough the tie would
// be decided by scan order, so both insertion orders are checked.
func TestPreemptTiebreakEqualDepthFallsBackToNormalSlot(t *testing.T) {
	build := func(t *testing.T, foregroundFirst bool) *Queue {
		t.Helper()
		// One normal slot (index 0) and one foreground slot (index 1).
		q, err := NewQueue(Config{MaxConcurrent: 2, ForegroundSlots: 1}, NewMemoryStore())
		if err != nil {
			t.Fatal(err)
		}
		// Both victims are bare and equally fresh: no chain behind either.
		foregroundFresh := &Thought{ID: "foreground-fresh", Prompt: "ff", Priority: 2, Status: ThoughtPending, Foreground: true}
		normalFresh := &Thought{ID: "normal-fresh", Prompt: "nf", Priority: 2, Status: ThoughtPending}

		order := []*Thought{foregroundFresh, normalFresh}
		if !foregroundFirst {
			order = []*Thought{normalFresh, foregroundFresh}
		}
		for _, th := range order {
			if err := q.Enqueue(th); err != nil {
				t.Fatal(err)
			}
		}
		claimed := map[string]bool{}
		for i := 0; i < 2; i++ {
			c, ok := q.Dequeue()
			if !ok {
				t.Fatal("expected two claims")
			}
			claimed[c.ID] = true
		}
		if !claimed["foreground-fresh"] || !claimed["normal-fresh"] {
			t.Fatalf("both victims must be running, got %v", claimed)
		}
		return q
	}

	for _, foregroundFirst := range []bool{true, false} {
		q := build(t, foregroundFirst)

		// Both depths must be 0: the fallthrough is only reachable at equal
		// depth, so a non-zero depth here would mean the fixture changed shape.
		q.mu.Lock()
		ff, okFF := q.findByID("foreground-fresh")
		nf, okNF := q.findByID("normal-fresh")
		ffDepth, nfDepth := 0, 0
		if okFF {
			ffDepth = chainDepth(ff, q.findByID)
		}
		if okNF {
			nfDepth = chainDepth(nf, q.findByID)
		}
		q.mu.Unlock()
		if !okFF || !okNF {
			t.Fatal("both victims must resolve while running")
		}
		if ffDepth != 0 || nfDepth != 0 {
			t.Fatalf("depths = (%d, %d), want (0, 0): the fixture must be an equal-depth tie", ffDepth, nfDepth)
		}

		// A non-foreground p1 arrival. Built bare and never enqueued, so the
		// running set is exactly the two victims.
		urgent := &Thought{ID: "urgent", Prompt: "urgent", Priority: 1, Status: ThoughtPending}
		q.mu.Lock()
		victim := q.preemptCandidate(urgent)
		q.mu.Unlock()
		if victim != "normal-fresh" {
			t.Fatalf("foregroundFirst=%v: tiebreak picked %q, want normal-fresh (equal depth must fall through to the slot-type preference)", foregroundFirst, victim)
		}
	}
}
