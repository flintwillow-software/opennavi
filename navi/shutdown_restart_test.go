package navi

import (
	"context"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/thought"
)

// ── NAVI-727: a graceful restart must not park the claimable queue ─────────
//
// On shutdown a worker used to drain every claimable pending thought and park
// each one (runOne's ctx-cancel branch), and the shutdown park was recorded as
// ParkDeliberate — so a restart left the whole queue paused forever and the
// running thought's checkpoint never resumed. These tests pin both halves: a
// cancelled worker stops claiming, and the thought it was running is parked as
// ParkInterrupted so the next process resumes it.

// blockUntilCancelled is a Runner that holds its thought until the run's ctx
// is cancelled (the shutdown case), then returns the cancel error — the shape
// that puts runOne on its ctx-cancel branch.
type blockUntilCancelled struct {
	started chan string
}

func (r *blockUntilCancelled) Run(ctx context.Context, t *thought.Thought) error {
	select {
	case r.started <- t.ID:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

// okRunner completes any thought immediately.
type okRunner struct{}

func (okRunner) Run(context.Context, *thought.Thought) error { return nil }

// TestShutdownDoesNotDrainClaimableQueue: with a thought running and more
// claimable pending behind it, cancelling the run parks ONLY the in-flight
// thought — and parks it as interrupted so a restart resumes it; the queued
// pending thoughts are never touched.
func TestShutdownDoesNotDrainClaimableQueue(t *testing.T) {
	store := thought.NewMemoryStore()
	r := &blockUntilCancelled{started: make(chan string, 1)}
	n := New("shutdown-no-drain", WithRunner(r), WithWorkers(1),
		WithPlanCloseCheck(false), WithThoughtStore(store))

	for _, id := range []string{"t1", "t2", "t3"} {
		if err := n.Thoughts.Enqueue(&thought.Thought{ID: id, Prompt: "work " + id, Priority: 1}); err != nil {
			t.Fatal(err)
		}
	}

	cancel, done := startServing(t, n)
	select {
	case id := <-r.started:
		if id != "t1" {
			t.Fatalf("first claim = %s, want t1", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the worker never claimed t1")
	}

	cancel()
	waitDone(t, done)

	got, err := n.Thoughts.GetThought("t1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != thought.ThoughtPaused {
		t.Fatalf("running thought after shutdown: status = %s, want paused", got.Status)
	}
	if got.ParkReason != thought.ParkInterrupted {
		t.Fatalf("running thought park_reason = %q, want %q (a shutdown park is interrupted, not deliberate)",
			got.ParkReason, thought.ParkInterrupted)
	}

	for _, id := range []string{"t2", "t3"} {
		x, err := n.Thoughts.GetThought(id)
		if err != nil {
			t.Fatal(err)
		}
		if x.Status != thought.ThoughtPending {
			t.Fatalf("%s after shutdown: status = %s, want pending (a cancelled worker must not claim and park it)", id, x.Status)
		}
	}
}

// TestRestartResumesInterruptedThought: the next navi over the same store
// resumes the thought the previous process interrupted, and the queued
// pending thoughts still run.
func TestRestartResumesInterruptedThought(t *testing.T) {
	store := thought.NewMemoryStore()
	r1 := &blockUntilCancelled{started: make(chan string, 1)}
	n1 := New("restart-1", WithRunner(r1), WithWorkers(1),
		WithPlanCloseCheck(false), WithThoughtStore(store))
	for _, id := range []string{"t1", "t2"} {
		if err := n1.Thoughts.Enqueue(&thought.Thought{ID: id, Prompt: "work " + id, Priority: 1}); err != nil {
			t.Fatal(err)
		}
	}
	cancel1, done1 := startServing(t, n1)
	select {
	case <-r1.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the first navi never claimed t1")
	}
	cancel1()
	waitDone(t, done1)

	// A fresh navi over the same store is the restart.
	n2 := New("restart-2", WithRunner(okRunner{}), WithWorkers(1),
		WithPlanCloseCheck(false), WithThoughtStore(store))
	cancel2, done2 := startServing(t, n2)
	defer stopServing(t, cancel2, done2)

	// The interrupted thought is resumed and completes; the pending one is
	// claimable and completes too.
	waitStatusWithin(t, n2, "t1", "complete", 10*time.Second)
	waitStatusWithin(t, n2, "t2", "complete", 10*time.Second)
}

// waitDone waits for a navi's Run to return after cancel.
func waitDone(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil on cancellation", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
}
