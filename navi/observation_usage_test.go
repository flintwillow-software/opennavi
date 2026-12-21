package navi

import (
	"testing"

	"github.com/flintwillow-software/opennavi/internal/agent"
)

// TestAgentObservationCarriesUsage pins NAVI-703's navi half: an agent event
// with token usage and turn accounting reaches the observation stream as
// structured fields, not baked into Detail. That is what lets the TUI render a
// context/turn meter without parsing a human string.
func TestAgentObservationCarriesUsage(t *testing.T) {
	ev := agentObservation("t1", agent.AgentEvent{
		Type:          agent.AgentEventMessageEnd,
		Usage:         &agent.Usage{InputTokens: 420, OutputTokens: 17},
		ContextBudget: 1000,
		Turn:          3,
		MaxTurns:      32,
	})
	if ev.Usage == nil {
		t.Fatal("observation carries no usage")
	}
	if ev.Usage.InputTokens != 420 || ev.Usage.OutputTokens != 17 {
		t.Errorf("usage = %+v, want input 420 output 17", *ev.Usage)
	}
	if ev.ContextBudget != 1000 {
		t.Errorf("context budget = %d, want 1000", ev.ContextBudget)
	}
	if ev.Turn != 3 || ev.MaxTurns != 32 {
		t.Errorf("turn = %d / max %d, want 3 / 32", ev.Turn, ev.MaxTurns)
	}
}

// TestAgentObservationWithoutUsage: an event with no usage carries none —
// the stream never invents numbers.
func TestAgentObservationWithoutUsage(t *testing.T) {
	ev := agentObservation("t1", agent.AgentEvent{
		Type:    agent.AgentEventContentDelta,
		Message: &agent.AgentMessage{Role: agent.RoleAssistant, Content: "hi"},
	})
	if ev.Usage != nil {
		t.Errorf("usage invented: %+v", *ev.Usage)
	}
	if ev.Turn != 0 || ev.MaxTurns != 0 {
		t.Errorf("turn accounting invented: %d / %d", ev.Turn, ev.MaxTurns)
	}
}
