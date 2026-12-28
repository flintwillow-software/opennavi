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

// OpKind is a declared operation's SHAPE (ADR 0063, amending ADR 0032 open
// question 6 decision 1). It is part of the declaration, so a consumer learns
// from the handshake's welcome which operations stream BEFORE it calls one,
// and adding a stream operation is a declaration rather than a new wire
// contract. A consumer never guesses an operation's shape from the frames it
// receives.
type OpKind string

const (
	// OpKindResponse is a request/response operation: one call, one answer.
	// The empty OpKind means this, so every declaration written before
	// streaming existed keeps its meaning unchanged.
	OpKindResponse OpKind = "response"
	// OpKindStream is a subscription: one call answered by a sequence of
	// chunk frames terminated by an end frame (ADR 0063 decisions 1 and 3).
	OpKindStream OpKind = "stream"
)

// Operation is one declared operation: a name and the tool.Def that describes
// it. The Def is the SAME descriptor a navi tool uses (ADR 0032 decision 1),
// so an operation's argument schema and result format are the ones a consumer
// already knows how to bind — there is one schema, not two.
type Operation struct {
	// Name is the operation name within the service (`issue_read`). It is
	// what a Call names.
	Name string `json:"name"`
	// Kind is the operation's declared shape (ADR 0063 decision 1). Empty and
	// OpKindResponse are request/response — one call, one result frame, and
	// nothing else; OpKindStream declares a subscription answered by chunk
	// frames terminated by an end frame. The declared kind is what decides the
	// dispatch, so a non-streaming operation cannot emit chunks: there is no
	// frame path to one for it.
	Kind OpKind `json:"kind,omitempty"`
	// Def is the operation's descriptor. Its Name is the fully-qualified
	// tool name a consumer registers (`<service>_<op>`); its InputSchema is
	// the argument schema the service validates against.
	Def tool.Def `json:"def"`
}

// Streams reports whether the operation is declared a stream (ADR 0063
// decision 1). A declared stream is a subscription; anything else — including
// an empty kind — is request/response and nothing else.
func (o Operation) Streams() bool { return o.Kind == OpKindStream }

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
		switch op.Kind {
		case "", OpKindResponse, OpKindStream:
		default:
			// The declaration IS the contract (ADR 0032 decision 1), so an
			// unknown kind is a configuration error, refused at composition
			// rather than guessed at dispatch.
			return fmt.Errorf("service %q: operation %q declares an unknown kind %q", d.Name, name, op.Kind)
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
