package gateway

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// OpenAPI is the OpenAPI 3.1 document of the REST API, listing the
// operations c may call (everything for a trusted caller). It is built
// from the same operations, descriptions and schemas as the MCP tools, so
// each operationId is the name of the matching MCP tool.
func (g *Gateway) OpenAPI(c api.Caller) map[string]any {
	paths := map[string]map[string]any{}
	var tags []map[string]any
	used := map[string]bool{}
	var allowed []route
	var outs []reflect.Type
	for _, r := range g.ops {
		if r.op.Allows(c) {
			allowed = append(allowed, r)
			outs = append(outs, r.op.OutType)
		}
	}
	comps := newComponents(outs)
	for _, r := range allowed {
		p := paths[r.op.Path()]
		if p == nil {
			p = map[string]any{}
			paths[r.op.Path()] = p
		}
		p[strings.ToLower(r.op.Method())] = operationDoc(r, comps)
		used[r.owner] = true
	}
	for _, m := range g.manifests {
		if used[m.ID] {
			tags = append(tags, map[string]any{"name": m.ID, "description": m.Title + ": " + m.Description})
		}
	}
	schemas := map[string]any{"Error": api.Schema[ErrorBody](nil)}
	for name, s := range comps.schemas {
		schemas[name] = s
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":   "Middlebird",
			"version": g.opts.Version,
			"description": "Middlebird's REST API: every operation Middlebird offers, the same ones MCP clients get as tools at /mcp " +
				"(each operationId is the tool's name). Every call needs `Authorization: Bearer <token>`; this document lists " +
				"the operations the presented token may call. Errors answer with an `error` object whose code is one of " +
				"invalid_argument (400), permission_denied (403), not_found (404), conflict (409), failed_precondition (412), " +
				"unavailable (503) or internal (500).",
		},
		"tags":     tags,
		"paths":    paths,
		"security": []any{map[string]any{"bearer": []string{}}},
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"bearer": map[string]any{"type": "http", "scheme": "bearer", "description": "A Middlebird token (gat_…) from `middlebird token create`."},
			},
			"schemas": schemas,
			"responses": map[string]any{
				"Error": map[string]any{
					"description": "The call failed; error.code says how, error.message what to do.",
					"content":     map[string]any{"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Error"}}},
				},
			},
		},
	}
}

// operationDoc is the OpenAPI operation object of r, with its output's
// named types moved to comps.
func operationDoc(r route, comps *components) map[string]any {
	op := r.op
	input := schemaMap(op.Input)
	props, _ := input["properties"].(map[string]any)
	required := map[string]bool{}
	if rs, ok := input["required"].([]any); ok {
		for _, n := range rs {
			required[n.(string)] = true
		}
	}
	var params []any
	param := func(name, in string) {
		s, _ := props[name].(map[string]any)
		desc, _ := s["description"].(string)
		s = maps.Clone(s)
		delete(s, "description")
		p := map[string]any{"name": name, "in": in, "description": desc, "schema": s}
		if in == "path" || required[name] {
			p["required"] = true
		}
		if typeOf(op.Input.Properties[name]) == "array" {
			p["style"], p["explode"] = "form", true
		}
		params = append(params, p)
	}
	pathParams := op.PathParams()
	for _, n := range pathParams {
		param(n, "path")
	}
	doc := map[string]any{
		"operationId": op.Name,
		"summary":     op.Title,
		"description": op.Description,
		"tags":        []string{r.owner},
		"x-scopes":    append([]string{op.Scope}, op.AnyOf...),
		"x-effect":    op.EffectName(),
		"responses": map[string]any{
			"200": map[string]any{
				"description": "The operation's output (the MCP tool's structuredContent).",
				"content":     map[string]any{"application/json": map[string]any{"schema": comps.ref(op.OutType, schemaMap(op.Output))}},
			},
			"default": map[string]any{"$ref": "#/components/responses/Error"},
		},
	}
	if op.IsFile() {
		doc["responses"].(map[string]any)["200"] = map[string]any{
			"description": "The file itself, with its Content-Type and file name (Content-Disposition). MCP clients get it as image, audio or resource content.",
			"content":     map[string]any{"*/*": map[string]any{"schema": map[string]any{"type": "string", "format": "binary"}}},
		}
	}
	switch op.Method() {
	case "POST", "PATCH":
		body := maps.Clone(input)
		rest := maps.Clone(props)
		for _, n := range pathParams {
			delete(rest, n)
		}
		body["properties"] = rest
		if rs, ok := input["required"].([]any); ok {
			body["required"] = slices.DeleteFunc(slices.Clone(rs), func(n any) bool { return slices.Contains(pathParams, n.(string)) })
		}
		doc["requestBody"] = map[string]any{
			"required": true,
			"content":  map[string]any{"application/json": map[string]any{"schema": body}},
		}
	default:
		names := slices.Sorted(maps.Keys(props))
		for _, n := range names {
			if !slices.Contains(pathParams, n) {
				param(n, "query")
			}
		}
	}
	if params != nil {
		doc["parameters"] = params
	}
	return doc
}

// schemaMap is s as a generic JSON object, for documents that rearrange it.
func schemaMap(s *jsonschema.Schema) map[string]any {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err) // a resolved schema always marshals
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}
