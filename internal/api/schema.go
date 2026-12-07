package api

import (
	"encoding/json"

	"github.com/google/jsonschema-go/jsonschema"
)

// Refinements for Schema: what struct tags cannot express.

// Refine applies several refinements in order.
func Refine(fs ...func(*jsonschema.Schema)) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		for _, f := range fs {
			f(s)
		}
	}
}

// Range sets an integer property's minimum and maximum.
func Range(field string, lo, hi int) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		l, h := float64(lo), float64(hi)
		p := s.Properties[field]
		p.Minimum, p.Maximum = &l, &h
	}
}

// Bounds sets an integer property's minimum, maximum and default. An
// update's input takes Range instead: every call gets the default, so it
// would overwrite the stored value whenever the field is left out.
func Bounds(field string, lo, hi, def int) func(*jsonschema.Schema) {
	return Refine(Range(field, lo, hi), Default(field, def))
}

// Required makes string properties non-empty.
func Required(names ...string) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		one := 1
		for _, n := range names {
			s.Properties[n].MinLength = &one
		}
	}
}

// Items bounds how many items an array property holds: at least lo and,
// when hi is positive, at most hi.
func Items(name string, lo, hi int) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		p := s.Properties[name]
		p.MinItems = &lo
		if hi > 0 {
			p.MaxItems = &hi
		}
	}
}

// MaxLength bounds a string property to n characters.
func MaxLength(name string, n int) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		s.Properties[name].MaxLength = &n
	}
}

// Enum restricts a string property, or the items of a string array, to
// values.
func Enum(name string, values ...string) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		enum := make([]any, len(values))
		for i, v := range values {
			enum[i] = v
		}
		p := s.Properties[name]
		if p.Items != nil {
			p = p.Items
		}
		p.Enum = enum
	}
}

// Describe replaces a property's description, for a shared field that
// means something more specific in one tool.
func Describe(name, description string) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		s.Properties[name].Description = description
	}
}

// Default sets a property's default value.
func Default(name string, v any) func(*jsonschema.Schema) {
	return func(s *jsonschema.Schema) {
		b, _ := json.Marshal(v)
		s.Properties[name].Default = b
	}
}
