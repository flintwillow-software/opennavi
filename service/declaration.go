package service

import (
	"fmt"
	"strings"

	"github.com/flintwillow-software/opennavi/tool"
)

// Declaration is what a service publishes about itself (ADR 0032 decision 1,
// decision 7): the service name, its version, and the operations it serves.
// It is DATA — a consumer reads it to map operations to tools, and a
// rendezvous record republishes it — so adding an operation is a declaration,
// not a wire change.
type Declaration struct {
	// Name is the service name (`github`, `sruth`), unique per provider. It
	// is the namespace a consumer's tools are named under.
	Name string `json:"name"`
	// Version is the service's own version string (semver by convention). It
	// is advisory to a consumer: the wire is versioned by ProtocolID.
	Version string `json:"version,omitempty"`
	// Operations are the service's operations, each carrying the tool.Def a
	// consumer maps 1:1 to a tool.
	Operations []Operation `json:"operations"`
}

// Operation is one declared operation: a name and the tool.Def that describes
// it. The Def is the SAME descriptor a navi tool uses (ADR 0032 decision 1),
// so an operation's argument schema and result format are the ones a consumer
// already knows how to bind — there is one schema, not two.
type Operation struct {
	// Name is the operation name within the service (`issue_read`). It is
	// what a Call names.
	Name string `json:"name"`
	// Def is the operation's descriptor. Its Name is the fully-qualified
	// tool name a consumer registers (`<service>_<op>`); its InputSchema is
	// the argument schema the service validates against.
	Def tool.Def `json:"def"`
}

// Validate reports whether the declaration can be served. It is the
// composition-time check: a service that declares an unnamed operation, a
// duplicate name, or an operation with no argument schema fails here rather
// than at the first call (ADR 0032 decision 1 — the declaration IS the
// contract, so a malformed one is a configuration error).
func (d Declaration) Validate() error {
	if strings.TrimSpace(d.Name) == "" {
		return fmt.Errorf("service: declaration needs a name")
	}
	if len(d.Operations) == 0 {
		return fmt.Errorf("service %q: declaration needs at least one operation", d.Name)
	}
	seen := make(map[string]struct{}, len(d.Operations))
	for i, op := range d.Operations {
		name := strings.TrimSpace(op.Name)
		if name == "" {
			return fmt.Errorf("service %q: operation %d has no name", d.Name, i)
		}
		if _, dup := seen[name]; dup {
			return fmt.Errorf("service %q: operation %q is declared twice", d.Name, name)
		}
		seen[name] = struct{}{}
		if len(op.Def.InputSchema.Raw()) == 0 {
			return fmt.Errorf("service %q: operation %q must declare an input schema", d.Name, name)
		}
	}
	return nil
}

// Operation returns the declared operation with the given name, and whether it
// exists. A Call for an unknown operation is refused by the serving core rather
// than handed to a backend.
func (d Declaration) Operation(name string) (Operation, bool) {
	for _, op := range d.Operations {
		if op.Name == name {
			return op, true
		}
	}
	return Operation{}, false
}

// ServiceName returns the declaration's name, trimmed.
func (d Declaration) ServiceName() string { return strings.TrimSpace(d.Name) }
