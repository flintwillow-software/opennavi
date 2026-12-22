package thoughts

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/thought"
)

// ── the deliberate-park stall, through the tool surface (NAVI-709) ───────
//
// This is the production path of the ADR 0052 pivot. A running thought calls
// thoughts_create to queue its successor; thoughts.go then appends an IMPLICIT
// dependency on the creator (the NAVI-657 edge), so the successor is blocked
// until the creator completes. The creator then parks deliberately
// (thoughts_update status=pause) — and a deliberate park never completes, so
// the successor is never claimable.
//
// The fix makes the stall VISIBLE: the park emits EventChainStalled naming the
// stranded dependent. The dependent stays pending — a park is a hand-off and
// the parent can be resumed, so failing the dependent would foreclose that.

// TestPivotSuccessorStallIsReportedOnTheImplicitCreatorEdge reproduces the
// live failure (self-124a3bd7 pending/blocked_by the paused parent
// self-ece8327d) and pins that the tool path reports it.
func TestPivotSuccessorStallIsReportedOnTheImplicitCreatorEdge(t *testing.T) {
	q := routeQueue(t)
	reg := toolRegistry(t, q)

	var events []thought.Event
	q.OnEvent(func(ev thought.Event) { events = append(events, ev) })

	// The parent runs: enqueue and claim it, so the runtime would dispatch
	// its tools with its id in the context.
	parent := &thought.Thought{ID: "navi-709-parent", Prompt: "pivot stage", Priority: 2}
	if err := q.Enqueue(parent); err != nil {
		t.Fatal(err)
	}
	if claimed, ok := q.Dequeue(); !ok || claimed.ID != "navi-709-parent" {
		t.Fatalf("parent not claimable: %v (ok=%v)", claimed, ok)
	}

	// The parent creates its successor, exactly as the tool does at runtime:
	// no explicit depends_on, the context carries the caller.
	ctx := thought.WithThoughtID(context.Background(), "navi-709-parent")
	out, err := reg.Dispatch(ctx, "thoughts_create", json.RawMessage(`{"prompt":"the successor stage"}`))
	if err != nil {
		t.Fatalf("thoughts_create: %v", err)
	}
	var created map[string]any
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatal(err)
	}
	childID := created["id"].(string)

	got, err := q.GetThought(childID)
	if err != nil {
		t.Fatal(err)
	}
	// Sanity: the implicit creator edge is what makes this the production
	// path — without it there is no stall to report.
	if len(got.DependsOn) != 1 || got.DependsOn[0] != "navi-709-parent" {
		t.Fatalf("successor depends_on = %v, want the implicit creator edge [navi-709-parent]", got.DependsOn)
	}

	// The pivot: park the parent deliberately, with a reason.
	if _, err := reg.Dispatch(ctx, "thoughts_update",
		json.RawMessage(`{"id":"navi-709-parent","status":"pause","reason":"yielding to more urgent work"}`)); err != nil {
		t.Fatalf("park: %v", err)
	}
	if s := statusOfThought(t, q, "navi-709-parent"); s != thought.ThoughtPaused {
		t.Fatalf("parent status = %q, want paused", s)
	}

	// The stall is REPORTED: an EventChainStalled names the parked parent in
	// ThoughtID and the stranded successor in Detail.
	var stalled *thought.Event
	for i := range events {
		if events[i].Kind == thought.EventChainStalled {
			stalled = &events[i]
		}
	}
	if stalled == nil {
		t.Fatalf("no EventChainStalled emitted for the pivot park")
	}
	if stalled.ThoughtID != "navi-709-parent" {
		t.Fatalf("EventChainStalled ThoughtID = %q, want the parked parent", stalled.ThoughtID)
	}
	if !strings.Contains(stalled.Detail, childID) {
		t.Fatalf("EventChainStalled Detail = %q, want it to name the stranded successor %s", stalled.Detail, childID)
	}

	// The successor is REPORTED, never failed: a park is a hand-off, and the
	// parent can be resumed.
	if s := statusOfThought(t, q, childID); s != thought.ThoughtPending {
		t.Fatalf("successor status = %q, want %q (a park reports, it does not fail)", s, thought.ThoughtPending)
	}
	blocked := thought.UnmetDependencies(got, q.GetThoughts())
	if len(blocked) != 1 || blocked[0] != "navi-709-parent" {
		t.Fatalf("UnmetDependencies(successor) = %v, want [navi-709-parent]", blocked)
	}
}

func statusOfThought(t *testing.T, q *thought.Queue, id string) thought.ThoughtStatus {
	t.Helper()
	got, err := q.GetThought(id)
	if err != nil {
		t.Fatal(err)
	}
	return got.Status
}
