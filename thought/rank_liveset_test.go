package thought

import (
	"testing"
	"time"
)

// ── NAVI-708 rework: the live set behind the derived rank ───────────────
//
// The chain bonus (ADR 0055) is derived from WHICH thoughts are live when
// rebalanceLocked counts live[lineageRoot]. These tests pin the two ways that
// count could go wrong, through the observable claim order (Dequeue) rather
// than q.ranks, so they do not depend on the rank type's export status.
//
// Polarity, read off queue.go: rank.chainBonus is 0 for a pending thought
// whose lineage root has a live member — a half-done chain — and 1 for a
// fresh peer; rank.less sorts 0 first. "Has the chain bonus" means 0.

// TestCancelledRootDoesNotConferAChainBonus pins blocker 1. cancelLocked
// parks a cancelled thought in q.running (terminal, kept for inspection), so
// without the live-set guard in rebalanceLocked a cancelled chain root kept
// live[root] > 0 forever and every pending member of its lineage ranked as if
// the chain were still half-done — a phantom bonus that outranks fresh work
// for good. A cancelled root is dead: its orphan is a fresh peer, not a
// half-done chain, and must not be promoted over an older fresh thought.
//
// Mechanics: a running thought must be Paused before Cancel succeeds, and
// cancelLocked's paused branch fails dependents — so the orphan shares only
// the cancelled root's Lineage and must NOT depend on it.
func TestCancelledRootDoesNotConferAChainBonus(t *testing.T) {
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
	if err := q.PauseWithCheckpoint("head", nil); err != nil {
		t.Fatal(err)
	}
	if err := q.Cancel("head"); err != nil {
		t.Fatal(err)
	}

	// The fresh peer is OLDER, so arrival alone puts it first; only a phantom
	// chain bonus could lift the orphan above it.
	fresh := newThought("fresh", 1)
	fresh.CreatedAt = base.Add(time.Second)
	if err := q.Enqueue(fresh); err != nil {
		t.Fatal(err)
	}
	orphan := chainNext("orphan", "head", 1, base.Add(2*time.Second))
	if err := q.Enqueue(orphan); err != nil {
		t.Fatal(err)
	}

	got, ok := q.Dequeue()
	if !ok {
		t.Fatal("nothing claimable")
	}
	if got.ID != "fresh" {
		t.Fatalf("claimed %q first; a cancelled root must not confer a chain bonus on its orphan", got.ID)
	}
	// The orphan is not dropped — it is still scheduled, as a peer.
	second, ok := q.Dequeue()
	if !ok || second.ID != "orphan" {
		t.Fatalf("second claim = %v, %v; the orphan must still be scheduled", second, ok)
	}
}

// TestClaimReranksTheRemainingSiblings pins blocker 2. A claim moves a
// thought out of pending and into the live set, so the lineage it heads goes
// from "no live member" to "half-done" — a rank change for every pending
// sibling. Dequeue was the one ordering path that did not re-rank, so the
// siblings kept a stale fresh-peer bonus and an older fresh thought was
// claimed ahead of them until some unrelated path happened to re-sort.
func TestClaimReranksTheRemainingSiblings(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 3, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()

	// root is pending and oldest, so it is claimed first — and its claim is
	// what makes the chain live.
	root := newThought("root", 1)
	root.CreatedAt = base
	if err := q.Enqueue(root); err != nil {
		t.Fatal(err)
	}
	// A fresh peer older than both siblings: on a stale bonus it wins.
	fresh := newThought("fresh", 1)
	fresh.CreatedAt = base.Add(time.Second)
	if err := q.Enqueue(fresh); err != nil {
		t.Fatal(err)
	}
	b := chainNext("b", "root", 1, base.Add(2*time.Second))
	if err := q.Enqueue(b); err != nil {
		t.Fatal(err)
	}
	c := chainNext("c", "root", 1, base.Add(3*time.Second))
	if err := q.Enqueue(c); err != nil {
		t.Fatal(err)
	}

	if got, ok := q.Dequeue(); !ok || got.ID != "root" {
		t.Fatalf("root not claimed first: %v %v", got, ok)
	}
	// root is live now, so b and c are a half-done chain and outrank the
	// fresh peer — the claim itself had to re-rank them.
	got, ok := q.Dequeue()
	if !ok {
		t.Fatal("nothing claimable after the root")
	}
	if got.ID != "b" {
		t.Fatalf("claimed %q after the root; the claim must re-rank the remaining siblings (want b)", got.ID)
	}
	next, ok := q.Dequeue()
	if !ok || next.ID != "c" {
		t.Fatalf("third claim = %v, %v; want c", next, ok)
	}
}

