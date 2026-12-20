package navi

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/datastore"
	"github.com/flintwillow-software/opennavi/datastore/inmem"
	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/skill"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool/thoughts"
)

// ── the mid-run pivot (NAVI-678, ADR 0052 decisions 3 and 4) ─────────────
//
// The tools and the mutation seam already exist; what these tests pin is that
// a RUNNING thought can use them as the pivot path — write the stm_write
// handoff, create the successor as a dependent child, rewire an existing
// downstream stage with thoughts_update (depends_on full replacement / prompt),
// delete what is no longer needed, and finish with complete so the successor
// is released — and that nothing in the runtime pivots a thought by itself
// (the trigger is the model's explicit decision, not a threshold).

// addThoughtsTools registers the thought-management tools on the navi, so the
// scripted model's calls reach the real queue surface.
func addThoughtsTools(t *testing.T, n *Navi) {
	t.Helper()
	tools, err := thoughts.Tools(n.Thoughts)
	if err != nil {
		t.Fatalf("thoughts.Tools: %v", err)
	}
	for _, tl := range tools {
		if err := n.Tools.Add(tl); err != nil {
			t.Fatalf("Tools.Add(%s): %v", tl.Def.Name, err)
		}
	}
}

// requestText flattens every message of every provider request the mock saw
// into one searchable string: tool results live on the tool-role messages the
// transcript already replays, so the pivot's own tool output is observable.
func requestText(mock *llm.MockProvider) string {
	var b strings.Builder
	for _, req := range mock.Requests() {
		for _, m := range req {
			b.WriteString(m.Content)
			b.WriteString("\n")
			for _, tr := range m.ToolResults {
				b.WriteString(tr.Content)
				b.WriteString("\n")
			}
		}
	}
	return b.String()
}

