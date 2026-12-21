package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/flintwillow-software/opennavi/portal"
)

// publishUsage pushes one agent usage/turn event onto the model's feed. The
// event carries the next sequence number, as the mailbox would assign it.
func publishUsage(m *tuiModel, id, kind string, usage *portal.Usage, budget, turn, maxTurns int) {
	next := m.cursor + 1
	ev := portal.Event{
		Seq:           next,
		Category:      portal.CategoryAgent,
		Kind:          kind,
		ThoughtID:     id,
		Usage:         usage,
		ContextBudget: budget,
		Turn:          turn,
		MaxTurns:      maxTurns,
		At:            time.Now().UTC(),
	}
	_, _ = m.Update(feedMsg{evs: []portal.Event{ev}, next: next})
}

// TestUsageMeterRendersOnCurrentAndLive pins NAVI-703: the context and turn
// meters render as a percentage and a bar on BOTH conversation views — the
// `current` tab and the single-thought (live) view.
func TestUsageMeterRendersOnCurrentAndLive(t *testing.T) {
	m, _, _ := runningModel(t)

	// context: 420 of 1000 = 42%, turns: 3 of 32 = 9%.
	publishUsage(m, "r1", "turn_start", nil, 0, 3, 32)
	publishUsage(m, "r1", "message_end", &portal.Usage{InputTokens: 420, OutputTokens: 17}, 1000, 0, 0)

	view := m.View()
	if !strings.Contains(view, "ctx 42%") {
		t.Errorf("context meter missing on current:\n%s", view)
	}
	if !strings.Contains(view, "42% ████░░░░░░") {
		t.Errorf("context bar not 42%% filled (want 4/10 cells):\n%s", view)
	}
	if !strings.Contains(view, "turn 9%") {
		t.Errorf("turn meter missing on current:\n%s", view)
	}
	if !strings.Contains(view, "turn 9% ░░░░░░░░░░") {
		t.Errorf("turn bar not 9%% filled (want 0/10 cells):\n%s", view)
	}

	// The single-thought (live) view shares the same meter.
	m.mode = ModeLive
	m.liveID = "r1"
	liveView := m.View()
	if !strings.Contains(liveView, "ctx 42%") || !strings.Contains(liveView, "turn 9%") {
		t.Errorf("usage meter missing on the live view:\n%s", liveView)
	}
}

// TestUsageMeterNoBudgetShowsCountOnly: with no declared context budget (0)
// and before the first turn, the meter shows what is known rather than a
// made-up denominator.
func TestUsageMeterNoBudgetShowsCountOnly(t *testing.T) {
	m, _, _ := runningModel(t)
	publishUsage(m, "r1", "message_end", &portal.Usage{InputTokens: 1234}, 0, 0, 0)

	view := m.View()
	if !strings.Contains(view, "ctx 1234 tokens") {
		t.Errorf("count-only context reading missing (no percentage without a budget):\n%s", view)
	}
	if strings.Contains(view, "ctx 0%") {
		t.Errorf("a zero budget rendered as a percentage:\n%s", view)
	}
}

// TestUsageMeterEmptyUntilStreamReports: an untouched model shows no meter —
// the header stays empty for a thought the stream has said nothing about.
func TestUsageMeterEmptyUntilStreamReports(t *testing.T) {
	m, _, _ := runningModel(t)
	if got := m.usageMeter("r1"); got != "" {
		t.Errorf("meter before any usage reported = %q, want empty", got)
	}
}
