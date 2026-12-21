package agent

import (
	"testing"
	"time"
)

// TestUsageRidesMessageEnd pins NAVI-703's agent half: the provider's token
// usage is carried on the message_end agent event, and the run's round-trip
// position is carried on turn_start, so the observation stream (and the TUI's
// context/turn meter) has the numbers without reading internal state.
func TestUsageRidesMessageEnd(t *testing.T) {
	a := NewAgent(AgentConfig{Provider: "mock", Model: "test-model", ContextBudget: 1000})
	a.Provider = &mockProvider{responses: [][]Event{{
		{Type: EventMessageStart},
		{Type: EventContentDelta, Content: "ok"},
		{Type: EventMessageEnd, Usage: &Usage{InputTokens: 420, OutputTokens: 17}},
		{Type: EventStop},
	}}}

	var ends []AgentEvent
	var starts []AgentEvent
	a.Subscribe(func(ev AgentEvent) {
		switch ev.Type {
		case AgentEventMessageEnd:
			ends = append(ends, ev)
		case AgentEventTurnStart:
			starts = append(starts, ev)
		}
	}, false)

	if err := a.Prompt("hi", nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	deadline := time.Now().Add(2 * time.Second)
	for len(ends) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(ends) == 0 {
		t.Fatal("no message_end event fired")
	}
	if ends[0].Usage == nil {
		t.Fatalf("message_end carries no usage: %+v", ends[0])
	}
	if ends[0].Usage.InputTokens != 420 || ends[0].Usage.OutputTokens != 17 {
		t.Errorf("usage = %+v, want input 420 output 17", ends[0].Usage)
	}
	if ends[0].ContextBudget != 1000 {
		t.Errorf("context budget = %d, want 1000", ends[0].ContextBudget)
	}
	if len(starts) == 0 {
		t.Fatal("no turn_start event fired")
	}
	if starts[0].Turn != 1 || starts[0].MaxTurns != DefaultMaxTurns {
		t.Errorf("turn_start = turn %d / max %d, want 1 / %d", starts[0].Turn, starts[0].MaxTurns, DefaultMaxTurns)
	}
}

// TestUsageAbsentWhenProviderReportsNone: a provider that reports no usage
// fires a plain message_end — the meter must not invent numbers.
func TestUsageAbsentWhenProviderReportsNone(t *testing.T) {
	a := NewAgent(AgentConfig{Provider: "mock", Model: "test-model"})
	a.Provider = &mockProvider{responses: textTurn()}

	events := make(chan AgentEvent, 32)
	a.Subscribe(func(ev AgentEvent) { events <- ev }, false)

	if err := a.Prompt("hi", nil); err != nil {
		t.Fatal(err)
	}
	a.WaitForIdle()

	deadline := time.After(2 * time.Second)
	sawMessageEnd := false
	for {
		select {
		case ev := <-events:
			if ev.Type == AgentEventMessageEnd {
				sawMessageEnd = true
				if ev.Usage != nil {
					t.Fatalf("usage invented for a provider that reported none: %+v", ev.Usage)
				}
			}
		case <-deadline:
			if !sawMessageEnd {
				t.Fatal("never saw a message_end event — the assertion checked nothing")
			}
			return
		}
	}
}
