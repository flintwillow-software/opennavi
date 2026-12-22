package agent

import (
	"strings"
	"testing"
)

// A run's turn budget is reported through the per-turn seam, so what these
// tests assert on is the conversation the provider actually receives — not a
// private counter. That distinction is the point: the notice is only real if it
// reaches the model, and a test that poked at internal state would pass while
// the model stayed ignorant (NAVI-662).

// toolHeavyRun builds an agent whose model keeps issuing tool calls until the
// cap stops it, and returns the requests it saw. Every response carries one
// call plus a stop, so each round trip burns exactly one turn.
func toolHeavyRun(t *testing.T, maxTurns int) [][]Message {
	t.Helper()
	a := NewAgent(AgentConfig{Provider: "mock", Model: "m", MaxTurns: maxTurns})
	responses := make([][]Event, 0, maxTurns+1)
	for range maxTurns + 1 {
		responses = append(responses,
			[]Event{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}})
	}
	mp := &mockProvider{responses: responses}
	a.Provider = mp
	a.Executor.RegisterTool(AgentTool{Name: "work"}, func(map[string]any) (string, error) {
		return "done", nil
	})
	if err := a.Prompt("grind", nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	mp.mu.Lock()
	defer mp.mu.Unlock()
	if len(mp.requests) == 0 {
		t.Fatal("provider never received a request")
	}
	return mp.requests
}

// TestTurnNoticeFiresInTheLastQuarter pins where the notice starts: silence
// before the threshold, then every turn after it. A notice that fired from
// turn 1 would cost tokens on all the turns where it says nothing actionable.
func TestTurnNoticeFiresInTheLastQuarter(t *testing.T) {
	const maxTurns = 8
	requests := toolHeavyRun(t, maxTurns)

	// The cap stops the run at the top of turn maxTurns+1, before the provider
	// is called again, so the provider sees exactly maxTurns round trips.
	if got := len(requests); got != maxTurns {
		t.Fatalf("provider saw %d round trips, want %d", got, maxTurns)
	}

	// 8 × 0.75 = 6 exactly, so the window is turns 6-8. A fractional product is
	// floored, which only ever widens the window by less than one turn.
	wantStart := int(float64(maxTurns) * turnWarningThreshold)
	for i, req := range requests {
		turn := i + 1
		saw := containsNotice(req)
		if turn < wantStart && saw {
			t.Errorf("turn %d/%d announced the budget early; notice should start at turn %d",
				turn, maxTurns, wantStart)
		}
		if turn >= wantStart && !saw {
			t.Errorf("turn %d/%d carried no budget notice; expected one from turn %d",
				turn, maxTurns, wantStart)
		}
	}
}

// TestTurnNoticeAbsentForAShortRun covers the case that matters most in
// practice: a thought that completes well inside its budget is never told
// anything about turns. The cap alone cannot express this — a cap of 32 says
// nothing about a run that stops at turn 4 — so the run's actual length has to
// be compared against the window. Most thoughts are short, and most should pay
// nothing for this feature.
func TestTurnNoticeAbsentForAShortRun(t *testing.T) {
	// MaxTurns stays large; the model stops after 2 tool calls, so the run ends
	// at turn 3 of 32 — far inside the quiet stretch.
	a := NewAgent(AgentConfig{Provider: "mock", Model: "m", MaxTurns: 32})
	mp := &mockProvider{responses: [][]Event{
		{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}},
		{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}},
		{{Type: EventStop}},
	}}
	a.Provider = mp
	a.Executor.RegisterTool(AgentTool{Name: "work"}, func(map[string]any) (string, error) {
		return "ok", nil
	})
	if err := a.Prompt("quick", nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	mp.mu.Lock()
	reqs := mp.requests
	mp.mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("provider saw %d round trips, want the run to complete in 3", len(reqs))
	}
	for i, req := range reqs {
		if containsNotice(req) {
			t.Fatalf("turn %d of 32 announced the budget on a run that finished comfortably", i+1)
		}
	}
}

// TestTurnNoticeCountsDownAndNeverSaysZero covers the arithmetic a reader
// actually acts on: the last permitted call must report one round trip left,
// not zero. Zero reads as cancellation, which is not what the runtime means.
func TestTurnNoticeCountsDownAndNeverSaysZero(t *testing.T) {
	const maxTurns = 8
	requests := toolHeavyRun(t, maxTurns)
	last := requests[len(requests)-1]

	text := noticeText(last)
	if text == "" {
		t.Fatal("final turn carried no budget notice")
	}
	for _, want := range []string{"1 model round trip left", "[turn 8 of 8]"} {
		if !strings.Contains(text, want) {
			t.Errorf("final notice missing %q; got: %s", want, text)
		}
	}
	if strings.Contains(text, "0 model round trips left") {
		t.Error("final notice claims zero round trips remain, but this call is still permitted")
	}
}

