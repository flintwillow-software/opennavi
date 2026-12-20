package thought

import (
	"reflect"
	"strings"
	"testing"
)

// ── pre-run planning heuristic (ADR 0052 decision 1) ────────────────────
//
// The heuristic is a pure, deterministic read of the prompt against the run's
// ceilings (MaxTurns, ContextBudget): no model call, no planner mode, no
// queue. These tests pin the estimate and the shape/edge vocabulary.

// smallSignals fits any ordinary prompt: a generous budget and turn cap.
func smallSignals() PlanSignals {
	return PlanSignals{PromptTokens: 12, AssembledTokens: 40, MaxTurns: 32, ContextBudget: 1000}
}

func TestAssessSmallPromptRunsAsItself(t *testing.T) {
	a := Assess("p1", "Read the README and summarize it.", smallSignals())
	if a.Shape != PlanShapeSelf {
		t.Fatalf("shape = %s, want %s (a single-thought-sized prompt must run as itself)", a.Shape, PlanShapeSelf)
	}
	if len(a.Children) != 0 {
		t.Fatalf("children = %d, want none for a self thought", len(a.Children))
	}
	if !strings.Contains(a.Reason, "fits one thought") {
		t.Errorf("reason = %q, want it to say the task fits one thought", a.Reason)
	}
	if a.Scope != "1 part: read" {
		t.Errorf("scope = %q, want %q", a.Scope, "1 part: read")
	}
}

func TestAssessIsDeterministic(t *testing.T) {
	prompt := "1. Read module-a\n2. Inspect module-b\n3. Summarize the results"
	sig := PlanSignals{PromptTokens: 300, AssembledTokens: 100, MaxTurns: 32, ContextBudget: 200}
	first := Assess("p1", prompt, sig)
	for i := 0; i < 5; i++ {
		next := Assess("p1", prompt, sig)
		if !reflect.DeepEqual(first, next) {
			t.Fatalf("assessment %d differs:\n first: %+v\n next:  %+v", i, first, next)
		}
	}
}

func TestAssessOversizedMonolithPlansOneChild(t *testing.T) {
	prompt := "Write a complete implementation of the distributed scheduler, covering leader election, log replication, snapshotting, and recovery in depth."
	sig := PlanSignals{PromptTokens: 400, AssembledTokens: 100, MaxTurns: 32, ContextBudget: 200}
	a := Assess("p1", prompt, sig)
	if a.Shape != PlanShapeOneChild {
		t.Fatalf("shape = %s, want %s", a.Shape, PlanShapeOneChild)
	}
	if len(a.Children) != 1 {
		t.Fatalf("children = %d, want exactly one continuation child", len(a.Children))
	}
	child := a.Children[0]
	if child.Stage != "continuation" {
		t.Errorf("stage = %q, want continuation", child.Stage)
	}
	if child.Intent != IntentWrite {
		t.Errorf("intent = %s, want %s", child.Intent, IntentWrite)
	}
	if len(child.DependsOn) != 0 {
		t.Errorf("depends_on = %v, want none (the implicit creator edge is added by the runtime)", child.DependsOn)
	}
	if !strings.Contains(child.Prompt, prompt) {
		t.Errorf("child prompt does not carry the task: %q", child.Prompt)
	}
	if !strings.Contains(a.Reason, "200-token budget") || !strings.Contains(a.Reason, "one child") {
		t.Errorf("reason = %q, want the crossed budget and the one-child shape", a.Reason)
	}
}