// TestClaimKeepsSiblingOrderWithALiveRoot states the issue's scenario (b)
// directly: with the chain head already running its pending siblings already
// carry the bonus, so claiming one of them must leave the NEXT sibling — not
// an older fresh peer — at the front. It pins the order the claim path must
// not disturb — a real regression guard, because the claim path must never
// reorder work it did not have to touch. What it does NOT pin is blocker 2,
// the Dequeue-path re-rank itself: root is already live when b and c are
// enqueued, so the pending slice is in rank order before the claim arrives and
// the claim only removes an element. That path could lose its re-rank entirely
// and this test would still be green; TestClaimReranksTheRemainingSiblings
// above is the guard for it.
func TestClaimKeepsSiblingOrderWithALiveRoot(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 3, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()

	root := newThought("root", 1)
	root.CreatedAt = base
	if err := q.Enqueue(root); err != nil {
		t.Fatal(err)
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "root" {
		t.Fatalf("root not claimed: %v %v", got, ok)
	}
	// d arrives first and is older, so only the chain bonus puts b and c
	// ahead of it.
	d := newThought("d", 1)
	d.CreatedAt = base.Add(time.Second)
	if err := q.Enqueue(d); err != nil {
		t.Fatal(err)
	}
	b := chainNext("b", "root", 1, base.Add(2*time.Second))
	if err := q.Enqueue(b); err != nil {
		t.Fatal(err)
	}
	c := chainNext("c", "root", 1, base.Add(3*time.Second))
	if err := q.Enqueue(c); err != nil {
		t.Fatal(err)
	}

	if got, ok := q.Dequeue(); !ok || got.ID != "b" {
		t.Fatalf("first sibling not claimed: %v %v", got, ok)
	}
	if got, ok := q.Dequeue(); !ok || got.ID != "c" {
		t.Fatalf("claimed %v after b; the next sibling must stay ahead of the older fresh peer", got)
	}
}

// TestTerminalPathReranksTheSurvivingSiblings is the sibling of
// TestCancelledRootDoesNotConferAChainBonus: the same live-set question, but
// asked of the paths that END a chain rather than start one. root reaches a
// TERMINAL state, so its lineage has no live member any more and its pending
// siblings are fresh peers, not a half-done chain.
//
// No terminal path calls sortPending itself. Complete and Fail end in
// resumeVictimsOf, whose LAST statement is an unconditional q.sortPending()
// (option (a) of the PR #554 review, and no code change at all), and the paused
// branch of Cancel reaches it the same way — a cancelled root ends its chain
// exactly as a completed one does. That re-rank
// takes b and c from bonus 0 to bonus 1: root is TERMINAL, so its lineage has
// no live member any more and the survivors become fresh peers. All three are
// then bonus 1, so arrival decides — d (the older fresh peer) first, then b,
// then c.
//
// The siblings are Lineage-only and carry NO DependsOn: Fail fails a
// dependent, which would strand it instead of leaving it pending to be
// re-ranked.
func TestTerminalPathReranksTheSurvivingSiblings(t *testing.T) {
	cases := []struct {
		name   string
		finish func(q *Queue) error
	}{
		{"Complete", func(q *Queue) error { return q.Complete("root", "done") }},
		{"Fail", func(q *Queue) error { return q.Fail("root", "boom") }},
		{"Cancel", func(q *Queue) error {
			// Cancel refuses a running thought, so pause the root first; the
			// paused branch is the one that releases victims and re-ranks.
			if err := q.PauseWithCheckpoint("root", nil); err != nil {
				return err
			}
			return q.Cancel("root")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q, err := NewQueue(Config{MaxConcurrent: 3, SlotExhaustion: PolicyQueue}, NewMemoryStore())
			if err != nil {
				t.Fatal(err)
			}
			base := time.Now().UTC()

			root := newThought("root", 1)
			root.CreatedAt = base
			if err := q.Enqueue(root); err != nil {
				t.Fatal(err)
			}
			if got, ok := q.Dequeue(); !ok || got.ID != "root" {
				t.Fatalf("root not claimed: %v %v", got, ok)
			}

			// d arrives first and is OLDER, so only a stale chain bonus keeps
			// b and c — the survivors of a chain that is now dead — ahead of it.
			d := newThought("d", 1)
			d.CreatedAt = base.Add(time.Second)
			if err := q.Enqueue(d); err != nil {
				t.Fatal(err)
			}
			b := chainNext("b", "root", 1, base.Add(2*time.Second))
			if err := q.Enqueue(b); err != nil {
				t.Fatal(err)
			}
			c := chainNext("c", "root", 1, base.Add(3*time.Second))
			if err := q.Enqueue(c); err != nil {
				t.Fatal(err)
			}

			if err := tc.finish(q); err != nil {
				t.Fatal(err)
			}

			got, ok := q.Dequeue()
			if !ok || got.ID != "d" {
				t.Fatalf("first claim after root %s = %v, %v; a terminal root must not keep conferring a chain bonus (want d)", tc.name, got, ok)
			}
			second, ok := q.Dequeue()
			if !ok || second.ID != "b" {
				t.Fatalf("second claim = %v, %v; want b", second, ok)
			}
			third, ok := q.Dequeue()
			if !ok || third.ID != "c" {
				t.Fatalf("third claim = %v, %v; want c", third, ok)
			}
		})
	}
}
