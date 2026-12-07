package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// A simulated model (the simulator's scripted one) answers the agents'
// requests in place of the Claude API: Simulated serves a Responder's
// replies to the SDK's client as the Messages API would, so every agent
// runs the one loop unchanged. A Responder reads a request as a Turn and
// answers with a Reply.

// Turn is one request to the model, as a Responder reads it.
type Turn struct {
	// Agent is the agent asking and Model the Claude model ID.
	Agent, Model string
	// System is the instructions, block by block.
	System []string
	// Tools are the tools the model may call.
	Tools []Tool
	// Messages are the conversation, starting with the user's case.
	Messages []Message
	// Schema is the JSON Schema the reply's text must match; with tools,
	// the text of the reply that calls none.
	Schema map[string]any
	// MaxTokens bounds the reply.
	MaxTokens int64
	// Effort is one of Efforts.
	Effort string
}

// Message is one message of a conversation: the user's (tool results,
// then text) or one of the model's replies.
type Message struct {
	Results []Result `json:"results,omitempty"`
	Text    string   `json:"text,omitempty"`
	Reply   *Reply   `json:"reply,omitempty"`
}

// Reply is one answer of the model: text, tool calls, or both.
type Reply struct {
	Text  string `json:"text,omitempty"`
	Calls []Call `json:"calls,omitempty"`
}

// Call is the model calling a tool.
type Call struct {
	// ID pairs the call with its Result.
	ID   string `json:"id"`
	Name string `json:"name"`
	// Input is the tool's input, a JSON object.
	Input json.RawMessage `json:"input"`
}

// Result is what a tool call returned: the operation's output, or the
// error the model reads instead.
type Result struct {
	CallID  string `json:"call_id"`
	Output  string `json:"output"`
	IsError bool   `json:"is_error,omitempty"`
}

// Responder answers requests as the model would.
type Responder interface {
	// Ready reports whether agent may call it now, and why not.
	Ready(agent string) (bool, string)
	// Next is the reply to t and what it cost; its error fails the
	// conversation as it is (one of the model errors, see ErrRefused).
	Next(ctx context.Context, t Turn) (Reply, Usage, error)
}

// Simulated is the model that r answers for.
func Simulated(r Responder) Model { return simulated{r} }

type simulated struct{ r Responder }

func (s simulated) Ready(agent string) (bool, string) { return s.r.Ready(agent) }

func (s simulated) Client(agent string) (anthropic.Client, error) {
	return anthropic.NewClient(option.WithAPIKey("simulated"), option.WithBaseURL("http://model.simulated"), option.WithMaxRetries(0), option.WithRequestTimeout(requestTimeout),
		option.WithMiddleware(func(req *http.Request, _ option.MiddlewareNext) (*http.Response, error) { return s.serve(req, agent) })), nil
}

// simulationError carries a Responder's error through the client to the
// loop, which fails with it as it is.
type simulationError struct{ err error }

func (e simulationError) Error() string { return e.err.Error() }
func (e simulationError) Unwrap() error { return e.err }

// serve answers one Messages API request.
func (s simulated) serve(req *http.Request, agent string) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, simulationError{err}
	}
	t, err := turnOf(agent, body)
	if err != nil {
		return nil, simulationError{err}
	}
	rep, u, err := s.r.Next(req.Context(), t)
	if err != nil {
		return nil, simulationError{err}
	}
	b, err := responseOf(t.Model, rep, u)
	if err != nil {
		return nil, simulationError{err}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b)), Request: req}, nil
}

// turnOf reads a Messages API request body as a Turn.
func turnOf(agent string, body []byte) (Turn, error) {
	var req struct {
		Model     string `json:"model"`
		MaxTokens int64  `json:"max_tokens"`
		System    []struct {
			Text string `json:"text"`
		} `json:"system"`
		Tools []struct {
			Type        string         `json:"type"`
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Input       map[string]any `json:"input_schema"`
		} `json:"tools"`
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
		OutputConfig struct {
			Effort string `json:"effort"`
			Format struct {
				Schema map[string]any `json:"schema"`
			} `json:"format"`
		} `json:"output_config"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return Turn{}, fmt.Errorf("reading the request: %w", err)
	}
	t := Turn{Agent: agent, Model: req.Model, MaxTokens: req.MaxTokens, Effort: req.OutputConfig.Effort, Schema: req.OutputConfig.Format.Schema}
	for _, x := range req.System {
		t.System = append(t.System, x.Text)
	}
	for _, x := range req.Tools {
		if x.Name != "" && (x.Type == "" || x.Type == "custom") && x.Input != nil {
			in := map[string]any{"type": "object"}
			for k, v := range x.Input {
				in[k] = v
			}
			t.Tools = append(t.Tools, Tool{Name: x.Name, Description: x.Description, Input: in})
		}
	}
	for _, m := range req.Messages {
		var msg Message
		var rep Reply
		var text strings.Builder
		for _, raw := range m.Content {
			var b struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				ID        string          `json:"id"`
				Name      string          `json:"name"`
				Input     json.RawMessage `json:"input"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
				IsError   bool            `json:"is_error"`
			}
			if err := json.Unmarshal(raw, &b); err != nil {
				return Turn{}, err
			}
			switch b.Type {
			case "text":
				text.WriteString(b.Text)
			case "tool_use":
				rep.Calls = append(rep.Calls, Call{ID: b.ID, Name: b.Name, Input: b.Input})
			case "tool_result":
				msg.Results = append(msg.Results, Result{CallID: b.ToolUseID, Output: resultText(b.Content), IsError: b.IsError})
			}
		}
		if m.Role == "assistant" {
			rep.Text = text.String()
			msg = Message{Reply: &rep}
		} else {
			msg.Text = text.String()
		}
		t.Messages = append(t.Messages, msg)
	}
	return t, nil
}

// resultText is a tool result's content as text.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, x := range blocks {
		b.WriteString(x.Text)
	}
	return b.String()
}

// responseOf is rep as a Messages API response.
func responseOf(model string, rep Reply, u Usage) ([]byte, error) {
	content := []map[string]any{}
	if rep.Text != "" {
		content = append(content, map[string]any{"type": "text", "text": rep.Text})
	}
	stop := "end_turn"
	for _, c := range rep.Calls {
		in := c.Input
		if len(in) == 0 {
			in = json.RawMessage(`{}`)
		}
		content = append(content, map[string]any{"type": "tool_use", "id": c.ID, "name": c.Name, "input": in})
		stop = "tool_use"
	}
	return json.Marshal(map[string]any{
		"id": "msg_simulated", "type": "message", "role": "assistant", "model": model, "content": content, "stop_reason": stop,
		"usage": map[string]any{"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens},
	})
}