func TestAssessOrderedPartsPlanAChain(t *testing.T) {
	prompt := "1. Read the current implementation\n2. Implement the missing handler\n3. Run the test suite"
	sig := PlanSignals{PromptTokens: 300, AssembledTokens: 100, MaxTurns: 32, ContextBudget: 200}
	a := Assess("p1", prompt, sig)
	if a.Shape != PlanShapeChain {
		t.Fatalf("shape = %s, want %s", a.Shape, PlanShapeChain)
	}
	if len(a.Children) != 3 {
		t.Fatalf("children = %d, want 3 chain stages", len(a.Children))
	}
	wantIntents := []StageIntent{IntentRead, IntentWrite, IntentExecute}
	wantStages := []string{"chain:1/3", "chain:2/3", "chain:3/3"}
	for i, child := range a.Children {
		if child.Stage != wantStages[i] {
			t.Errorf("child %d stage = %q, want %q", i, child.Stage, wantStages[i])
		}
		if child.Intent != wantIntents[i] {
			t.Errorf("child %d intent = %s, want %s", i, child.Intent, wantIntents[i])
		}
		switch i {
		case 0:
			if len(child.DependsOn) != 0 {
				t.Errorf("first stage depends_on = %v, want none", child.DependsOn)
			}
		default:
			if !reflect.DeepEqual(child.DependsOn, []int{i - 1}) {
				t.Errorf("stage %d depends_on = %v, want [%d]", i, child.DependsOn, i-1)
			}
		}
	}
	if !strings.Contains(a.Children[1].Prompt, "Implement the missing handler") {
		t.Errorf("chain stage prompt missing its text: %q", a.Children[1].Prompt)
	}
	if a.Scope != "3 parts: read,write,execute" {
		t.Errorf("scope = %q, want %q", a.Scope, "3 parts: read,write,execute")
	}
	if !strings.Contains(a.Reason, "chain") {
		t.Errorf("reason = %q, want it to name the chain shape", a.Reason)
	}
}

func TestAssessThenClausesPlanAChain(t *testing.T) {
	sig := PlanSignals{PromptTokens: 200, AssembledTokens: 100, MaxTurns: 32, ContextBudget: 100}
	a := Assess("p1", "Read the config then update the timeout then run the tests", sig)
	if a.Shape != PlanShapeChain {
		t.Fatalf("shape = %s, want chain from sequential 'then' clauses", a.Shape)
	}
	if len(a.Children) != 3 {
		t.Fatalf("children = %d, want 3", len(a.Children))
	}
	want := []StageIntent{IntentRead, IntentWrite, IntentExecute}
	for i, child := range a.Children {
		if child.Intent != want[i] {
			t.Errorf("child %d intent = %s, want %s", i, child.Intent, want[i])
		}
	}
}

func TestAssessParallelPartsPlanFanOutThenFanIn(t *testing.T) {
	prompt := "For each module in parallel:\n1. Inspect module-a\n2. Inspect module-b\n3. Summarize the findings"
	sig := PlanSignals{PromptTokens: 300, AssembledTokens: 100, MaxTurns: 32, ContextBudget: 200}
	a := Assess("p1", prompt, sig)
	if a.Shape != PlanShapeFanOutFanIn {
		t.Fatalf("shape = %s, want %s", a.Shape, PlanShapeFanOutFanIn)
	}
	if len(a.Children) != 3 {
		t.Fatalf("children = %d, want 2 branches + 1 join", len(a.Children))
	}
	branch1, branch2, join := a.Children[0], a.Children[1], a.Children[2]
	if branch1.Stage != "branch:1/2" || branch2.Stage != "branch:2/2" {
		t.Errorf("branch stages = %q, %q", branch1.Stage, branch2.Stage)
	}
	if len(branch1.DependsOn) != 0 || len(branch2.DependsOn) != 0 {
		t.Errorf("branches must be independent: %v / %v", branch1.DependsOn, branch2.DependsOn)
	}
	if join.Stage != "join" {
		t.Errorf("join stage = %q, want join", join.Stage)
	}
	if !reflect.DeepEqual(join.DependsOn, []int{0, 1}) {
		t.Errorf("join depends_on = %v, want [0 1]", join.DependsOn)
	}
	if !strings.Contains(join.Prompt, "Summarize the findings") {
		t.Errorf("join prompt should carry the prompt's own closing part: %q", join.Prompt)
	}
	if join.Intent != IntentRead {
		t.Errorf("join intent = %s, want read", join.Intent)
	}
	if !strings.Contains(a.Reason, "fan-out-then-fan-in") {
		t.Errorf("reason = %q, want it to name the shape", a.Reason)
	}
}

