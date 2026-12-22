package tui

import (
	"testing"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
)

// TestSignalEventsDoNotOverwriteTheBadge pins NAVI-709's event-signal kind
// impact on the TUI: dependents_blocked (and graph_changed / persist_failed)
// are signals, not lifecycle statuses — they must not overwrite the row's
// badge with their own kind name or land a system chat line. A pause sets the
// badge to paused; the dependents_blocked that follows it must leave it alone.
func TestSignalEventsDoNotOverwriteTheBadge(t *testing.T) {
	m := &tuiModel{
		theme:  newThemeFor(false),
		badges: make(map[string]badge),
		items:  map[string]object.Object{},
	}
	// A park sets the paused badge, as the queue's paused event does.
	m.queueEvent(portal.Event{Category: portal.CategoryQueue, Kind: "paused", ThoughtID: "t1", Detail: "deliberate"})
	if got := m.badges["t1"].status; got != "paused" {
		t.Fatalf("badge after paused = %q, want paused", got)
	}
	// The stuck-chain signal follows: it names no new status.
	m.queueEvent(portal.Event{Category: portal.CategoryQueue, Kind: "dependents_blocked", ThoughtID: "t1", Detail: "child"})
	if got := m.badges["t1"].status; got != "paused" {
		t.Errorf("badge after dependents_blocked = %q, want paused (the signal must not overwrite the status)", got)
	}
	for _, kind := range []string{"graph_changed", "persist_failed"} {
		m.queueEvent(portal.Event{Category: portal.CategoryQueue, Kind: kind, ThoughtID: "t1"})
		if got := m.badges["t1"].status; got != "paused" {
			t.Errorf("badge after %s = %q, want paused", kind, got)
		}
	}
}