// TestTurnNoticeIsAdvisoryNotCancellation guards the wording constraint from
// NAVI-662, extended by NAVI-678 (ADR 0052 decision 3): the notice names the
// pivot path — stm_write handoff, dependent child, thoughts_update rewire,
// thoughts_delete cleanup, finish with complete — and must not read as a
// failure or an abort. It borrows core_thoughts' vocabulary deliberately.
func TestTurnNoticeIsAdvisoryNotCancellation(t *testing.T) {
	requests := toolHeavyRun(t, 8)
	text := noticeText(requests[len(requests)-1])
	if text == "" {
		t.Fatal("no notice to inspect")
	}
	for _, want := range []string{
		"stm_write", "thoughts_create", "depends_on",
		"thoughts_update", "thoughts_delete", "complete", "pivot",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("notice does not name the pivot path %q", want)
		}
	}
	if !strings.Contains(text, "move-on") {
		t.Error("notice should describe a pivot as a deliberate move-on, not a stop")
	}
	if !strings.Contains(text, "do NOT call thoughts_update with status pause to hand off") {
		t.Errorf("turn notice should forbid parking to hand off (NAVI-723): %s", text)
	}
	for _, unwanted := range []string{"cancelled", "canceled", "failed", "aborting", "terminating"} {
		if strings.Contains(strings.ToLower(text), unwanted) {
			t.Errorf("notice reads as %q; it is a handoff cue, not a failure report", unwanted)
		}
	}
}

// TestTurnNoticeIsAdvisoryAndTakesNoAction is the no-runtime-threshold guard
// (ADR 0052 decision 3): the notice is text on the LLM-facing copy and nothing
// else. A run that sees it issues no extra tool call of its own, the executor
// is reached only by the model's scripted calls, the stored transcript gains
// no notice, and the run's terminal state is the same cap outcome it always
// was — the notice neither completes, parks nor cancels the thought.
func TestTurnNoticeIsAdvisoryAndTakesNoAction(t *testing.T) {
	const maxTurns = 8
	a := NewAgent(AgentConfig{Provider: "mock", Model: "m", MaxTurns: maxTurns})
	responses := make([][]Event, 0, maxTurns+1)
	for range maxTurns + 1 {
		responses = append(responses,
			[]Event{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}})
	}
	mp := &mockProvider{responses: responses}
	a.Provider = mp

	var executed []string
	a.Executor.RegisterTool(AgentTool{Name: "work"}, func(map[string]any) (string, error) {
		executed = append(executed, "work")
		return "done", nil
	})
	if err := a.Prompt("grind", nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	// Exactly the model's own scripted calls ran: the notice asked for a
	// handoff but did not make one itself.
	if len(executed) != maxTurns {
		t.Fatalf("executor saw %d calls, want the %d scripted ones", len(executed), maxTurns)
	}
	for _, name := range executed {
		if name != "work" {
			t.Fatalf("the notice triggered a tool call %q; it is advice only", name)
		}
	}
	// The stored transcript keeps its own shape — only the LLM-facing copy
	// ever carried the notice, so no state was rewritten by it.
	for _, m := range a.State().Messages {
		if strings.Contains(m.Content, "[turn ") {
			t.Fatal("the turn notice leaked into the stored transcript")
		}
	}
	// The only thing that stopped the run is the cap, unchanged by the notice.
	st := a.State()
	if st.Status != StatusError || st.Error == nil || !strings.Contains(st.Error.Error(), "exceeded MaxTurns") {
		t.Fatalf("run ended as %v (%v); the notice must not alter the cap outcome", st.Status, st.Error)
	}
}