func TestAssessFanOutWithoutOwnJoinSynthesizesOne(t *testing.T) {
	prompt := "For each module in parallel:\n- Inspect module-a\n- Inspect module-b"
	sig := PlanSignals{PromptTokens: 300, AssembledTokens: 100, MaxTurns: 32, ContextBudget: 200}
	a := Assess("p1", prompt, sig)
	if a.Shape != PlanShapeFanOutFanIn {
		t.Fatalf("shape = %s, want fan-out-then-fan-in", a.Shape)
	}
	if len(a.Children) != 3 {
		t.Fatalf("children = %d, want 2 branches + a synthesized join", len(a.Children))
	}
	join := a.Children[2]
	if join.Stage != "join" || !reflect.DeepEqual(join.DependsOn, []int{0, 1}) {
		t.Errorf("join = %+v, want a join depending on both branches", join)
	}
	if !strings.Contains(strings.ToLower(join.Prompt), "combine") || join.Intent != IntentRead {
		t.Errorf("synthesized join = %+v, want a read-class combine/verify stage", join)
	}
}

// TestAssessFanOutWithoutEnumerablePartsPlansOneChild: a fan-out marker with
// nothing to enumerate cannot estimate a branch count, so the heuristic does
// not invent one — the oversized task plans a single continuation instead.
func TestAssessFanOutWithoutEnumerablePartsPlansOneChild(t *testing.T) {
	sig := PlanSignals{PromptTokens: 300, AssembledTokens: 100, MaxTurns: 32, ContextBudget: 200}
	a := Assess("p1", "Run the tests for each module in the repository.", sig)
	if a.Shape != PlanShapeOneChild {
		t.Fatalf("shape = %s, want one_child when no branches can be enumerated", a.Shape)
	}
	if len(a.Children) != 1 {
		t.Fatalf("children = %d, want 1", len(a.Children))
	}
}

func TestAssessTurnsCeilingTriggersSplit(t *testing.T) {
	prompt := "1. Read a.txt\n2. Read b.txt\n3. Read c.txt"
	// Fits the context budget, but ~6 estimated turns exceed a 4-turn cap.
	sig := PlanSignals{PromptTokens: 20, AssembledTokens: 10, MaxTurns: 4, ContextBudget: 1000}
	a := Assess("p1", prompt, sig)
	if a.Shape != PlanShapeChain {
		t.Fatalf("shape = %s, want chain from the turn ceiling", a.Shape)
	}
	if !strings.Contains(a.Reason, "turn cap") {
		t.Errorf("reason = %q, want it to name the turn cap", a.Reason)
	}

	// Raising the cap lets the same prompt run as itself.
	sig.MaxTurns = 8
	if got := Assess("p1", prompt, sig); got.Shape != PlanShapeSelf {
		t.Fatalf("shape = %s, want self once the turn cap is not crossed", got.Shape)
	}

	// Unbounded ceilings never split: splitting needs a crossed ceiling.
	unbounded := PlanSignals{PromptTokens: 100000, AssembledTokens: 100000}
	if got := Assess("p1", prompt, unbounded); got.Shape != PlanShapeSelf {
		t.Fatalf("shape = %s, want self when both ceilings are unbounded", got.Shape)
	}
}

func TestAssessIntentClassification(t *testing.T) {
	cases := []struct {
		text string
		want StageIntent
	}{
		{"Read the file", IntentRead},
		{"Inspect and summarize the notes", IntentRead},
		{"Refactor the queue", IntentWrite},
		{"Implement the fix", IntentWrite},
		{"Run the tests", IntentExecute},
		{"Deploy the service", IntentExecute},
		{"Inspect the logs and deploy the fix", IntentExecute},
		{"Do the thing", IntentUnspecified},
	}
	for _, tc := range cases {
		if got := classifyIntent(tc.text); got != tc.want {
			t.Errorf("classifyIntent(%q) = %s, want %s", tc.text, got, tc.want)
		}
	}
}

func TestAssessEmptyPromptRunsAsItself(t *testing.T) {
	a := Assess("p1", "   ", smallSignals())
	if a.Shape != PlanShapeSelf || len(a.Children) != 0 {
		t.Fatalf("empty prompt = %+v, want self with no children", a)
	}
}
