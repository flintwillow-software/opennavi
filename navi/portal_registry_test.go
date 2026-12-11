package navi

import (
	"testing"

	"github.com/flintwillow-software/opennavi/portal"
)

func TestPortalRegistryRegister(t *testing.T) {
	r := newPortalRegistry()
	r.Register(portal.Def{Name: "tui", Description: "Terminal UI"})
	r.Register(portal.Def{Name: "web", Description: "Web portal", DefaultPort: 3000})

	if r.Len() != 2 {
		t.Fatalf("expected 2 portals, got %d", r.Len())
	}

	names := r.Names()
	if names[0] != "tui" || names[1] != "web" {
		t.Errorf("unexpected names order: %v", names)
	}
}

func TestPortalRegistryGet(t *testing.T) {
	r := newPortalRegistry()
	r.Register(portal.Def{Name: "tui", Description: "Terminal UI", DefaultPort: 8090})

	def, ok := r.Get("tui")
	if !ok {
		t.Fatal("expected to find tui")
	}
	if def.Name != "tui" {
		t.Errorf("got name %q, want tui", def.Name)
	}
	if def.Description != "Terminal UI" {
		t.Errorf("got description %q", def.Description)
	}
	if def.DefaultPort != 8090 {
		t.Errorf("got port %d, want 8090", def.DefaultPort)
	}

	_, ok = r.Get("nonexistent")
	if ok {
		t.Error("expected not found for nonexistent")
	}
}

func TestPortalRegistryDuplicatePanics(t *testing.T) {
	r := newPortalRegistry()
	r.Register(portal.Def{Name: "tui", Description: "first"})

	defer func() {
		recover()
	}()
	r.Register(portal.Def{Name: "tui", Description: "duplicate"})
	t.Error("expected panic on duplicate name")
}

func TestPortalRegistryEmptyNamePanics(t *testing.T) {
	r := newPortalRegistry()

	defer func() {
		recover()
	}()
	r.Register(portal.Def{Name: "", Description: "no name"})
	t.Error("expected panic on empty name")
}

func TestPortalRegistryFreeze(t *testing.T) {
	r := newPortalRegistry()
	r.Register(portal.Def{Name: "tui", Description: "Terminal UI"})
	r.freeze()

	// After freeze, Register should panic.
	defer func() {
		recover()
	}()
	r.Register(portal.Def{Name: "new", Description: "after freeze"})
	t.Error("expected panic after freeze")
}

func TestPortalRegistryAllCopies(t *testing.T) {
	r := newPortalRegistry()
	r.Register(portal.Def{Name: "a", Description: "A"})
	r.Register(portal.Def{Name: "b", Description: "B"})

	all := r.All()
	if len(all) != 2 {
		t.Fatalf("expected 2, got %d", len(all))
	}
	// Mutating the returned slice should not affect the registry.
	all[0].Name = "mutated"
	orig, _ := r.Get("a")
	if orig.Name == "mutated" {
		t.Error("All() did not return a copy")
	}
}