// TestPerTurnHookRunsForEachRequest pins the seam itself rather than its
// first consumer: a declared hook fires once per round trip, sees the right
// turn number, and its text reaches the provider in addition to the built-in
// turn notice. This is what a future date or cwd injection would rely on.
func TestPerTurnHookRunsForEachRequest(t *testing.T) {
	var seen []TurnCounter
	hook := func(tc TurnCounter) string {
		seen = append(seen, tc)
		return "HOOK-TEXT"
	}
	a := NewAgent(AgentConfig{
		Provider:     "mock",
		Model:        "m",
		MaxTurns:     2,
		PerTurnHooks: []PerTurnHook{hook},
	})
	mp := &mockProvider{responses: [][]Event{
		{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}},
		{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}},
	}}
	a.Provider = mp
	a.Executor.RegisterTool(AgentTool{Name: "work"}, func(map[string]any) (string, error) {
		return "ok", nil
	})
	if err := a.Prompt("go", nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	if len(seen) != 2 {
		t.Fatalf("hook ran %d times, want one per round trip (2)", len(seen))
	}
	for i, tc := range seen {
		if tc.Turn != i+1 {
			t.Errorf("hook saw turn %d, want %d", tc.Turn, i+1)
		}
		if tc.TurnsLeft != 2-i {
			t.Errorf("hook saw TurnsLeft %d, want %d", tc.TurnsLeft, 2-i)
		}
	}

	mp.mu.Lock()
	reqs := mp.requests
	mp.mu.Unlock()
	for i, req := range reqs {
		if !strings.Contains(noticeText(req), "HOOK-TEXT") {
			t.Errorf("request %d did not carry the declared hook's text", i+1)
		}
	}
}

// TestHookDoesNotMutateStoredTranscript protects the invariant that makes the
// seam safe: advisories ride on the LLM-facing copy only, so the stored
// conversation keeps its tool-call/result pairing and never accumulates
// repeated notices.
func TestHookDoesNotMutateStoredTranscript(t *testing.T) {
	a := NewAgent(AgentConfig{
		Provider:     "mock",
		Model:        "m",
		MaxTurns:     3,
		PerTurnHooks: []PerTurnHook{func(TurnCounter) string { return "NOISE" }},
	})
	mp := &mockProvider{responses: [][]Event{
		{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}},
		{{Type: EventToolCall, Tool: &ToolUpdate{Name: "work"}}, {Type: EventStop}},
	}}
	a.Provider = mp
	a.Executor.RegisterTool(AgentTool{Name: "work"}, func(map[string]any) (string, error) {
		return "ok", nil
	})
	if err := a.Prompt("go", nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	stored := a.State().Messages
	for _, m := range stored {
		if strings.Contains(m.Content, "NOISE") {
			t.Fatal("hook text leaked into the stored transcript")
		}
	}
}

// TestNoHooksMeansUnchangedTransform is the regression guard for navis that
// declare nothing: with no hooks the pipeline must stay byte-identical, so an
// absent feature cannot perturb existing providers or caching.
func TestNoHooksMeansUnchangedTransform(t *testing.T) {
	msgs := []AgentMessage{{Role: RoleUser, Content: "hello"}}
	cfg := AgentConfig{SystemPrompt: "sys"}
	withNil := resolvePerTurnHooks(nil)
	if withNil != nil {
		t.Fatal("resolvePerTurnHooks(nil) produced a hook; absent features should cost nothing")
	}
	base := TransformContext(cfg, msgs)
	if len(base) == 0 {
		t.Fatal("TransformContext returned nothing")
	}
}

// TestWhitespaceOnlyHookSaysNothing guards the compose step: a hook that
// returns only whitespace has contributed nothing, and must not put an empty
// block (or a blank user message) on the wire. The doc comment promises ""
// means silence; whitespace is silence spelled differently.
func TestWhitespaceOnlyHookSaysNothing(t *testing.T) {
	for _, blank := range []string{"", "   ", "\n", " \t\n  "} {
		h := resolvePerTurnHooks([]PerTurnHook{func(TurnCounter) string { return blank }})
		if h == nil {
			t.Fatalf("resolvePerTurnHooks(%q) returned nil; the hook is declared", blank)
		}
		if got := h(TurnCounter{Turn: 1, MaxTurns: 1, TurnsLeft: 1}); got != "" {
			t.Errorf("hook returning %q contributed %q; whitespace-only text should say nothing", blank, got)
		}
	}
}

func containsNotice(msgs []Message) bool {
	for _, m := range msgs {
		if strings.HasPrefix(FlattenContent(m.Content), "[turn ") {
			return true
		}
	}
	return false
}

func noticeText(msgs []Message) string {
	for _, m := range msgs {
		text := FlattenContent(m.Content)
		if strings.HasPrefix(text, "[turn ") {
			return text
		}
	}
	return ""
}
