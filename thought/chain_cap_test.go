package thought

import (
	"errors"
	"strings"
	"testing"
)

// chainMember builds a thought in the lineage rooted at root (its
// Lineage[0] is root), which is how a pivot's continuation and a plan's
// later stages end up in one chain (NAVI-730).
func chainMember(id, root string) *Thought {
	return &Thought{
		ID:       id,
		Prompt:   "stage " + id,
		Status:   ThoughtPending,
		Priority: 4,
		Lineage:  []string{root},
	}
}

// TestEnqueueChainCapRefusesBeyondTheLimit pins NAVI-730: a lineage at the
// configured stage cap cannot grow — the enqueue is refused with ErrChainCapped
// and an EventChainCapped is emitted naming the lineage root and the count.
func TestEnqueueChainCapRefusesBeyondTheLimit(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue, MaxChainStages: 3}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	var capped []Event
	q.OnEvent(func(e Event) {
		if e.Kind == EventChainCapped {
			capped = append(capped, e)
		}
	})

	// The root heads its own lineage; then two more stages fit under a cap of 3.
	root := &Thought{ID: "root", Prompt: "root", Status: ThoughtPending, Priority: 4}
	if err := q.Enqueue(root); err != nil {
		t.Fatalf("root enqueue: %v", err)
	}
	if err := q.Enqueue(chainMember("s1", "root")); err != nil {
		t.Fatalf("s1 enqueue: %v", err)
	}
	if err := q.Enqueue(chainMember("s2", "root")); err != nil {
		t.Fatalf("s2 enqueue: %v", err)
	}

	// The fourth stage is past the cap of 3.
	err = q.Enqueue(chainMember("s3", "root"))
	if !errors.Is(err, ErrChainCapped) {
		t.Fatalf("4th stage err = %v, want ErrChainCapped", err)
	}
	if len(capped) != 1 {
		t.Fatalf("EventChainCapped emitted %d times, want 1", len(capped))
	}
	if capped[0].ThoughtID != "s3" {
		t.Errorf("capped event ThoughtID = %q, want s3", capped[0].ThoughtID)
	}
	if !strings.Contains(capped[0].Detail, "root=root") || !strings.Contains(capped[0].Detail, "cap=3") {
		t.Errorf("capped detail = %q, want root=root and cap=3", capped[0].Detail)
	}

	// A different lineage is untouched by the first lineage's cap.
	other := &Thought{ID: "other-root", Prompt: "other", Status: ThoughtPending, Priority: 4}
	if err := q.Enqueue(other); err != nil {
		t.Fatalf("a fresh lineage must not be capped: %v", err)
	}
}

// TestChainCapCountsTerminalStages pins the count's definition: a completed
// stage still counts, because the cap bounds how much work one lineage may
// represent, not the depth of a single dependency edge (NAVI-730).
func TestChainCapCountsTerminalStages(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue, MaxChainStages: 2}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	root := &Thought{ID: "root", Prompt: "root", Status: ThoughtPending, Priority: 4}
	if err := q.Enqueue(root); err != nil {
		t.Fatal(err)
	}
	// Complete the root: it moves to terminal and still belongs to the lineage.
	got, ok := q.Dequeue()
	if !ok || got.ID != "root" {
		t.Fatalf("Dequeue did not claim the root")
	}
	if err := q.Complete("root", "done"); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	// One member fits under the cap of 2; the next is refused — the terminal
	// root counts.
	if err := q.Enqueue(chainMember("s1", "root")); err != nil {
		t.Fatalf("first stage after a completed root must fit: %v", err)
	}
	if err := q.Enqueue(chainMember("s2", "root")); !errors.Is(err, ErrChainCapped) {
		t.Fatalf("second stage after a completed root: err = %v, want ErrChainCapped", err)
	}
}

// TestChainCapZeroMeansUnlimited pins the default: with MaxChainStages unset
// (0) the SDK enforces no cap, so a composition or deployment opts in.
func TestChainCapZeroMeansUnlimited(t *testing.T) {
	q, err := NewQueue(Config{MaxConcurrent: 2, SlotExhaustion: PolicyQueue}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(&Thought{ID: "root", Prompt: "root", Status: ThoughtPending, Priority: 4}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if err := q.Enqueue(chainMember("s"+string(rune('a'+i)), "root")); err != nil {
			t.Fatalf("stage %d refused with no cap configured: %v", i, err)
		}
	}
}
