package navi

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/thought"
)

// conversationThought builds a pending foreground conversation (ADR 0050
// decision 9).
func conversationThought(id string) *thought.Thought {
	now := time.Now().UTC()
	return &thought.Thought{
		ID:        id,
		Prompt:    "chat " + id,
		Priority:  4,
		Status:    thought.ThoughtPending,
		Metadata:  map[string]string{thought.MetadataRole: thought.RoleConversation},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// TestRunnerTurnEndConversationRestsAwaiting: the navi runtime's turn-end
// path takes the conversation decision (NAVI-664). A conversation whose
// runner returns nil rests in awaiting_input — not complete — with its slot
// released, while a one-shot thought still completes.
func TestRunnerTurnEndConversationRestsAwaiting(t *testing.T) {
	r := newRecordingRunner()
	r.release()
	n := New("conversation-turnend-awaiting", WithRunner(r), WithWorkers(2))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(conversationThought("conv")); err != nil {
		t.Fatal(err)
	}
	stage(t, n, "one-shot")

	conv := waitStatus(t, n, "conv", string(thought.ThoughtAwaitingInput))
	if conv.Status == thought.ThoughtComplete {
		t.Fatalf("conversation completed after its first turn, want awaiting_input")
	}
	if conv.SlotID != "" || conv.WorkerID != "" {
		t.Fatalf("awaiting conversation still holds slot/worker: %+v", conv)
	}

	one := waitStatus(t, n, "one-shot", string(thought.ThoughtComplete))
	if one.Status != thought.ThoughtComplete {
		t.Fatalf("one-shot status = %q, want complete", one.Status)
	}
}

// turnGateRunner blocks each turn on its own gate, recording the Context
// each turn saw so a test can observe the auto-continue turn.
type turnGateRunner struct {
	mu       sync.Mutex
	turns    int
	contexts []string
	gates    []chan struct{}
}

func newTurnGateRunner(gates int) *turnGateRunner {
	r := &turnGateRunner{}
	for i := 0; i < gates; i++ {
		r.gates = append(r.gates, make(chan struct{}))
	}
	return r
}

func (r *turnGateRunner) release(turn int) {
	close(r.gates[turn])
}

func (r *turnGateRunner) runCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.turns
}

func (r *turnGateRunner) contextAt(turn int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.contexts[turn]
}

func (r *turnGateRunner) Run(ctx context.Context, t *thought.Thought) error {
	r.mu.Lock()
	idx := r.turns
	r.turns++
	r.contexts = append(r.contexts, t.Context)
	r.mu.Unlock()

	select {
	case <-r.gates[idx]:
	case <-ctx.Done():
		return ctx.Err()
	}
	t.Result = fmt.Sprintf("answer %d", idx+1)
	return nil
}

func waitForTurns(t *testing.T, r *turnGateRunner, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if r.runCount() >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d runner turns (got %d)", want, r.runCount())
}

// TestRunnerTurnEndConversationAutoContinues: input routed while the
// conversation is running marks unconsumed input, so the turn-end decision
// returns it to pending and the worker claims it for a second turn (which
// sees the message in Context); the turn with no new input then rests in
// awaiting_input.
func TestRunnerTurnEndConversationAutoContinues(t *testing.T) {
	r := newTurnGateRunner(2)
	n := New("conversation-turnend-auto", WithRunner(r), WithWorkers(1))

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(conversationThought("conv")); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, n, "conv", string(thought.ThoughtRunning))
	waitForTurns(t, r, 1)

	path, err := n.Thoughts.RouteMessageWithPath("conv", "follow up")
	if err != nil {
		t.Fatalf("RouteMessage mid-turn: %v", err)
	}
	if path != thought.PathContextAppend {
		t.Fatalf("mid-turn route path = %q, want %q", path, thought.PathContextAppend)
	}

	r.release(0)
	waitForTurns(t, r, 2)
	if got := r.contextAt(1); !strings.Contains(got, "follow up") {
		t.Fatalf("auto-continued turn context = %q, want the mid-turn message", got)
	}

	r.release(1)
	conv := waitStatus(t, n, "conv", string(thought.ThoughtAwaitingInput))
	if conv.Result != "answer 2" {
		t.Fatalf("awaiting conversation result = %q, want answer 2", conv.Result)
	}
}
