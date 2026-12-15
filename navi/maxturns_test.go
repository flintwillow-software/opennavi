package navi

import (
	"context"
	"strings"
	"testing"

	"github.com/flintwillow-software/opennavi/internal/llm"
	"github.com/flintwillow-software/opennavi/thought"
	"github.com/flintwillow-software/opennavi/tool"
)

// The agent package pins the turn-budget notice itself (internal/agent,
// NAVI-662). What only a navi-level test can pin is the WIRE: navi.WithMaxTurns
// and NAVI_MAX_TURNS reach AgentConfig.MaxTurns through the runner, and a
// navi that sets no cap keeps the agent's own default instead of collapsing to
// a zero cap. Both are silent failures — a cap that never arrives leaves the
// provider at the default and the model uninformed, and a cap of zero would
// stop every thought on its first round trip.

// echoMaxTool is the read-only tool the scripted calls reach for: the run has
// to issue a real call each turn, and a tool that fails validation rejects the
// navi before the thought ever starts.
func echoMaxTool() tool.Tool {
	return scriptedTool("echo_max", tool.AccessReadOnly,
		func(context.Context, map[string]any) (string, error) { return "ok", nil })
}

// keepCalling is a script long enough to burn any cap under test: every turn
// issues one tool call, so the run can only end by exhausting MaxTurns.
func keepCalling(n int) [][]llm.StreamEvent {
	out := make([][]llm.StreamEvent, 0, n)
	for range n {
		out = append(out, toolCallStream("echo_max", `{"x":"hi"}`))
	}
	return out
}

// TestWithMaxTurnsReachesTheAgent pins the option: a navi declaring
// WithMaxTurns(n) really runs the thought under that cap, and the notice that
// the cap produces reaches the provider on the warning turns.
func TestWithMaxTurnsReachesTheAgent(t *testing.T) {
	const cap = 4
	mock := llm.NewMockProvider(keepCalling(cap + 1)...)
	n := mockNavi(t, mock, WithMaxTurns(cap))
	if err := n.Tools.Add(echoMaxTool()); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{ID: "t1", Prompt: "keep going"}); err != nil {
		t.Fatal(err)
	}
	waitStatusWithin(t, n, "t1", "failed", 10e9)

	// The cap stopped the run: exactly `cap` round trips, not the 32 default.
	if got := mock.Calls(); got != cap {
		t.Fatalf("provider saw %d round trips, want the WithMaxTurns cap of %d", got, cap)
	}

	// 4 × 0.75 = 3: the last quarter is turns 3-4, and the notice must be on
	// both in the conversation the provider actually receives.
	reqs := mock.Requests()
	for i, req := range reqs {
		turn := i + 1
		text := joinedText(req)
		inWindow := turn >= 3
		if inWindow && !strings.Contains(text, "[turn ") {
			t.Errorf("turn %d/%d carried no budget notice: %q", turn, cap, text)
		}
		if !inWindow && strings.Contains(text, "[turn ") {
			t.Errorf("turn %d/%d announced the budget before the last quarter", turn, cap)
		}
	}
}

// TestMaxTurnsUnsetKeepsTheAgentDefault is the inverse: a navi that declares no
// cap must not funnel a zero into AgentConfig.MaxTurns, which the agent reads
// as "use DefaultMaxTurns". A zero reaching the loop would stop the first
// round trip.
func TestMaxTurnsUnsetKeepsTheAgentDefault(t *testing.T) {
	mock := llm.NewMockProvider(keepCalling(4)...)
	n := mockNavi(t, mock)
	if err := n.Tools.Add(echoMaxTool()); err != nil {
		t.Fatal(err)
	}

	cancel, done := startServing(t, n)
	defer stopServing(t, cancel, done)

	if err := n.Thoughts.Enqueue(&thought.Thought{ID: "t1", Prompt: "keep going"}); err != nil {
		t.Fatal(err)
	}
	// The run is not cut off at turn 1: it survives to burn the scripted four
	// turns (the mock then answers with a stop, so the run completes), which a
	// zero reaching the loop could never do.
	waitStatusWithin(t, n, "t1", "complete", 10e9)

	if got := mock.Calls(); got < 4 {
		t.Fatalf("unset cap stopped the run after %d round trip(s); DefaultMaxTurns should apply", got)
	}
	// And no notice: four turns is nowhere near the last quarter of 32.
	for i, req := range mock.Requests() {
		if text := joinedText(req); strings.Contains(text, "[turn ") {
			t.Errorf("turn %d of an uncapped run announced a budget: %q", i+1, text)
		}
	}
}

// joinedText flattens every message in a request into one searchable string.
func joinedText(req []llm.Message) string {
	var b strings.Builder
	for _, m := range req {
		b.WriteString(m.Content)
		b.WriteString("\n")
		for _, tr := range m.ToolResults {
			b.WriteString(tr.Content)
			b.WriteString("\n")
		}
	}
	return b.String()
}
