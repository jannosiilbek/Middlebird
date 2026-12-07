package reply

import (
	"encoding/json"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/agents"
)

// The tool writes the reply in the composer, only with a conversation on
// screen, and never an empty one.
func TestTool(t *testing.T) {
	ctx := t.Context()
	open := agents.Case{Seen: agents.Seen{Conversation: &agents.Conv{ID: "gmail:work/t1"}}}
	got, err := Tool(nil, open).Run(ctx, json.RawMessage(`{"text":" Tere Avery!\n"}`))
	if err != nil || got != (Draft{Text: "Tere Avery!"}) {
		t.Fatalf("draft = %+v, %v", got, err)
	}
	if _, err := Tool(nil, open).Run(ctx, json.RawMessage(`{"text":" "}`)); err == nil {
		t.Fatal("an empty draft")
	}
	if _, err := Tool(nil, agents.Case{}).Run(ctx, json.RawMessage(`{"text":"Hi"}`)); err == nil {
		t.Fatal("a draft without a conversation")
	}
	if tool := Tool(nil, open); tool.Name != ToolName || tool.Input["type"] != "object" {
		t.Fatalf("tool = %+v", tool)
	}
}
