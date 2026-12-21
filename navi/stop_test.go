package navi

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/thought"
)

// This file is the NAVI-667 gate for the active-cancel / stop gesture end to
// end (ADR 0050 decision 10; operator ruling 2026-12-16): stopping a running
// conversation aborts its inference, parks it paused (not complete/cancelled/
// failed/awaiting), persists the partial output to the thought's transcript,
// and leaves the thread resumable.

// stoppableProvider streams partial content and then blocks until the run's
// context is cancelled; every later call completes normally with a resumed
// answer. The split lets a test stop mid-stream, then Resume and see the
// second turn finish.
type stoppableProvider struct {
	llm.Provider
	mu    sync.Mutex
	calls int
}

func newStoppableProvider() *stoppableProvider {
	return &stoppableProvider{Provider: llm.NewMockProvider()}
}

func (p *stoppableProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *stoppableProvider) Stream(ctx context.Context, _ []llm.Message, _ []llm.Tool, _ llm.Config) (<-chan llm.StreamEvent, error) {
	p.mu.Lock()
	call := p.calls
	p.calls++
	p.mu.Unlock()

	out := make(chan llm.StreamEvent)
	go func() {
		defer close(out)
		if call == 0 {
			out <- llm.StreamEvent{Type: llm.StreamEventContentDelta, Content: "partial answer"}
			// Block until the stop aborts the run's context; the channel then
			// closes without a terminal event, so the agent loop appends the
			// partial assistant message to its state.
			<-ctx.Done()
			return
		}
		out <- llm.StreamEvent{Type: llm.StreamEventContentDelta, Content: "resumed answer"}
		out <- llm.StreamEvent{Type: llm.StreamEventStop}
	}()
	return out, nil
}

