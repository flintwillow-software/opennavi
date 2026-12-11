package navi

import (
	"fmt"
	"sync"

	"github.com/flintwillow-software/opennavi/portal"
)

// PortalRegistry holds the compile-time portal declarations a navi offers. It
// is populated during composition (alongside tools, connectors, etc.) and
// enumerated by the CLI layer to present available portals without starting
// any runtime instance.
//
// Usage in a navi's composition:
//
//	n.Portals.Register(portal.Def{
//	    Name:        "tui",
//	    Description: "Terminal UI portal",
//	})
type PortalRegistry struct {
	mu     sync.RWMutex
	defs   []portal.Def
	index  map[string]int // name → defs index
	frozen bool
}

func newPortalRegistry() *PortalRegistry {
	return &PortalRegistry{index: make(map[string]int)}
}

// Register declares a portal definition. It panics on duplicate name or empty
// name — these are composition bugs, not runtime conditions.
func (r *PortalRegistry) Register(def portal.Def) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen {
		panic("portal registry frozen after Run")
	}
	if def.Name == "" {
		panic("portal declaration requires a name")
	}
	if _, exists := r.index[def.Name]; exists {
		panic(fmt.Sprintf("duplicate portal declaration %q", def.Name))
	}
	r.index[def.Name] = len(r.defs)
	r.defs = append(r.defs, def)
}

// All returns all declared portal definitions in declaration order.
func (r *PortalRegistry) All() []portal.Def {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]portal.Def, len(r.defs))
	copy(out, r.defs)
	return out
}

// Get returns the portal definition with the given name, or false if not found.
func (r *PortalRegistry) Get(name string) (portal.Def, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	i, ok := r.index[name]
	if !ok {
		return portal.Def{}, false
	}
	return r.defs[i], true
}

// Len returns the number of declared portals.
func (r *PortalRegistry) Len() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.defs)
}

// Names returns all declared portal names in declaration order.
func (r *PortalRegistry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, len(r.defs))
	for i, d := range r.defs {
		names[i] = d.Name
	}
	return names
}

func (r *PortalRegistry) freeze() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.frozen = true
}
