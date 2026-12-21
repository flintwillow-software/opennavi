package thought

import (
	"errors"
	"strings"
	"testing"
)

// This file is the NAVI-667 gate for the active-cancel / stop gesture on the
// queue (ADR 0050 decision 10; operator ruling 2026-12-16): Stop interrupts a
// running thought through the runtime's turn stopper, refuses a thought that
// is not running with a clear lifecycle error, and never changes status
// itself — the runner's park is what moves the thought to paused.

func stopQueue(t *testing.T) *Queue {
	t.Helper()
	q, err := NewQueue(Config{
		MaxConcurrent:  2,
		SlotExhaustion: PolicyQueue,
		FlushInterval:  -1, // legacy sync so persistence is observable
	}, NewMemoryStore())
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// TestStopRunningThoughtInvokesTurnStopper: Stop validates running, hands the
// id to the registered stopper outside the queue lock, and leaves the status
// transition to the runner's park.
func TestStopRunningThoughtInvokesTurnStopper(t *testing.T) {
	q := stopQueue(t)
	if err := q.Enqueue(newThought("t1", 4)); err != nil {
		t.Fatal(err)
	}
	var stopped []string
	q.SetTurnStopper(func(id string) error {
		stopped = append(stopped, id)
		return nil
	})

	// A pending thought is not running: refused, and the stopper is untouched.
	err := q.Stop("t1")
	if !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Stop(pending) = %v, want ErrInvalidTransition", err)
	}
	if !strings.Contains(err.Error(), "pending") {
		t.Errorf("refusal should name the state: %v", err)
	}
	if len(stopped) != 0 {
		t.Fatalf("stopper called for a non-running thought: %v", stopped)
	}

	claimOne(t, q)
	if got, _ := q.GetThought("t1"); got.Status != ThoughtRunning {
		t.Fatalf("status after claim = %q, want running", got.Status)
	}
	if err := q.Stop("t1"); err != nil {
		t.Fatalf("Stop(running): %v", err)
	}
	if len(stopped) != 1 || stopped[0] != "t1" {
		t.Fatalf("stopper saw %v, want [t1]", stopped)
	}

	// An unknown id is not found, not a silent success.
	if err := q.Stop("ghost"); !errors.Is(err, ErrThoughtNotFound) {
		t.Fatalf("Stop(unknown) = %v, want ErrThoughtNotFound", err)
	}

	// A terminal thought is refused too, naming complete.
	if err := q.Complete("t1", "done"); err != nil {
		t.Fatal(err)
	}
	err = q.Stop("t1")
	if !errors.Is(err, ErrInvalidTransition) || !strings.Contains(err.Error(), "complete") {
		t.Fatalf("Stop(complete) = %v, want ErrInvalidTransition naming complete", err)
	}
	if len(stopped) != 1 {
		t.Fatalf("stopper called after completion: %v", stopped)
	}
}

// TestStopRefusesAwaitingConversation: an awaiting conversation is dormant,
// not running; the stop gesture is not its path (Respond or CloseAwaiting are).
func TestStopRefusesAwaitingConversation(t *testing.T) {
	q := stopQueue(t)
	if err := q.Enqueue(conversationThought("conv", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	awaitInput(t, q, "conv")

	stopped := false
	q.SetTurnStopper(func(string) error { stopped = true; return nil })
	err := q.Stop("conv")
	if !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("Stop(awaiting_input) = %v, want ErrInvalidTransition", err)
	}
	if !strings.Contains(err.Error(), "awaiting_input") {
		t.Errorf("refusal should name awaiting_input: %v", err)
	}
	if stopped {
		t.Fatal("stopper called for an awaiting conversation")
	}
	if got, _ := q.GetThought("conv"); got.Status != ThoughtAwaitingInput {
		t.Fatalf("status changed by refused stop: %q", got.Status)
	}
}

// TestStopWithoutTurnStopperIsRefused: a queue with no runtime bridge wired
// refuses loudly rather than silently doing nothing.
func TestStopWithoutTurnStopperIsRefused(t *testing.T) {
	q := stopQueue(t)
	if err := q.Enqueue(newThought("t1", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	if err := q.Stop("t1"); !errors.Is(err, ErrTurnStopUnavailable) {
		t.Fatalf("Stop without a stopper = %v, want ErrTurnStopUnavailable", err)
	}
	if got, _ := q.GetThought("t1"); got.Status != ThoughtRunning {
		t.Fatalf("status after refused stop = %q, want running", got.Status)
	}
}

// TestStopPropagatesStopperError: a stopper failure (the run finished between
// the running check and the abort) surfaces to the caller.
func TestStopPropagatesStopperError(t *testing.T) {
	q := stopQueue(t)
	if err := q.Enqueue(newThought("t1", 4)); err != nil {
		t.Fatal(err)
	}
	claimOne(t, q)
	boom := errors.New("no in-flight agent")
	q.SetTurnStopper(func(string) error { return boom })
	if err := q.Stop("t1"); !errors.Is(err, boom) {
		t.Fatalf("Stop with failing stopper = %v, want wrapped stopper error", err)
	}
}
