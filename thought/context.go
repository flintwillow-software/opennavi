package thought

import "context"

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
