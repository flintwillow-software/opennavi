package main

import (
	"testing"

	"github.com/flintwillow-software/opennavi/internal/config"
	"github.com/flintwillow-software/opennavi/thought"
)

// TestQueueConfigMapsForegroundSlots pins NAVI-666: the reference binary's
// queueConfig reads foreground_slots from the runtime config's thought_queue
// block, alongside max_concurrent and priority_slots, and the mapped config is
// accepted by thought.NewQueue.
func TestQueueConfigMapsForegroundSlots(t *testing.T) {
	rc := config.RuntimeConfig{ThoughtQueue: &config.ThoughtQueueConfig{
		MaxConcurrent:   4,
		PrioritySlots:   1,
		ForegroundSlots: 2,
	}}
	cfg := queueConfig(rc, false)
	if cfg.MaxConcurrent != 4 || cfg.PrioritySlots != 1 || cfg.ForegroundSlots != 2 {
		t.Fatalf("queueConfig = %+v, want max 4 / priority 1 / foreground 2", cfg)
	}
	q, err := thought.NewQueue(cfg, thought.NewMemoryStore())
	if err != nil {
		t.Fatalf("mapped config rejected: %v", err)
	}
	slots := q.Slots()
	if len(slots) != 4 {
		t.Fatalf("slots = %d, want 4", len(slots))
	}
	fg := 0
	for _, s := range slots {
		if s.Foreground {
			fg++
		}
	}
	if fg != 2 {
		t.Fatalf("foreground slots = %d, want 2", fg)
	}
}

// TestQueueConfigForegroundRunPrecedence: an interactive run defaults to one
// foreground slot when the runtime config names none, and an explicit
// foreground_slots wins over that default (with priority_slots clamped so the
// reservation sum stays within max_concurrent).
func TestQueueConfigForegroundRunPrecedence(t *testing.T) {
	cfg := queueConfig(config.RuntimeConfig{}, true)
	if cfg.ForegroundSlots != 1 || cfg.MaxConcurrent < 2 {
		t.Fatalf("foreground run default = %+v, want ForegroundSlots 1 and max >= 2", cfg)
	}
	rc := config.RuntimeConfig{ThoughtQueue: &config.ThoughtQueueConfig{
		MaxConcurrent:   3,
		PrioritySlots:   2,
		ForegroundSlots: 2,
	}}
	cfg = queueConfig(rc, true)
	if cfg.ForegroundSlots != 2 || cfg.PrioritySlots != 1 || cfg.MaxConcurrent != 3 {
		t.Fatalf("queueConfig = %+v, want foreground 2 / priority 1 / max 3", cfg)
	}
	if _, err := thought.NewQueue(cfg, thought.NewMemoryStore()); err != nil {
		t.Fatalf("mapped foreground config rejected: %v", err)
	}
}
