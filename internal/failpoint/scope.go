package failpoint

import "context"

type scopeKey struct{}

// WithScope returns a context whose failpoints match rules for scope as well as global rules.
// testcluster scopes each service instance by its id, so one node can be crashed among three.
func WithScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope)
}

// Scope returns the context's scope, or "".
func Scope(ctx context.Context) string {
	s, _ := ctx.Value(scopeKey{}).(string)
	return s
}
