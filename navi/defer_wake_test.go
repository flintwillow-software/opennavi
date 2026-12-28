package navi

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/thought"
)

// countingRunner records that a thought actually ran.
type countingRunner struct {
	ran atomic.Int32
}

func (r *countingRunner) Run(_ context.Context, _ *thought.Thought) error {
	r.ran.Add(1)
	return nil
}

// TestDeferredThoughtWakesWorkers is the NAVI-755 end-to-end acceptance: a
// thought with a DeferUntil in the near future is claimed and completed by the
// worker pool once its defer passes, with NO other queue activity. Before the
// fix the pool blocked on n.dispatch.wake forever after the initial drain, so
// the thought stranded pending until an unrelated enqueue signalled the pool.
func TestDeferredThoughtWakesWorkers(t *testing.T) {
	r := &countingRunner{}
	n := New("defer-wake", WithRunner(r), WithWorkers(2))
	// The navi's queue has ReconcileInterval -1 (off) by default, so no
	// external tick is what wakes the pool — only the defer timer is.
	cancel, done := startServing(t, n)

	th := &thought.Thought{
		ID:         "deferred",
		Prompt:     "self-scheduled verification",
		Priority:   4,
		DeferUntil: time.Now().UTC().Add(80 * time.Millisecond),
	}
	if err := n.Thoughts.Enqueue(th); err != nil {
		t.Fatal(err)
	}
	// Immediately after enqueue the thought is still deferred — not claimed.
	if got, err := n.Thoughts.GetThought("deferred"); err != nil {
		t.Fatal(err)
	} else if got.Status != thought.ThoughtPending {
		t.Fatalf("deferred thought status = %s, want pending", got.Status)
	}

	// The timer, not any queue activity, must wake the pool and run the
	// thought. waitStatus polls the public GetThought; nothing else touches
	// the queue.
	waitStatusWithin(t, n, "deferred", string(thought.ThoughtComplete), 3*time.Second)
	if r.ran.Load() != 1 {
		t.Fatalf("runner ran %d times, want 1", r.ran.Load())
	}
	stopServing(t, cancel, done)
}
