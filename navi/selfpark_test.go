package navi

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/thought"
)

// ── the budget-pivot mis-park (NAVI-723, ADR 0052 decisions 3 and 4) ─────
//
// The context-budget notice fires, the model writes its handoff and queues a
// dependent successor — then calls thoughts_update status: pause on itself
// instead of finishing with complete. A deliberate park never auto-resumes and
// a child of a paused thought is blocked forever (NAVI-709), so the chain
// stops dead. These tests pin the two halves of NAVI-723: the guidance says
// pause is the interruption path only, and the runtime surfaces a deliberate
// park that leaves dependents blocked rather than letting it be found in the
// database.
//
// (The structural fix — releasing or never blocking the successor — is
// NAVI-709.)

// syncBuffer is a goroutine-safe log sink: the worker goroutines log while
// the test reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestBudgetPivotMisParkIsSurfaced is the acceptance for the runtime half: a
// running thought creates a dependent child and then parks itself
// deliberately (thoughts_update status pause). The park leaves the child
// blocked forever, and the runtime warns, naming the stranded dependent — the
// deadlock is visible in the journal instead of silent.
func TestBudgetPivotMisParkIsSurfaced(t *testing.T) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mock := llm.NewMockProvider(
		// The pivot's write path, then the mis-park: the successor is created
		// as a dependent child (implicit creator edge on the parent too), and
		// instead of finishing with complete the thought pauses itself.
		toolCallStream("thoughts_create", `{"prompt":"successor: finish the task"}`),
		toolCallStream("thoughts_update", `{"id":"t1","status":"pause","reason":"context budget reached; successor queued"}`),
		streamEvents("parked"),
		streamEvents("successor done"),
	)
	n := New("selfpark-navi", WithProvider(mock), WithWorkers(1), WithPlanCloseCheck(false), WithLogger(logger))
	addThoughtsTools(t, n)

	if err := n.Thoughts.Enqueue(&thought.Thought{ID: "t1", Prompt: "parent task", Priority: 0}); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	// The thought parked itself, and the child it created is blocked behind
	// the paused parent: wait until both are visible.
	waitStatusWithin(t, n, "t1", "paused", 10e9)

	var child *thought.Thought
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && child == nil {
		for _, x := range n.Thoughts.GetThoughts() {
			if strings.HasPrefix(x.Prompt, "successor:") {
				child = x
				break
			}
		}
		if child == nil {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if child == nil {
		t.Fatal("the mis-park thought created no successor")
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logs.String(), "thought parked with blocked dependents") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	text := logs.String()
	if !strings.Contains(text, "thought parked with blocked dependents") {
		t.Fatalf("a deliberate park with blocked dependents was not surfaced; logs:\n%s", text)
	}
	// Assert on the warning record itself: it must name the blocked child and
	// the deliberate park reason (the debug line also carries park_reason,
	// so match the blocked= field and the warning message together).
	warnLine := ""
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "thought parked with blocked dependents") {
			warnLine = line
			break
		}
	}
	if warnLine == "" {
		t.Fatalf("no warning line found; logs:\n%s", text)
	}
	if !strings.Contains(warnLine, "blocked="+child.ID) {
		t.Errorf("warning does not name the blocked dependent %s in blocked=; line:\n%s", child.ID, warnLine)
	}
	if !strings.Contains(warnLine, "park_reason=deliberate") {
		t.Errorf("warning does not identify the park as deliberate; line:\n%s", warnLine)
	}
	// Nothing released the child: it is still pending, blocked on the paused
	// parent (NAVI-709 is the structural fix for that).
	if child.Status != thought.ThoughtPending {
		t.Errorf("child status = %s, want pending (blocked on the paused parent)", child.Status)
	}
}

// TestSelfShelvedThoughtLogsNoError pins NAVI-712: a thought that shelves
// itself mid-run (thoughts_update status: pause, reason … — the triage skill's
// "not actionable" idiom) ends its turn in a non-running state, so EndTurn
// has nothing to complete. That is a normal path and must not log ERROR: the
// thought's own state change is the record of what happened. A genuine
// persistence failure still logs ERROR.
func TestSelfShelvedThoughtLogsNoError(t *testing.T) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	mock := llm.NewMockProvider(
		toolCallStream("thoughts_update", `{"id":"t1","status":"pause","reason":"not actionable: an echo"}`),
		streamEvents("shelved"),
	)
	n := New("shelfpause-navi", WithProvider(mock), WithWorkers(1), WithPlanCloseCheck(false), WithLogger(logger))
	addThoughtsTools(t, n)

	if err := n.Thoughts.Enqueue(&thought.Thought{ID: "t1", Prompt: "an echo", Priority: 0}); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)
	waitStatusWithin(t, n, "t1", "paused", 10e9)
	time.Sleep(50 * time.Millisecond)

	if text := logs.String(); strings.Contains(text, "record thought turn end") {
		t.Errorf("a self-shelved thought logged ERROR at turn end (NAVI-712):\n%s", text)
	}
}
