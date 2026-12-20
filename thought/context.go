package thought

import (
	"context"

	"github.com/flintwillow-software/opennavi/principal"
)

// ctxThoughtID is the private key for storing the current thought's ID in a
// context. It is set by the runner before tool execution and read by tools
// that need to know which thought is calling them (e.g., thoughts_create adds
// an implicit dependency on the creator).
type ctxThoughtID struct{}

// WithThoughtID returns a context carrying the given thought ID, so a tool
// handler can identify its caller.
func WithThoughtID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxThoughtID{}, id)
}

// ThoughtIDFromContext returns the thought ID stored in ctx, or "" if none.
func ThoughtIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(ctxThoughtID{}).(string); ok {
		return id
	}
	return ""
}

// ctxOrigin is the private key for the acting subject (ADR 0053 decision 2):
// the principal a thought's memory calls act as, resolved once per thought by
// the runtime from the thought's recorded Origin or the navi's own service
// principal for system-originated work.
type ctxOrigin struct{}

// WithOrigin returns a context carrying the given acting subject, so a tool
// handler can read the principal its thought's memory calls are for without a
// tool-schema argument naming a principal (ADR 0053 decision 2).
func WithOrigin(ctx context.Context, subject principal.Ref) context.Context {
	return context.WithValue(ctx, ctxOrigin{}, subject)
}

// SubjectFromContext returns the acting subject stored in ctx, or the zero Ref
// when none was resolved. The zero Ref fails closed at the memory boundary
// (ADR 0053 decision 3).
func SubjectFromContext(ctx context.Context) principal.Ref {
	if ref, ok := ctx.Value(ctxOrigin{}).(principal.Ref); ok {
		return ref
	}
	return principal.Ref{}
}
