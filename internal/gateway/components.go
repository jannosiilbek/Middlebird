package gateway

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"
)

// components names the object schemas of operation outputs after their Go
// types, so the OpenAPI document declares Message, TaskInfo or
// ConversationItem once under components.schemas and refers to it wherever
// it appears; code generated from the document gets one type per Go type.
// MCP tools keep their schemas inline, as MCP clients expect.
type components struct {
	names   map[reflect.Type]string
	schemas map[string]map[string]any
}

// newComponents picks a name for every Middlebird struct type reachable from
// outs: the type's own name, prefixed with its package's name where two
// packages declare the same one.
func newComponents(outs []reflect.Type) *components {
	byName := map[string][]reflect.Type{}
	seen := map[reflect.Type]bool{}
	var visit func(t reflect.Type)
	visit = func(t reflect.Type) {
		t = deref(t)
		switch t.Kind() {
		case reflect.Slice, reflect.Array, reflect.Map:
			visit(t.Elem())
		case reflect.Struct:
			if seen[t] {
				return
			}
			seen[t] = true
			if named(t) {
				byName[t.Name()] = append(byName[t.Name()], t)
			}
			for _, f := range jsonFields(t) {
				visit(f.Type)
			}
		}
	}
	for _, t := range outs {
		visit(t)
	}
	c := &components{names: map[reflect.Type]string{}, schemas: map[string]map[string]any{}}
	for name, ts := range byName {
		for _, t := range ts {
			if len(ts) == 1 {
				c.names[t] = name
				continue
			}
			c.names[t] = exported(pkgName(t)) + name
		}
	}
	return c
}

// ref rewrites schema m of a value of type t: object schemas of named types
// move to the components and are replaced by a $ref (keeping the field's
// own description beside it). A type whose schema differs where it is used
// (an operation refined it) stays inline there.
func (c *components) ref(t reflect.Type, m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	t = deref(t)
	switch t.Kind() {
	case reflect.Slice, reflect.Array:
		if items, ok := m["items"].(map[string]any); ok {
			m["items"] = c.ref(t.Elem(), items)
		}
		return m
	case reflect.Map:
		if ap, ok := m["additionalProperties"].(map[string]any); ok {
			m["additionalProperties"] = c.ref(t.Elem(), ap)
		}
		return m
	case reflect.Struct:
	default:
		return m
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for _, f := range jsonFields(t) {
			if p, ok := props[f.Name].(map[string]any); ok {
				props[f.Name] = c.ref(f.Type, p)
			}
		}
	}
	name, ok := c.names[t]
	if !ok {
		return m
	}
	body := maps.Clone(m)
	desc, hasDesc := body["description"]
	delete(body, "description")
	nullable := false
	if ts, ok := body["type"].([]any); ok && slices.Contains(ts, any("null")) {
		nullable = true
		body["type"] = "object"
	}
	if prev, ok := c.schemas[name]; ok && !sameJSON(prev, body) {
		return m
	}
	c.schemas[name] = body
	out := map[string]any{"$ref": "#/components/schemas/" + name}
	if nullable {
		out = map[string]any{"anyOf": []any{out, map[string]any{"type": "null"}}}
	}
	if hasDesc {
		out["description"] = desc
	}
	return out
}

// field is a struct field as it appears in JSON.
type field struct {
	Name string
	Type reflect.Type
}

// jsonFields are t's fields under their JSON names, with the fields of
// embedded structs promoted as encoding/json does.
func jsonFields(t reflect.Type) []field {
	var out []field
	for _, f := range reflect.VisibleFields(t) {
		if !f.IsExported() || (f.Anonymous && deref(f.Type).Kind() == reflect.Struct) {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out = append(out, field{Name: name, Type: f.Type})
	}
	return out
}

func deref(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

// named reports whether t is one of Middlebird's own named struct types.
func named(t reflect.Type) bool {
	return t.Name() != "" && !strings.ContainsAny(t.Name(), "[]") && strings.HasPrefix(t.PkgPath(), "github.com/jannosiilbek/Middlebird/")
}

func pkgName(t reflect.Type) string {
	p := t.PkgPath()
	return p[strings.LastIndex(p, "/")+1:]
}

func exported(s string) string {
	r := []rune(s)
	if len(r) > 0 {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

func sameJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}
