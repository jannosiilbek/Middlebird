package docs_test

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/jannosiilbek/Middlebird/connectors"
	"github.com/jannosiilbek/Middlebird/internal/docs"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
)

// TestReferenceUpToDate fails when docs/reference.md or docs/openapi.json
// no longer matches the metadata in code. Regenerate them with `make docs`.
func TestReferenceUpToDate(t *testing.T) {
	reg, err := connectors.Registry(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(gateway.Options{Registry: reg, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	descs, err := g.Describe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"reference.md": docs.Reference(descs, g.Operations()), "openapi.json": docs.OpenAPI(g)} {
		got, err := os.ReadFile("../../docs/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("docs/%s is stale; run `make docs`", file)
		}
	}
}
