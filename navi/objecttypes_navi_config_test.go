package navi

import (
	"testing"

	"github.com/flintwillow-software/opennavi/object"
	"github.com/flintwillow-software/opennavi/portal"
	"github.com/flintwillow-software/opennavi/principal"
	"github.com/flintwillow-software/opennavi/thought"
)

// TestNaviConfigTypeIsExposedReadOnly pins NAVI-705: the navi exposes a
// read-only `navi_config` singleton on its object surface, so a portal (the
// TUI settings page) can show the effective config through the same surface it
// reads everything else through — no private data path.
func TestNaviConfigTypeIsExposedReadOnly(t *testing.T) {
	n := New("cfgtest", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")),
		WithThoughtBudget(8000), WithMaxTurns(16),
		WithQueueConfig(thought.Config{MaxConcurrent: 3, PrioritySlots: 1, ForegroundSlots: 1}))

	types, err := n.objects.Types()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ty := range types {
		if ty.Name != TypeNaviConfig {
			continue
		}
		found = true
		if len(ty.Actions) != 0 {
			t.Error("navi_config must declare no actions — it is a read-only report")
		}
		for _, f := range ty.Fields {
			if !f.ReadOnly {
				// Every field must be ReadOnly: the config is a report, never
				// a write surface.
				t.Errorf("field %q is not ReadOnly", f.Name)
			}
		}
	}
	if !found {
		t.Fatal("navi_config type is not exposed on the surface")
	}

	objs, _, err := n.objects.List(TypeNaviConfig, object.Query{})
	if err != nil {
		t.Fatalf("List(navi_config): %v", err)
	}
	if len(objs) != 1 {
		t.Fatalf("navi_config List returned %d rows, want the one singleton", len(objs))
	}
	got := objs[0].Fields
	if got["name"] != "cfgtest" {
		t.Errorf("name = %v, want cfgtest", got["name"])
	}
	if got["context_budget"] != 8000 {
		t.Errorf("context_budget = %v, want 8000", got["context_budget"])
	}
	if got["max_turns"] != 16 {
		t.Errorf("max_turns = %v, want 16", got["max_turns"])
	}
	// The queue's config is the resolved one the queue was built with.
	cfg := n.Thoughts.Config()
	if got["max_concurrent"] != cfg.MaxConcurrent {
		t.Errorf("max_concurrent = %v, want %d", got["max_concurrent"], cfg.MaxConcurrent)
	}
	if cfg.SlotExhaustion == "" || got["slot_exhaustion"] != string(cfg.SlotExhaustion) {
		t.Errorf("slot_exhaustion = %v, want %q", got["slot_exhaustion"], cfg.SlotExhaustion)
	}

	// Get by the singleton id, and not-found for anything else.
	one, err := n.objects.Get(TypeNaviConfig, "config")
	if err != nil {
		t.Fatalf("Get(navi_config, config): %v", err)
	}
	if one.ID != "config" {
		t.Errorf("singleton id = %q, want config", one.ID)
	}
	if _, err := n.objects.Get(TypeNaviConfig, "nope"); err == nil {
		t.Error("Get with an unknown id should be not-found")
	}
}

// TestNaviConfigDefaults: a navi that set no budget/turns still reports the
// effective values the run loop uses (the agent default turn cap), rather
// than zero, which would read as "no limit".
func TestNaviConfigDefaults(t *testing.T) {
	n := New("defaults", WithPlanCloseCheck(false),
		WithObjectAuthorizer(portal.AllowAll(), principal.MustParse("service:test")))
	objs, _, err := n.objects.List(TypeNaviConfig, object.Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1 {
		t.Fatalf("got %d rows, want 1", len(objs))
	}
	if got := objs[0].Fields["max_turns"]; got != 32 {
		t.Errorf("max_turns = %v, want the effective agent default 32", got)
	}
}
