package gateway_test

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Minimum description lengths. Descriptions are what the model reads to
// decide when and how to call a tool, so one-liners are not enough.
const (
	minToolDescription     = 80
	minResourceDescription = 30
	minFieldDescription    = 10
	// maxCombinedInstructions is where clients start cutting server
	// instructions off (Claude Code at about 2 KB).
	maxCombinedInstructions = 2048
)

var (
	snakeCase = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	// toolRef is a word that looks like a tool name: <connector>_<verb>....
	toolRef = regexp.MustCompile(`\b[a-z]+(?:_[a-z]+)+\b`)
	scopeRE = regexp.MustCompile(`^[a-z][a-z0-9]*:[a-z][a-z0-9_]*$`)
)

// TestMetadata enforces Middlebird's MCP metadata rules on everything the servers
// actually advertise over the protocol. Every new connector must pass it.
func TestMetadata(t *testing.T) {
	g, err := gateway.New(gateway.Options{Registry: newRegistry(t), Version: "test", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	descs, err := g.Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(descs) < 2 {
		t.Fatalf("expected the combined server plus at least one connector, got %d", len(descs))
	}

	for _, op := range g.Operations() {
		want := append([]string{op.Scope}, op.AnyOf...)
		if got := descs[0].Scopes[op.Name]; !slices.Equal(got, want) {
			t.Errorf("%s documents scopes %v, want %v", op.Name, got, want)
		}
	}
	toolOwner := map[string]string{}
	connectors := map[string]bool{}
	for _, d := range descs {
		if d.ConnectorID != "" {
			connectors[d.ConnectorID] = true
		}
	}
	for _, d := range descs {
		t.Run("server"+d.Path, func(t *testing.T) {
			lintServer(t, d)
		})
		for _, tool := range d.Tools {
			t.Run("tool/"+d.Path+"/"+tool.Name, func(t *testing.T) {
				lintTool(t, d, tool)
			})
			if d.ConnectorID == "" {
				continue
			}
			if prev, ok := toolOwner[tool.Name]; ok {
				t.Errorf("tool %q is declared by both %s and %s", tool.Name, prev, d.ConnectorID)
			}
			toolOwner[tool.Name] = d.ConnectorID
		}
		for _, r := range d.Resources {
			t.Run("resource/"+d.Path+"/"+r.URI, func(t *testing.T) {
				lintResource(t, d, r)
			})
		}
		for _, rt := range d.Templates {
			t.Run("template/"+d.Path+"/"+rt.URITemplate, func(t *testing.T) {
				lintTemplate(t, d, rt)
			})
		}
	}

	// A description (of a tool or any of its fields) that names another
	// tool must name one that exists, in full, so agents on the combined
	// endpoint can call it as written: not email_send or a bare send_draft.
	verbs := map[string]bool{}
	for name, owner := range toolOwner {
		verbs[strings.TrimPrefix(name, owner+"_")] = true
	}
	for _, tool := range descs[0].Tools {
		texts := append([]string{tool.Description}, fieldDescriptions(tool.InputSchema)...)
		texts = append(texts, fieldDescriptions(tool.OutputSchema)...)
		for _, text := range texts {
			for _, ref := range toolRef.FindAllString(text, -1) {
				prefix, _, _ := strings.Cut(ref, "_")
				switch {
				case connectors[prefix] && toolOwner[ref] == "":
					t.Errorf("tool %s: description names %s, which is not a tool", tool.Name, ref)
				case !connectors[prefix] && verbs[ref] && toolOwner[ref] == "":
					t.Errorf("tool %s: description names %s without its connector", tool.Name, ref)
				}
			}
		}
	}

	if n := len(descs[0].Instructions); n > maxCombinedInstructions {
		t.Errorf("combined server instructions are %d chars; clients cut them off after %d", n, maxCombinedInstructions)
	}

	// The combined server must expose exactly the union of connector tools.
	if got, want := len(descs[0].Tools), len(toolOwner); got != want {
		t.Errorf("combined server has %d tools, connectors declare %d", got, want)
	}
}

func lintServer(t *testing.T, d gateway.ServerDescription) {
	if d.Info == nil || d.Info.Name == "" || d.Info.Title == "" || d.Info.Version == "" {
		t.Errorf("server info must set name, title and version: %+v", d.Info)
	}
	if len(d.Instructions) < 80 {
		t.Errorf("server instructions too short (%d chars): %q", len(d.Instructions), d.Instructions)
	}
	if d.ConnectorID != "" && len(d.Tools) == 0 && len(d.Resources) == 0 {
		t.Error("connector exposes neither tools nor resources")
	}
}

func lintScopes(t *testing.T, scopes []string) {
	t.Helper()
	if len(scopes) == 0 {
		t.Fatal("missing discovery scopes")
	}
	for _, scope := range scopes {
		if !scopeRE.MatchString(scope) {
			t.Errorf("invalid scope %q", scope)
		}
	}
}

func lintTool(t *testing.T, d gateway.ServerDescription, tool *mcp.Tool) {
	if !snakeCase.MatchString(tool.Name) {
		t.Errorf("name %q is not snake_case", tool.Name)
	}
	if id := d.ConnectorID; id != "" && tool.Name != id && !strings.HasPrefix(tool.Name, id+"_") {
		t.Errorf("name %q must be %q or start with %q", tool.Name, id, id+"_")
	}
	if tool.Title == "" {
		t.Error("missing title")
	}
	if tool.Annotations != nil && tool.Annotations.Title != tool.Title {
		t.Errorf("annotations.title %q differs from title %q", tool.Annotations.Title, tool.Title)
	}
	if strings.TrimSpace(tool.Description) != tool.Description {
		t.Error("description has leading or trailing whitespace")
	}
	if len(tool.Description) < minToolDescription {
		t.Errorf("description too short (%d < %d chars): %q", len(tool.Description), minToolDescription, tool.Description)
	}
	lintScopes(t, d.Scopes[tool.Name])

	if a := tool.Annotations; a == nil {
		t.Error("missing annotations")
	} else {
		if a.Title == "" {
			t.Error("annotations.title missing")
		}
		// destructiveHint and openWorldHint default to true when omitted, so
		// they must always be stated explicitly.
		if a.DestructiveHint == nil {
			t.Error("annotations.destructiveHint must be set explicitly")
		}
		if a.OpenWorldHint == nil {
			t.Error("annotations.openWorldHint must be set explicitly")
		}
		if a.ReadOnlyHint && a.DestructiveHint != nil && *a.DestructiveHint {
			t.Error("a read-only tool cannot be destructive")
		}
		// Updates overwrite and deletes remove existing data, so neither is
		// additive (MCP: destructiveHint=false means additive updates only).
		if (strings.Contains(tool.Name, "_update_") || strings.Contains(tool.Name, "_delete_")) && (a.DestructiveHint == nil || !*a.DestructiveHint) {
			t.Error("update and delete tools must set destructiveHint=true")
		}
	}

	lintSchema(t, "inputSchema", tool.InputSchema, true)
	if tool.OutputSchema == nil {
		t.Error("missing outputSchema: tools must return structuredContent")
	} else {
		lintSchema(t, "outputSchema", tool.OutputSchema, true)
	}
}

func lintResource(t *testing.T, d gateway.ServerDescription, r *mcp.Resource) {
	if id := d.ConnectorID; id != "" && !strings.HasPrefix(r.URI, "middlebird://"+id+"/") {
		t.Errorf("URI %q must start with middlebird://%s/", r.URI, id)
	}
	if !snakeCase.MatchString(r.Name) {
		t.Errorf("name %q is not snake_case", r.Name)
	}
	if r.Title == "" {
		t.Error("missing title")
	}
	if len(r.Description) < minResourceDescription {
		t.Errorf("description too short: %q", r.Description)
	}
	if r.MIMEType == "" {
		t.Error("missing mimeType")
	}
	lintScopes(t, d.Scopes[r.URI])
}

// lintSchema checks that a schema is an object and every property, at any
// depth, has a description.
func lintSchema(t *testing.T, path string, schema any, root bool) {
	m, ok := schema.(map[string]any)
	if !ok {
		t.Errorf("%s: not a JSON object (%T)", path, schema)
		return
	}
	if root && m["type"] != "object" {
		t.Errorf("%s: type = %v, want object", path, m["type"])
	}
	if !root {
		if desc, _ := m["description"].(string); len(desc) < minFieldDescription {
			t.Errorf("%s: missing or too-short description %q", path, desc)
		}
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for name, p := range props {
			lintSchema(t, fmt.Sprintf("%s.%s", path, name), p, false)
		}
	}
	if items, ok := m["items"]; ok {
		if im, ok := items.(map[string]any); ok && im["properties"] != nil {
			for name, p := range im["properties"].(map[string]any) {
				lintSchema(t, fmt.Sprintf("%s[].%s", path, name), p, false)
			}
		}
	}
}

func lintTemplate(t *testing.T, d gateway.ServerDescription, rt *mcp.ResourceTemplate) {
	if id := d.ConnectorID; id != "" && !strings.HasPrefix(rt.URITemplate, "middlebird://"+id+"/") {
		t.Errorf("URI template %q must start with middlebird://%s/", rt.URITemplate, id)
	}
	if !strings.Contains(rt.URITemplate, "{") {
		t.Errorf("URI template %q has no {variable}", rt.URITemplate)
	}
	if !snakeCase.MatchString(rt.Name) {
		t.Errorf("name %q is not snake_case", rt.Name)
	}
	if rt.Title == "" {
		t.Error("missing title")
	}
	if len(rt.Description) < minResourceDescription {
		t.Errorf("description too short: %q", rt.Description)
	}
	if rt.MIMEType == "" {
		t.Error("missing mimeType")
	}
	lintScopes(t, d.Scopes[rt.URITemplate])
}

// fieldDescriptions returns the description of every property in a JSON
// schema, at any depth, following $defs.
func fieldDescriptions(schema any) []string {
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return nil
	}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if d, ok := x["description"].(string); ok {
				out = append(out, d)
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(root)
	return out
}

// TestRoutes enforces the REST rules on every operation: a route under
// /v1/<connector>, GET exactly for read-only operations, DELETE only for
// destructive ones, path wildcards that name input fields, query-string
// inputs (GET, DELETE) that are flat: scalars and arrays of scalars, and
// PATCH inputs without defaults: a PATCH changes only the fields it names,
// and a default would overwrite the stored value whenever one is left out.
func TestRoutes(t *testing.T) {
	g, err := gateway.New(gateway.Options{Registry: newRegistry(t), Version: "test", Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	descs, err := g.Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	owner := map[string]string{}
	for _, d := range descs {
		for _, tool := range d.Tools {
			if d.ConnectorID != "" {
				owner[tool.Name] = d.ConnectorID
			}
		}
	}
	ops := g.Operations()
	if len(ops) != len(owner) {
		t.Errorf("%d operations but %d MCP tools", len(ops), len(owner))
	}
	scalar := func(s *jsonschema.Schema) bool {
		return s != nil && s.Properties == nil && s.Items == nil
	}
	for _, op := range ops {
		t.Run(op.Name, func(t *testing.T) {
			method, path := op.Method(), op.Path()
			if !slices.Contains([]string{"GET", "POST", "PATCH", "DELETE"}, method) {
				t.Errorf("route %q: method must be GET, POST, PATCH or DELETE", op.Route)
			}
			if id := owner[op.Name]; path != "/v1/"+id && !strings.HasPrefix(path, "/v1/"+id+"/") {
				t.Errorf("route %q must be under /v1/%s", op.Route, id)
			}
			if (method == "GET") != op.Effect.ReadOnly {
				t.Errorf("route %q: read-only operations use GET, and only they do", op.Route)
			}
			if method == "DELETE" && !op.Effect.Destructive {
				t.Errorf("route %q: DELETE must be destructive", op.Route)
			}
			for _, p := range op.PathParams() {
				if s := op.Input.Properties[p]; s == nil || !scalar(s) {
					t.Errorf("route %q: {%s} must name a scalar input field", op.Route, p)
				}
			}
			if method == "GET" || method == "DELETE" {
				for name, s := range op.Input.Properties {
					if !scalar(s) && (s.Items == nil || !scalar(s.Items)) {
						t.Errorf("route %q: query parameter %q must be a scalar or an array of scalars", op.Route, name)
					}
				}
			}
			if method == "PATCH" {
				for name, s := range op.Input.Properties {
					if s.Default != nil {
						t.Errorf("route %q: %q has a default, so every update would set it", op.Route, name)
					}
				}
			}
		})
	}
}
