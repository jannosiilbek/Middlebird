package agents

import (
	"encoding/json"
	"slices"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// AnswerSchema is the JSON Schema of an answer (or a LocalTool's input) of type T, inferred from
// its fields and their jsonschema tags (what the model reads about each),
// in the strict form structured output takes: every object closed, every
// property required (an empty value stands for none), slices plain
// arrays. It panics if T cannot be represented, which tests catch.
func AnswerSchema[T any]() map[string]any {
	b, err := json.Marshal(api.Schema[T](nil))
	if err != nil {
		panic(err)
	}
	var s map[string]any
	if err := json.Unmarshal(b, &s); err != nil {
		panic(err)
	}
	strict(s)
	return s
}

// strict makes s and every schema in it strict (see AnswerSchema).
func strict(s map[string]any) {
	if ts, ok := s["type"].([]any); ok && len(ts) == 2 && slices.Contains(ts, any("null")) && slices.Contains(ts, any("array")) {
		s["type"] = "array"
	}
	if props, ok := s["properties"].(map[string]any); ok {
		names := make([]string, 0, len(props))
		for name, p := range props {
			names = append(names, name)
			if ps, ok := p.(map[string]any); ok {
				strict(ps)
			}
		}
		slices.Sort(names)
		s["required"], s["additionalProperties"] = names, false
	}
	if items, ok := s["items"].(map[string]any); ok {
		strict(items)
	}
}
