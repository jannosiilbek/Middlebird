package connectors_test

import (
	"slices"
	"testing"

	"github.com/jannosiilbek/Middlebird/connectors"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/sim"
)

func TestEmailProviderDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
	}{{"outlook-enabled", true}, {"outlook-disabled", false}} {
		t.Run(tc.name, func(t *testing.T) {
			reg, err := connectors.Registry(func(id string) bool { return id == "email" || (id == "outlook" && tc.enabled) }, nil)
			if err != nil {
				t.Fatal(err)
			}
			g, err := gateway.New(gateway.Options{Registry: reg})
			if err != nil {
				t.Fatal(err)
			}
			shared := 0
			for _, op := range g.Operations() {
				switch op.Name {
				case "email_send_message", "email_update_messages":
					shared++
					want := "outlook:send"
					if op.Name == "email_update_messages" {
						want = "outlook:write"
					}
					if slices.Contains(op.AnyOf, want) != tc.enabled {
						t.Errorf("%s provider scopes: %v", op.Name, op.AnyOf)
					}
				case "outlook_send_message", "outlook_mark_read":
					t.Errorf("unexpected provider-specific operation %s", op.Name)
				default:
					if slices.Contains(op.AnyOf, "outlook:write") || slices.Contains(op.AnyOf, "outlook:send") {
						t.Errorf("unexpected Outlook scope on %s", op.Name)
					}
				}
			}
			if shared != 2 || g.Server("outlook") != nil {
				t.Fatal("expected only the two shared operations, with no Outlook MCP endpoint")
			}
		})
	}
}

func TestBuiltinWiresReplacedMailSourcesOnce(t *testing.T) {
	calls := map[string]int{}
	cs := connectors.Builtin(func(c connector.Connector) connector.Connector {
		id := c.Manifest().ID
		calls[id]++
		if id == "outlook" {
			return sim.Off(c.Manifest())
		}
		return c
	})
	for _, c := range cs {
		if n := calls[c.Manifest().ID]; n != 1 {
			t.Errorf("%s wired %d times", c.Manifest().ID, n)
		}
	}
}
