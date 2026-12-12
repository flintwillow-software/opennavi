package navi

import (
	"testing"

	"github.com/flintwillow-software/opennavi/principal"
)

// TestMemoryToolsInCeiling pins that WithShortTermMemory() puts the memory
// tool names in the ceiling, so a role CAN grant them at declaration time
// even though the tools are assembled later (NAVI-656).
func TestMemoryToolsInCeiling(t *testing.T) {
	n := New("test", WithShortTermMemory())

	caps := []Capability{Call("stm_write"), Call("ltm_search")}
	role, err := NewRole("tester",
		TrustPolicy{Principals: []principal.Ref{principal.MustParse("service:test")}},
		CapabilitySet{Allow: Allows(caps...)})
	if err != nil {
		t.Fatalf("NewRole: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("Roles.Add: %v", err)
	}

	// Validate compiles the policy — this is where the ceiling check happens.
	if err := n.Validate(); err != nil {
		t.Fatalf("Validate with memory grants: %v", err)
	}

	policy := n.Policy()
	if policy == nil {
		t.Fatal("no policy after Validate")
	}

	who := principal.MustParse("service:test")
	p, err := NewResolvedPrincipal(who, nil, nil)
	if err != nil {
		t.Fatalf("NewResolvedPrincipal: %v", err)
	}

	for _, name := range []string{"stm_write", "ltm_search"} {
		d := policy.Decide(AccessRequest{Principal: p, Capability: Call(name)})
		if !d.Allowed {
			t.Errorf("policy refused call:%s — ceiling missing it: %s", name, d.Reason)
		}
	}
}

// TestMemoryToolsNotInCeilingWithoutDeclaration confirms that WITHOUT
// WithShortTermMemory(), granting call:stm_write fails validation (the tool
// doesn't exist and the ceiling shouldn't include it).
func TestMemoryToolsNotInCeilingWithoutDeclaration(t *testing.T) {
	n := New("test") // no WithShortTermMemory

	caps := []Capability{Call("stm_write")}
	role, err := NewRole("tester",
		TrustPolicy{Principals: []principal.Ref{principal.MustParse("service:test")}},
		CapabilitySet{Allow: Allows(caps...)})
	if err != nil {
		t.Fatalf("NewRole: %v", err)
	}
	if err := n.Roles.Add(role); err != nil {
		t.Fatalf("Roles.Add: %v", err)
	}

	err = n.Validate()
	if err == nil {
		t.Fatal("expected Validate to fail when granting a tool outside the ceiling")
	}
}