// waitForAgentDelta waits until the observation stream carries a content delta
// with the wanted text for thoughtID, proving the agent has generated it.
func waitForAgentDelta(t *testing.T, sub portal.Subscription, thoughtID, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		evs, _, _ := sub.ReadAfter(0)
		for _, ev := range evs {
			if ev.Category == portal.CategoryAgent && ev.Kind == "content_delta" &&
				ev.ThoughtID == thoughtID && ev.Detail == want {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("observation never saw content_delta %q for %s", want, thoughtID)
}

// TestStopRunningConversationPausesAndPersistsPartialOutput is the active
// cancel gate: the stop action is dispatched through the object surface (the
// same write path a portal, TUI, or gateway client uses), the agent's abort is
// exercised, the thought lands paused (never complete/cancelled/failed/
// awaiting), the partial generated output is in the transcript, and the
// checkpoint is snapshotted.
func TestStopRunningConversationPausesAndPersistsPartialOutput(t *testing.T) {
	p := newStoppableProvider()
	n := withDatastore(t, New("stop-conversation", WithProvider(p), WithWorkers(1)))
	sub := n.observation.Subscribe(256)
	defer sub.Close()

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(conversationThought("conv")); err != nil {
		t.Fatal(err)
	}
	waitForAgentDelta(t, sub, "conv", "partial answer")

	// The stop action is declared on the thought type.
	types, err := n.objects.Types()
	if err != nil {
		t.Fatal(err)
	}
	foundStop := false
	for _, ty := range types {
		if ty.Name == TypeThought {
			if _, ok := ty.Action("stop"); ok {
				foundStop = true
			}
		}
	}
	if !foundStop {
		t.Fatal("the thought type does not declare the stop action")
	}

	if err := n.objects.Act(TypeThought, "conv", "stop", nil); err != nil {
		t.Fatalf("stop act: %v", err)
	}
	got := waitStatus(t, n, "conv", string(thought.ThoughtPaused))
	for _, bad := range []thought.ThoughtStatus{
		thought.ThoughtComplete, thought.ThoughtCancelled, thought.ThoughtFailed,
		thought.ThoughtAwaitingInput, thought.ThoughtRunning,
	} {
		if got.Status == bad {
			t.Fatalf("stopped conversation landed %q, want paused", got.Status)
		}
	}
	if got.Status != thought.ThoughtPaused {
		t.Fatalf("status after stop = %q, want paused", got.Status)
	}
	if got.SlotID != "" || got.WorkerID != "" {
		t.Fatalf("paused thought still holds slot/worker: %+v", got)
	}
	if got.ParkReason != thought.ParkDeliberate {
		t.Fatalf("park reason after stop = %q, want deliberate", got.ParkReason)
	}
	if len(got.Checkpoint) == 0 {
		t.Fatal("stop did not snapshot the agent checkpoint")
	}
	if p.callCount() != 1 {
		t.Fatalf("provider calls after stop = %d, want 1 (no auto-retry)", p.callCount())
	}

	// The partial output is in the thought's transcript — the conversation
	// log the runner persists through SubmitTranscript.
	flushTranscripts(t, n)
	entries, err := n.Datastores.Handle().Thoughts().LoadTranscript("conv")
	if err != nil {
		t.Fatalf("load transcript: %v", err)
	}
	foundPartial := false
	for _, e := range entries {
		if strings.Contains(e.Message, "partial answer") {
			foundPartial = true
		}
	}
	if !foundPartial {
		t.Fatalf("partial generated output missing from the transcript: %+v", entries)
	}

	// Stopping a thought that is no longer running is refused, not a silent
	// no-op.
	if err := n.objects.Act(TypeThought, "conv", "stop", nil); err == nil {
		t.Fatal("stop on a paused thought succeeded; want a clear refusal")
	}
	if got, _ := n.Thoughts.GetThought("conv"); got.Status != thought.ThoughtPaused {
		t.Fatalf("refused stop changed status: %q", got.Status)
	}

	// Resume: paused -> pending -> the conversation runs again and, with no
	// new input, rests in awaiting_input carrying the new answer.
	if err := n.Thoughts.Resume("conv"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	resumed := waitStatus(t, n, "conv", string(thought.ThoughtAwaitingInput))
	if p.callCount() != 2 {
		t.Fatalf("provider calls after resume = %d, want 2", p.callCount())
	}
	if resumed.Result != "resumed answer" {
		t.Fatalf("result after resumed turn = %q, want resumed answer", resumed.Result)
	}
	flushTranscripts(t, n)
	entries, err = n.Datastores.Handle().Thoughts().LoadTranscript("conv")
	if err != nil {
		t.Fatalf("load transcript after resume: %v", err)
	}
	foundResumed := false
	for _, e := range entries {
		if strings.Contains(e.Message, "resumed answer") {
			foundResumed = true
		}
	}
	if !foundResumed {
		t.Fatalf("resumed answer missing from the transcript: %+v", entries)
	}
}

// TestStopRefusedForNonRunningThought: the object action refuses a pending,
// awaiting, complete, or unknown thought with a clear error rather than a
// silent no-op.
func TestStopRefusedForNonRunningThought(t *testing.T) {
	n, s := objectNavi(t)
	now := time.Now().UTC()
	// An awaiting conversation is not stopped — it is closed or woken.
	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "conv", Prompt: "c", Priority: 4, CreatedAt: now, UpdatedAt: now,
		Metadata: map[string]string{thought.MetadataRole: thought.RoleConversation},
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.Thoughts.Dequeue(); !ok {
		t.Fatal("no claim")
	}
	if err := n.Thoughts.EndTurn("conv", "answer"); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(TypeThought, "conv", "stop", nil); err == nil {
		t.Fatal("stop on an awaiting conversation succeeded; want refusal")
	}

	if err := n.Thoughts.Enqueue(&thought.Thought{
		ID: "pending", Prompt: "p", Priority: 4, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(TypeThought, "pending", "stop", nil); err == nil {
		t.Fatal("stop on a pending thought succeeded; want refusal")
	}
	if err := s.Act(TypeThought, "ghost", "stop", nil); err == nil {
		t.Fatal("stop on an unknown thought succeeded; want refusal")
	}
}

// TestStopAndEndPortalActionCapabilities pins the portal-action → capability
// mapping the compiled policy authorizes: the active-cancel gesture maps to
// act:thought.stop and the explicit end to act:thought.end.
func TestStopAndEndPortalActionCapabilities(t *testing.T) {
	cases := map[portal.Action]Capability{
		portal.ActionStop: Act("thought", "stop"),
		portal.ActionEnd:  Act("thought", "end"),
	}
	for action, want := range cases {
		got, ok := capabilityForAction(action)
		if !ok {
			t.Errorf("capabilityForAction(%q) has no mapping", action)
			continue
		}
		if got != want {
			t.Errorf("capabilityForAction(%q) = %s, want %s", action, got, want)
		}
	}
}