// waitMemoryContains polls the backend's short-term memory until a record
// whose content contains want is persisted, or the budget expires, returning
// the last snapshot it saw. Memory writes stage on the datastore's ordered
// writer, so a read taken the instant a thought completes can miss a record
// the writer has not drained yet (NAVI-678).
func waitMemoryContains(t *testing.T, backend datastore.Backend, want string, budget time.Duration) ([]datastore.MemoryRecord, bool) {
	t.Helper()
	deadline := time.Now().Add(budget)
	var last []datastore.MemoryRecord
	for {
		records, err := backend.Memory().Recall(datastore.RecallQuery{})
		if err != nil {
			t.Fatalf("recall short-term memory: %v", err)
		}
		last = records
		for _, r := range records {
			if strings.Contains(r.Content, want) {
				return records, true
			}
		}
		if !time.Now().Before(deadline) {
			return last, false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRunningThoughtPivotsThroughTheToolSurface is the pivot's end-to-end
// gate: one thought discovers new information mid-run and pivots through the
// real registry and queue.
//
// The sequence the scripted model takes is the path the notices name:
//  1. stm_write — the handoff the successor reads
//  2. thoughts_create with depends_on — the successor, blocked behind the parent
//  3. thoughts_update — rewire the existing downstream t2 (drop the stale t3
//     edge, rewrite its prompt) with a full depends_on replacement
//  4. thoughts_delete — remove t3, no longer needed (and no longer depended on)
//  5. finish with complete
//
// Then the successor runs because the parent completed, with the handoff in
// the context it was assembled with.
func TestRunningThoughtPivotsThroughTheToolSurface(t *testing.T) {
	backend := inmem.New()
	const handoff = "handoff: the real work is in the parser"
	mock := llm.NewMockProvider(
		toolCallStream("stm_write", `{"content":"`+handoff+`","scope":"session"}`),
		toolCallStream("thoughts_create", `{"prompt":"successor: finish the parser","depends_on":["t1"],"skills":["deploy_runbook"]}`),
		toolCallStream("thoughts_update", `{"id":"t2","prompt":"rewritten: verify the parser end to end","depends_on":["t1"]}`),
		toolCallStream("thoughts_delete", `{"id":"t3"}`),
		streamEvents("pivoted"),
		streamEvents("successor done"),
		streamEvents("verification done"),
	)
	n := New("pivot-navi", WithProvider(mock), WithWorkers(1), WithPlanCloseCheck(false), WithShortTermMemory())
	if err := n.Datastores.Add(memoryCandidate(backend)); err != nil {
		t.Fatal(err)
	}
	if err := n.Skills.Add(skill.Skill{Name: "deploy_runbook", Content: "deploy runbook body"}); err != nil {
		t.Fatal(err)
	}
	addThoughtsTools(t, n)

	// Queue the whole graph before anything serves. t1 answers as fast as
	// the mock allows and its pivot deletes t3; if t2 — which depends on t3 —
	// is still being enqueued on the test goroutine when that delete lands,
	// its edge is rejected as an unknown dependency (NAVI-678 flake).
	now := time.Now().UTC()
	enqueue := func(tk *thought.Thought) {
		t.Helper()
		if err := n.Thoughts.Enqueue(tk); err != nil {
			t.Fatal(err)
		}
	}
	// t1 runs first (priority 0): the pivot's author. t2 is the existing
	// downstream stage, planned against t1 AND the stale t3; t3 is the step
	// the pivot will discover is no longer needed.
	enqueue(&thought.Thought{ID: "t1", Prompt: "parent task", Priority: 0, Status: thought.ThoughtPending, CreatedAt: now, UpdatedAt: now})
	enqueue(&thought.Thought{ID: "t3", Prompt: "stale side task", Priority: 3, Status: thought.ThoughtPending, CreatedAt: now, UpdatedAt: now})
	enqueue(&thought.Thought{ID: "t2", Prompt: "old downstream step", Priority: 2, DependsOn: []string{"t1", "t3"}, Status: thought.ThoughtPending, CreatedAt: now, UpdatedAt: now})

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	parent := waitStatus(t, n, "t1", "complete")
	if parent.Result != "pivoted" {
		t.Fatalf("parent result = %q, want the pivot's closing reply", parent.Result)
	}

	// 1. The handoff is in short-term memory, so the next thought can read it.
	// stm_write stages on the ordered writer, so the persisted record can
	// trail the thought's completion by a writer tick: wait for it rather
	// than reading immediately (NAVI-678 flake).
	records, sawHandoff := waitMemoryContains(t, backend, handoff, 5*time.Second)
	if !sawHandoff {
		t.Fatalf("the pivot wrote no stm_write handoff into short-term memory: %+v", records)
	}

	// 2. The successor is a child thought created as a dependent: it names
	// t1 in depends_on, declares its skills, and is blocked behind the
	// parent while the parent is still running (visible in the creation
	// result the model itself saw).
	var successor *thought.Thought
	for _, x := range n.Thoughts.GetThoughts() {
		if strings.HasPrefix(x.Prompt, "successor:") {
			successor = x
		}
	}
	if successor == nil {
		t.Fatal("the pivot created no successor child thought")
	}
	if want := []string{"t1"}; !reflect.DeepEqual(successor.DependsOn, want) {
		t.Fatalf("successor depends_on = %v, want %v", successor.DependsOn, want)
	}
	if want := []string{"deploy_runbook"}; !reflect.DeepEqual(successor.Skills, want) {
		t.Fatalf("successor skills = %v, want %v", successor.Skills, want)
	}
	if !strings.Contains(successor.Assembled, handoff) {
		t.Fatalf("successor's assembled context is missing the stm_write handoff: %q", successor.Assembled)
	}
	if out := requestText(mock); !strings.Contains(out, `"blocked_by":["t1"]`) {
		t.Fatalf("the thoughts_create result did not report the successor blocked behind t1:\n%s", out)
	}

	// 3. The existing downstream stage was rewired in place: its prompt was
	// replaced and depends_on was a FULL replacement (the stale t3 edge is
	// gone, t1 kept).
	rewired := waitStatus(t, n, "t2", "complete")
	if want := []string{"t1"}; !reflect.DeepEqual(rewired.DependsOn, want) {
		t.Fatalf("rewired t2 depends_on = %v, want the full replacement %v", rewired.DependsOn, want)
	}
	if rewired.Prompt != "rewritten: verify the parser end to end" {
		t.Fatalf("rewired t2 prompt = %q, want the replacement prompt", rewired.Prompt)
	}

	// 4. The stale step is gone from the queue.
	if _, err := n.Thoughts.GetThought("t3"); err == nil {
		t.Fatal("the pivot's thoughts_delete did not remove the stale thought t3")
	}

	// 5. The successor is released by the parent's completion (not before):
	// it runs and completes after t1, and before the downstream t2 it now
	// precedes.
	waitStatus(t, n, successor.ID, "complete")
	out := requestText(mock)
	successorRun := strings.Index(out, "successor: finish the parser")
	rewiredRun := strings.Index(out, "rewritten: verify the parser end to end")
	if successorRun < 0 || rewiredRun < 0 {
		t.Fatalf("both successors should have run through the model: successor at %d, t2 at %d", successorRun, rewiredRun)
	}
	if successorRun > rewiredRun {
		t.Fatal("the successor ran after the downstream it rewired; the pivot's edge rewrite did not order them")
	}
}

// TestThoughtAtTheTurnCapDoesNotPivotWithoutTheModel pins ADR 0052's ruling
// that the trigger is the model's explicit decision and no runtime threshold
// pivots a thought. A thought that burns its whole turn cap issuing its own
// tool calls — seeing the pivot notice on every warning turn — is not rewired,
// not reparented, not completed and given no children: the cap ends it exactly
// as before, and the notice is the only effect.
func TestThoughtAtTheTurnCapDoesNotPivotWithoutTheModel(t *testing.T) {
	const cap = 4
	mock := llm.NewMockProvider(keepCalling(cap + 1)...)
	n := mockNavi(t, mock, WithMaxTurns(cap))
	if err := n.Tools.Add(echoMaxTool()); err != nil {
		t.Fatal(err)
	}
	addThoughtsTools(t, n)

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{ID: "t1", Prompt: "grind on"}); err != nil {
		t.Fatal(err)
	}
	waitStatusWithin(t, n, "t1", "failed", 10e9)

	// The notice reached the model (it is the only runtime effect)...
	if !strings.Contains(requestText(mock), "pivot rather than grind") {
		t.Fatal("the turn-budget notice never reached the model")
	}
	// ...and nothing pivoted the thought: no child was created, its edges
	// are untouched, and it ended at the cap rather than `complete`.
	all := n.Thoughts.GetThoughts()
	if len(all) != 1 {
		ids := make([]string, 0, len(all))
		for _, x := range all {
			ids = append(ids, x.ID)
		}
		t.Fatalf("a thought was created without the model asking: %v", ids)
	}
	got, err := n.Thoughts.GetThought("t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.DependsOn) != 0 {
		t.Fatalf("t1 was reparented without the model asking: depends_on = %v", got.DependsOn)
	}
	if got.Metadata[thought.MetadataPlanChildren] != "" {
		t.Fatalf("a pivot child was queued without the model asking: plan_children = %q", got.Metadata[thought.MetadataPlanChildren])
	}
	if got.Status != thought.ThoughtFailed {
		t.Fatalf("t1 status = %s, want the cap's failed — no runtime threshold completes a thought", got.Status)
	}
}
