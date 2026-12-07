// Package api is Middlebird's transport-neutral API: every operation a client can
// call, declared once.
//
// An Operation names itself, its HTTP route, its effect, the scopes that
// allow it, its typed input and output (with JSON Schemas inferred from the
// Go types) and a handler that knows nothing about transports. The gateway
// exposes each operation twice from that one declaration: as an MCP tool
// (the operation name is the tool name) and as a REST endpoint under /v1
// (the operation name is the OpenAPI operationId). Both transports call
// operations through the same Invoker, which checks scopes, validates input,
// classifies errors and writes the audit log, so they cannot drift apart.
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// Effect says what calling an operation does. MCP clients see it as tool
// annotations; the HTTP API checks that read operations use GET.
type Effect struct {
	// ReadOnly operations change nothing.
	ReadOnly bool
	// Destructive operations overwrite or remove existing data.
	Destructive bool
	// Idempotent operations can be repeated with the same input safely.
	Idempotent bool
	// OpenWorld operations contact an outside service.
	OpenWorld bool
}

// Read is the effect of an operation that only reads. openWorld is true
// when it contacts an outside service.
func Read(openWorld bool) Effect {
	return Effect{ReadOnly: true, Idempotent: true, OpenWorld: openWorld}
}

// Write is the effect of an operation that changes data at an outside
// service.
func Write(destructive, idempotent bool) Effect {
	return Effect{Destructive: destructive, Idempotent: idempotent, OpenWorld: true}
}

// WriteLocal is the effect of an operation that changes only Middlebird's own
// data, never an outside service.
func WriteLocal(destructive, idempotent bool) Effect {
	return Effect{Destructive: destructive, Idempotent: idempotent}
}

// Spec declares an operation.
type Spec struct {
	// Name is <connector>_<verb>, e.g. todo_list_tasks: the MCP tool name
	// and the OpenAPI operationId.
	Name string
	// Route is the HTTP method and path, e.g. "GET /v1/todo/tasks/{task_id}".
	// Path wildcards name input fields. GET and DELETE take the other input
	// fields from the query string, POST and PATCH from a JSON body.
	Route string
	// Title is a short human-readable name.
	Title string
	// Description tells a model or a developer when and how to call it.
	Description string
	Effect      Effect
	// Scope is the token scope that allows the operation; AnyOf are
	// alternatives that also allow it (see WithAnyOf).
	Scope string
	AnyOf []string
	// Input and Output override the schemas inferred from the handler's
	// types; build them with Schema to add enums, bounds and defaults.
	Input, Output *jsonschema.Schema
	// NoAgent keeps the operation from Middlebird's agents' tools: it runs an
	// agent (a nested model run) or answers one (an agent approving its
	// own held calls), administers Middlebird itself (devices, pairing, the
	// agents' own settings), or only tests the connection.
	NoAgent bool
}

// Handler implements an operation. text is an optional plain-text
// rendering of out for chat clients (MCP's text content); when it is empty
// they get out as JSON. The HTTP API returns only out.
type Handler[In, Out any] func(ctx context.Context, in In) (out Out, text string, err error)

// Operation is a declared operation bound to its handler.
type Operation struct {
	Spec
	in, out *jsonschema.Resolved
	// OutType is the Go type of the output, which names the output's object
	// schemas in the OpenAPI document.
	OutType reflect.Type
	call    func(ctx context.Context, args json.RawMessage) (out any, text string, err error)
}

// New binds h to s. Input and output schemas default to the ones inferred
// from In and Out (use `jsonschema:"..."` struct tags to describe every
// field). Slices in Out are declared as non-null arrays: handlers must
// return empty slices rather than nil, which output validation enforces.
// It panics on a schema that cannot be resolved, a programming error
// caught by tests.
func New[In, Out any](s Spec, h Handler[In, Out]) Operation {
	s.Description = strings.TrimSpace(s.Description) // descriptions are built from sentences ending in a space
	if s.Input == nil {
		s.Input = Schema[In](nil)
	}
	if s.Output == nil {
		s.Output = Schema[Out](nonNullArrays)
	}
	op := Operation{Spec: s, in: resolve(s.Name, s.Input), out: resolve(s.Name, s.Output), OutType: reflect.TypeFor[Out]()}
	op.call = func(ctx context.Context, args json.RawMessage) (any, string, error) {
		var in In
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, "", Invalid("%v", err)
		}
		out, text, err := h(ctx, in)
		return out, text, err
	}
	return op
}

func resolve(name string, s *jsonschema.Schema) *jsonschema.Resolved {
	r, err := s.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		panic(fmt.Sprintf("operation %s: %v", name, err))
	}
	return r
}

// WithAnyOf lets callers that hold any of scopes call the operation, in
// addition to those holding its own Scope. Operations that span several
// connectors use it and filter their results with CallerAllows.
func (o Operation) WithAnyOf(scopes ...string) Operation {
	o.AnyOf = append(slices.Clone(o.AnyOf), scopes...)
	return o
}

// EffectName is the effect in one word, as the OpenAPI document's
// x-effect states it: read, write or destructive.
func (o Operation) EffectName() string {
	switch {
	case o.Effect.ReadOnly:
		return "read"
	case o.Effect.Destructive:
		return "destructive"
	}
	return "write"
}

// Method is the HTTP method of the operation's route.
func (o Operation) Method() string {
	m, _, _ := strings.Cut(o.Route, " ")
	return m
}

// Path is the HTTP path of the operation's route, with {wildcards}.
func (o Operation) Path() string {
	_, p, _ := strings.Cut(o.Route, " ")
	return p
}

// PathParams are the wildcard names in the operation's path, in order.
func (o Operation) PathParams() []string {
	var names []string
	for _, seg := range strings.Split(o.Path(), "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			names = append(names, strings.TrimSuffix(seg[1:], "}"))
		}
	}
	return names
}

// Allows reports whether c may call the operation.
func (o Operation) Allows(c Caller) bool { return c.AllowsAny(o.Scope, o.AnyOf) }

// Schema infers the JSON Schema of T and lets refine add what struct tags
// cannot express: enums, bounds, formats, examples. Assign the result to
// Spec.Input or Spec.Output. It panics if T cannot be represented, which is
// a programming error caught by tests.
func Schema[T any](refine func(s *jsonschema.Schema)) *jsonschema.Schema {
	rt := reflect.TypeFor[T]()
	if rt.Kind() == reflect.Pointer {
		rt = rt.Elem()
	}
	s, err := jsonschema.ForType(rt, &jsonschema.ForOptions{TypeSchemas: rawSchemas})
	if err != nil {
		panic(fmt.Sprintf("schema for %v: %v", rt, err))
	}
	if refine != nil {
		refine(s)
	}
	return s
}

// rawSchemas makes embedded JSON (json.RawMessage) any value and bytes a
// base64 string, as encoding/json writes them, not the arrays of bytes
// their Go types suggest.
var rawSchemas = map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[json.RawMessage](): {},
	reflect.TypeFor[[]byte]():          {Type: "string", ContentEncoding: "base64"},
}

// nonNullArrays rewrites the inferred ["null","array"] type of Go slices to
// plain "array", recursively.
func nonNullArrays(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if len(s.Types) == 2 && slices.Contains(s.Types, "null") && slices.Contains(s.Types, "array") {
		s.Types, s.Type = nil, "array"
	}
	for _, p := range s.Properties {
		nonNullArrays(p)
	}
	nonNullArrays(s.Items)
}
