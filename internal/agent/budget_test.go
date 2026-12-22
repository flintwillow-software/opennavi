package agent

import (
	"strings"
	"testing"
)

func textTurn() [][]Event {
	return [][]Event{{
		{Type: EventMessageStart},
		{Type: EventContentDelta, Content: "ok"},
		{Type: EventMessageEnd},
		{Type: EventStop},
	}}
}

// TestBudgetNoticeInjectedOnce pins the deferral trigger: when a run
// approaches the thought's context budget, the loop tells the agent once
// (ADR 0013), because there is no compaction.
func TestBudgetNoticeInjectedOnce(t *testing.T) {
	a := NewAgent(AgentConfig{Provider: "mock", Model: "test-model", ContextBudget: 20, BudgetWarning: 0.5})
	a.Provider = &mockProvider{responses: textTurn()}

	if err := a.Prompt(strings.Repeat("word ", 200), nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	count := 0
	for _, m := range a.State().Messages {
		if strings.Contains(m.Content, "approaching its context budget") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("deferral notice injected %d times, want exactly 1", count)
	}
}

func TestBudgetNoticeDisabledWithoutABudget(t *testing.T) {
	a := NewAgent(AgentConfig{Provider: "mock", Model: "test-model"})
	a.Provider = &mockProvider{responses: textTurn()}

	if err := a.Prompt(strings.Repeat("word ", 200), nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	for _, m := range a.State().Messages {
		if strings.Contains(m.Content, "approaching its context budget") {
			t.Fatal("a run with no budget must not inject a deferral notice")
		}
	}
}

// budgetNoticeText returns the injected deferral notice, or "".
func budgetNoticeText(a *Agent) string {
	for _, m := range a.State().Messages {
		if strings.Contains(m.Content, "approaching its context budget") {
			return m.Content
		}
	}
	return ""
}

// TestBudgetNoticeNamesThePivotPath pins the wording ADR 0052 decision 3 asks
// for: the context-budget notice is the one-shot pivot cue, and it names the
// whole write path — stm_write handoff, dependent child, thoughts_update
// rewire, thoughts_delete cleanup, finish with complete — not just "defer".
func TestBudgetNoticeNamesThePivotPath(t *testing.T) {
	a := NewAgent(AgentConfig{Provider: "mock", Model: "test-model", ContextBudget: 20, BudgetWarning: 0.5})
	a.Provider = &mockProvider{responses: textTurn()}

	if err := a.Prompt(strings.Repeat("word ", 200), nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	text := budgetNoticeText(a)
	if text == "" {
		t.Fatal("no deferral notice to inspect")
	}
	for _, want := range []string{
		"stm_write", "thoughts_create", "depends_on",
		"thoughts_update", "thoughts_delete", "complete", "pivot", "move-on",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("deferral notice does not name the pivot path %q: %s", want, text)
		}
	}
	for _, unwanted := range []string{"cancelled", "canceled", "failed", "aborting", "terminating"} {
		if strings.Contains(strings.ToLower(text), unwanted) {
			t.Errorf("deferral notice reads as %q; it is advice, not a failure report", unwanted)
		}
	}
}

// TestBudgetNoticeForbidsParking pins the NAVI-723 wording half: the notice
// names the pause call by name and forbids it for a pivot. A model that had
// already written its handoff and queued a dependent child still called
// thoughts_update status: pause to hand off, and a parked thought never
// resumes on its own — its child stays blocked forever (NAVI-709).
func TestBudgetNoticeForbidsParking(t *testing.T) {
	a := NewAgent(AgentConfig{Provider: "mock", Model: "test-model", ContextBudget: 20, BudgetWarning: 0.5})
	a.Provider = &mockProvider{responses: textTurn()}

	if err := a.Prompt(strings.Repeat("word ", 200), nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	text := budgetNoticeText(a)
	for _, want := range []string{
		"status pause", "do NOT call thoughts_update", "being interrupted",
		"never resumes on its own", "stay blocked forever",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("deferral notice does not forbid parking %q: %s", want, text)
		}
	}
}

// TestBudgetNoticeFiresOnlyPastTheDefaultThreshold pins the one-shot cue's
// window at the shipped default warning (80% of the thought's context budget):
// a run comfortably inside its budget is told nothing, and one that crosses
// the line is told once. The notice is not a threshold that acts — it is only
// text the run crosses.
func TestBudgetNoticeFiresOnlyPastTheDefaultThreshold(t *testing.T) {
	// ContextBudget 100 with the default 0.8 warning: the threshold is 80
	// estimated tokens. 300 chars is ~75 tokens (+1 for the reply), under it;
	// 320 chars is 80 tokens, at it.
	under := NewAgent(AgentConfig{Provider: "mock", Model: "test-model", ContextBudget: 100})
	under.Provider = &mockProvider{responses: textTurn()}
	if err := under.Prompt(strings.Repeat("x", 300), nil); err != nil {
		t.Fatal(err)
	}
	under.WaitForIdle()
	if text := budgetNoticeText(under); text != "" {
		t.Fatalf("a run under the 80%% threshold was told it was approaching its budget: %q", text)
	}

	over := NewAgent(AgentConfig{Provider: "mock", Model: "test-model", ContextBudget: 100})
	over.Provider = &mockProvider{responses: textTurn()}
	if err := over.Prompt(strings.Repeat("x", 320), nil); err != nil {
		t.Fatal(err)
	}
	over.WaitForIdle()
	if text := budgetNoticeText(over); text == "" {
		t.Fatal("a run at the 80% threshold carried no deferral notice")
	}
}
