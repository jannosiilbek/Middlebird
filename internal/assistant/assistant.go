// Package assistant implements the on-request agent. Clients can supply context
// about a draft or editor and review the changes the agent proposes.
package assistant

import (
	_ "embed"

	"github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/jannosiilbek/Middlebird/internal/event"
	"github.com/jannosiilbek/Middlebird/internal/reply"
	"github.com/jannosiilbek/Middlebird/internal/task"
)

// Name is the assistant's name.
const Name = "assistant"

//go:embed instructions.md
var instructions string

//go:embed contract.md
var contract string

// Agent is the assistant.
type Agent struct{}

// New returns the assistant.
func New() *Agent { return &Agent{} }

// Info implements agents.Agent.
func (a *Agent) Info() agents.Info {
	return agents.Info{
		Name:  Name,
		Title: "Assistant",
		Description: "The agent you talk with from every page (the composer at the bottom, and Agents for your chats). It knows what you are looking at, " +
			"looks up whatever bears on your question with every Middlebird tool, writes the reply in the composer or the task or event open in its editor for you to review, " +
			"and proposes every other change as a card you edit and run. It follows your guides for replies, tasks and events.",
		Model:        agents.DefaultModel,
		Instructions: instructions,
		Contract:     contract,
		Guides:       []agents.Guide{reply.Guide, task.Guide, event.Guide},
		Corrections:  []agents.Correction{task.Correction},
	}
}

// Tools implements agents.OnRequest: the tools that write what is open on
// screen.
func (a *Agent) Tools(r *agents.Run, c agents.Case) []agents.LocalTool {
	return []agents.LocalTool{reply.Tool(r, c), task.Tool(r, c), event.Tool(r, c)}
}

var _ agents.OnRequest = (*Agent)(nil)
