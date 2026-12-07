package api

import (
	"context"
	"slices"

	"github.com/jannosiilbek/Middlebird/internal/auth"
)

// Caller is who calls an operation: a client token by name and scopes, or
// a trusted in-process caller (tests, docs), which is allowed everything.
type Caller struct {
	Name    string
	Scopes  []string
	Trusted bool
}

// Local is the trusted in-process caller.
var Local = Caller{Name: "local", Trusted: true}

// Allows reports whether c holds scope.
func (c Caller) Allows(scope string) bool { return c.Trusted || auth.Allows(c.Scopes, scope) }

// AllowsAny reports whether c holds scope or any of its alternatives anyOf.
func (c Caller) AllowsAny(scope string, anyOf []string) bool {
	return c.Allows(scope) || slices.ContainsFunc(anyOf, c.Allows)
}

type callerKey struct{}

// WithCaller records c in ctx for handlers (see CallerAllows). The Invoker
// calls it before every handler.
func WithCaller(ctx context.Context, c Caller) context.Context {
	c.Scopes = slices.Clone(c.Scopes)
	return context.WithValue(ctx, callerKey{}, c)
}

// CallerOf is the caller of the current operation; without caller
// information (direct calls in tests) it is Local.
func CallerOf(ctx context.Context) Caller {
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		return c
	}
	return Local
}

// CallerAllows reports whether the caller of the current operation holds
// scope. Without caller information (direct calls in tests) it allows
// everything, like a trusted caller.
func CallerAllows(ctx context.Context, scope string) bool { return CallerOf(ctx).Allows(scope) }
