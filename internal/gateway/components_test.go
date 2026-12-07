package gateway

import (
	"reflect"
	"testing"
)

// TestOpenAPIComponents checks that output types are declared once, under
// their Go names, and referenced where they appear.
func TestOpenAPIComponents(t *testing.T) {
	c := newComponents([]reflect.Type{reflect.TypeFor[componentsOut]()})
	out := c.ref(reflect.TypeFor[componentsOut](), map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}}},
			"one":   map[string]any{"type": []any{"null", "object"}, "description": "One.", "properties": map[string]any{"n": map[string]any{"type": "integer"}}},
		},
	})
	if out["$ref"] != "#/components/schemas/componentsOut" {
		t.Fatalf("top = %v", out)
	}
	body := c.schemas["componentsOut"]["properties"].(map[string]any)
	if body["items"].(map[string]any)["items"].(map[string]any)["$ref"] != "#/components/schemas/componentsItem" {
		t.Errorf("items = %v", body["items"])
	}
	one := body["one"].(map[string]any)
	if one["description"] != "One." || len(one["anyOf"].([]any)) != 2 {
		t.Errorf("one = %v", one)
	}
	if c.schemas["componentsItem"]["type"] != "object" {
		t.Errorf("item schema = %v", c.schemas["componentsItem"])
	}
}

type componentsItem struct {
	N int `json:"n"`
}

type componentsOut struct {
	Items []componentsItem `json:"items"`
	One   *componentsItem  `json:"one"`
}
