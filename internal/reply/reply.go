// Package reply is the assistant's reply work: the user's instructions for
// how they write (the Replies guide) and the tool that writes the reply in
// the composer for the user to send (screen_set_draft): a new draft from
// the thread, or the user's draft improved.
package reply

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/agents"
)

// Name is the reply guide's name.
const Name = "reply"

// ToolName is the name of the tool that writes the reply in the composer.
const ToolName = "screen_set_draft"

//go:embed instructions.md
var instructions string

// Guide is the user's instructions for how they write.
var Guide = agents.Guide{
	Name:    Name,
	Title:   "Replies",
	About:   "How you write: the assistant follows it whenever it writes a message for you, in the composer or as a reply card.",
	Default: instructions,
}

// Draft is a reply the assistant wrote, not sent.
type Draft struct {
	Text string `json:"text" jsonschema:"The message to send, exactly as it should be sent: no quotes, subject line or commentary."`
}

// Tool is the tool that writes the reply in the composer, for case c: it
// needs a conversation on screen.
func Tool(_ *agents.Run, c agents.Case) agents.LocalTool {
	return agents.LocalTool{
		Name: ToolName,
		Description: "Writes the message in the composer for the user to send to the conversation on screen, replacing what is there (on_screen.draft): " +
			"use it when the user asks to draft, write or polish the reply in the composer. It sends nothing; the user reviews it and sends it. " +
			"Write as the user, following their instructions for replies; keep what their draft says and decides.",
		Input: agents.AnswerSchema[Draft](),
		Run: func(_ context.Context, in json.RawMessage) (any, error) {
			if c.Seen.Conversation == nil {
				return nil, errors.New("no conversation is open: the composer writes replies only with one on screen; to message someone, call inbox_reply")
			}
			var d Draft
			if err := json.Unmarshal(in, &d); err != nil {
				return nil, fmt.Errorf("reading the draft: %w", err)
			}
			if d.Text = strings.TrimSpace(d.Text); d.Text == "" {
				return nil, errors.New("the draft is empty")
			}
			return d, nil
		},
	}
}
