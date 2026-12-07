package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

// APIKeySecret is the secret that holds the Claude API key; `middlebird agents
// setup` stores it.
const APIKeySecret = "agents/claude"

// DefaultModel is the Claude model agents use unless set otherwise.
const DefaultModel = "claude-opus-5-5"

// DefaultMaxTokens bounds one model reply (its thinking included) unless
// a turn sets its own.
const DefaultMaxTokens = 32000

// requestTimeout bounds one model call; it lets a call ask for more
// tokens than the SDK allows a call that does not stream.
const requestTimeout = 15 * time.Minute

// Efforts are the effort levels a turn may ask for, least first: how much
// the model thinks and how thoroughly it works.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// DefaultEffort is the effort of an agent that sets none.
const DefaultEffort = "high"

// deferAbove is how many tools a turn offers before the ones that change
// something load only when the model searches for them (tool search),
// which keeps the prompt small and the model's choice sharp.
const deferAbove = 24

// Tool is a tool a run offers the model: one of Middlebird's operations, or
// one of the agent's own (LocalTool).
type Tool struct {
	Name, Description string
	// Input is the tool's input JSON Schema.
	Input map[string]any
	// ReadOnly is true for a tool that changes nothing, and Local for one
	// that changes only Middlebird's own records (not an outside service).
	ReadOnly, Local bool
}

// Model is where the agents' requests go: the Claude API, or a
// simulation of it (Simulated). The one loop (Run.Converse) sends them
// through the SDK's tool runner with the client Model gives.
type Model interface {
	// Ready reports whether agent may call the model now ("" for any
	// agent), and why not.
	Ready(agent string) (bool, string)
	// Client is the Messages API client for agent's requests.
	Client(agent string) (anthropic.Client, error)
}

// The ways a model call fails, which every Model reports alike so the
// agents and the API handle them alike (the simulated model fails with
// these too).

// ErrKeyRejected is the API refusing the key (HTTP status).
func ErrKeyRejected(status int) error {
	return api.Precondition("the Claude API rejected the key (%d); run `middlebird agents setup` with a valid key", status)
}

// ErrUnavailable is the API failing the call for now (overloaded, rate
// limited, down, a network error); a later call may work.
func ErrUnavailable(err error) error { return api.Unavailable("Claude API: %v", err) }

// ErrRejected is the API rejecting every call until the user acts (HTTP
// status and the API's message): no credit (402), a model the account
// cannot use (404), or a beta or setting the account or model does not
// take (400). A later call works once that is fixed.
func ErrRejected(status int, msg string) error {
	return api.Precondition("the Claude API rejected the request (%d): %s; check the account's billing and the agent's model", status, msg)
}

// ErrRequestRejected is the API rejecting this request alone (the API's
// message), for its size or for an answer its content filter blocked:
// sending it again fails again, and other requests may pass.
func ErrRequestRejected(msg string) error {
	return fmt.Errorf("the Claude API rejected this request: %s", msg)
}

// ErrRefused is the model declining the case.
var ErrRefused = errors.New("the model declined this case")

// ErrTooLong is an answer longer than maxTokens.
func ErrTooLong(maxTokens int64) error {
	return fmt.Errorf("the answer exceeded %d tokens", maxTokens)
}

// ErrInvalidJSON is an answer that is not JSON.
var ErrInvalidJSON = errors.New("the model answered with invalid JSON")

// Claude is the Claude API, with the key from the secret store (read on
// every call, so `middlebird agents setup` takes effect without a restart).
type Claude struct {
	Secrets secrets.Store
	// Options are extra client options (tests point it at a fake server).
	Options []option.RequestOption
}

func (c *Claude) key() string {
	k, err := c.Secrets.Get(APIKeySecret)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(k)
}

// Ready implements Model.
func (c *Claude) Ready(string) (bool, string) {
	if c.key() == "" {
		return false, "no Claude API key; run `middlebird agents setup`"
	}
	return true, ""
}

// Check verifies key with the Claude API (a free model lookup).
func (c *Claude) Check(ctx context.Context, key string) error {
	client := anthropic.NewClient(append([]option.RequestOption{option.WithAPIKey(key)}, c.Options...)...)
	_, err := client.Models.Get(ctx, DefaultModel, anthropic.ModelGetParams{})
	return err
}

// Setup asks for the Claude API key, checks it and stores it.
func (c *Claude) Setup(ctx context.Context, p *prompt.Prompter) error {
	_, _ = fmt.Fprintln(p.Out, "Middlebird's agents call the Claude API with your own key (create one at https://platform.claude.com/settings/keys).\n"+
		"It is stored in the macOS Keychain, not in any file; a running `middlebird serve` uses it from the next run.")
	key, err := p.Secret("Claude API key (input hidden): ")
	if err != nil {
		return err
	}
	if key = strings.TrimSpace(key); key == "" {
		return errors.New("no key entered")
	}
	if err := c.Check(ctx, key); err != nil {
		return fmt.Errorf("the Claude API did not accept the key: %w", err)
	}
	if err := c.Secrets.Set(APIKeySecret, key); err != nil {
		return fmt.Errorf("store the key in the keychain: %w", err)
	}
	_, _ = fmt.Fprintln(p.Out, "Saved. The agents now work on new messages as they arrive; use agents_start_run to start a run at once.")
	return nil
}

// Client implements Model.
func (c *Claude) Client(string) (anthropic.Client, error) {
	key := c.key()
	if key == "" {
		return anthropic.Client{}, api.Precondition("no Claude API key; run `middlebird agents setup`")
	}
	return anthropic.NewClient(append([]option.RequestOption{option.WithAPIKey(key), option.WithRequestTimeout(requestTimeout)}, c.Options...)...), nil
}

// request is the Messages API request of a run's conversation: model and
// effort, the system blocks, the tools, the answer's schema (nil for
// text) and the conversation so far.
//
// It asks for the effort with the model's own tool choice, and for
// adaptive thinking summarized, so what the model reasoned is readable in
// the chat; its replies go back as they came, thinking included. The
// tools and system blocks are cached for an hour (they stay the same
// across runs) and a conversation's turns for minutes; old tool results
// are cleared server-side once a conversation grows long, and with many
// tools the ones that change something load through tool search. A model
// that has them (all but Haiku) falls back to another one server-side
// when its safety checks decline the case.
func request(model, effort string, system []string, tools []Tool, schema map[string]any, msgs []anthropic.BetaMessageParam) anthropic.BetaMessageNewParams {
	p := anthropic.BetaMessageNewParams{
		Model:        model,
		MaxTokens:    DefaultMaxTokens,
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(cmp.Or(effort, DefaultEffort))},
		Thinking: anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{
			Display: anthropic.BetaThinkingConfigAdaptiveDisplaySummarized,
		}},
		Messages: msgs,
	}
	if !strings.HasPrefix(model, "claude-haiku-") { // Haiku has no fallback model
		p.Betas = append(p.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
		p.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
	}
	for _, s := range system {
		p.System = append(p.System, anthropic.BetaTextBlockParam{Text: s})
	}
	if n := len(p.System); n > 0 {
		// The prefix every run shares: the tools, then the instructions.
		p.System[n-1].CacheControl = anthropic.BetaCacheControlEphemeralParam{TTL: anthropic.BetaCacheControlEphemeralTTLTTL1h}
	}
	p.Tools = toolParams(tools)
	if len(tools) > 0 {
		// A conversation's turns share their growing history: the last
		// block is cached for the next turn (5 minutes, after the hour-long
		// prefix). Once it grows long, the oldest tool results are cleared
		// server-side; the conversation itself stays as it was.
		p.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
		p.Betas = append(p.Betas, anthropic.AnthropicBetaContextManagement2025_06_27)
		p.ContextManagement = anthropic.BetaContextManagementConfigParam{Edits: []anthropic.BetaContextManagementConfigEditUnionParam{
			{OfClearToolUses20250919: &anthropic.BetaClearToolUses20250919EditParam{}},
		}}
	}
	if schema != nil {
		p.OutputConfig.Format = anthropic.BetaJSONOutputFormatParam{Schema: schema}
	}
	return p
}

// toolParams are tools as the request offers them: past deferAbove, with
// tool search, and the tools that change something loading only when the
// model searches for them.
func toolParams(tools []Tool) []anthropic.BetaToolUnionParam {
	var out []anthropic.BetaToolUnionParam
	search := len(tools) > deferAbove
	if search {
		out = append(out, anthropic.BetaToolUnionParam{OfToolSearchToolBm25_20251119: &anthropic.BetaToolSearchToolBm25_20251119Param{Type: anthropic.BetaToolSearchToolBm25_20251119TypeToolSearchToolBm25_20251119}})
	}
	for _, x := range tools {
		tool := anthropic.BetaToolParam{Name: x.Name, Description: anthropic.String(x.Description), InputSchema: inputSchema(x.Input)}
		if search && !x.ReadOnly {
			tool.DeferLoading = anthropic.Bool(true)
		}
		out = append(out, anthropic.BetaToolUnionParam{OfTool: &tool})
	}
	return out
}

// inputSchema is an operation's input JSON Schema as a tool's.
func inputSchema(s map[string]any) anthropic.BetaToolInputSchemaParam {
	in := anthropic.BetaToolInputSchemaParam{Properties: map[string]any{}, ExtraFields: map[string]any{}}
	for k, v := range s {
		switch k {
		case "type":
		case "properties":
			in.Properties = v
		case "required":
			for _, r := range asSlice(v) {
				in.Required = append(in.Required, fmt.Sprint(r))
			}
		default:
			in.ExtraFields[k] = v
		}
	}
	return in
}

func asSlice(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	}
	return nil
}

// callError is a failed API call as one of the errors above. A request
// too large (413) and some 400s (see requestRejection) fail that request
// alone; otherwise the API rejects the requests an agent sends alike, so
// any other rejection holds for every call until the user acts.
func callError(err error) error {
	var ae *anthropic.Error
	if !errors.As(err, &ae) {
		return ErrUnavailable(err) // the network, or the context
	}
	switch s := ae.StatusCode; {
	case s == http.StatusUnauthorized || s == http.StatusForbidden:
		return ErrKeyRejected(s)
	case s == http.StatusRequestTimeout || s == http.StatusConflict || s == http.StatusTooManyRequests || s >= http.StatusInternalServerError:
		return ErrUnavailable(fmt.Errorf("%s (%d)", apiMessage(ae), s))
	case s == http.StatusRequestEntityTooLarge || s == http.StatusBadRequest && requestRejection(errorText(ae)):
		return ErrRequestRejected(apiMessage(ae))
	default:
		return ErrRejected(s, apiMessage(ae))
	}
}

// requestRejection reports whether msg, the API's message for a 400,
// fails that request alone: a prompt longer than the model's context
// window ("prompt is too long: 210000 tokens > 200000 maximum"), or an
// answer the content filter blocked.
func requestRejection(msg string) bool {
	return strings.HasPrefix(msg, "prompt is too long") || strings.HasPrefix(msg, "Output blocked by content filtering policy")
}

// apiMessage is what the API said about a failed call, with the
// request's ID to look it up by.
func apiMessage(ae *anthropic.Error) string {
	msg := errorText(ae)
	if ae.RequestID != "" {
		msg += "; request " + ae.RequestID
	}
	return msg
}

// errorText is the message of a failed call's error body, else the body,
// else the status's text.
func errorText(ae *anthropic.Error) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := strings.TrimSpace(ae.RawJSON())
	if json.Unmarshal([]byte(msg), &body) == nil && body.Error.Message != "" {
		msg = body.Error.Message
	}
	return cmp.Or(msg, http.StatusText(ae.StatusCode))
}

// prices are USD per million tokens of input, output and cache reads.
// Writing the cache costs 1.25 times the input price for 5 minutes and 2
// times for an hour. A fallback model bills at its own prices.
var prices = map[string][3]float64{
	"claude-opus-5-5":   {4, 20, 0.20},
	"claude-sonnet-5-5": {2, 10, 0.20},
	"claude-haiku-5-5":  {0.10, 0.50, 0.01},
	"claude-opus-5":     {5, 25, 0.50},
	"claude-opus-4-8":   {5, 25, 0.50},
	"claude-sonnet-5":   {2, 10, 0.20},
}

// longPrices are a model's prices for a prompt of more than longPrompt
// tokens, where they differ from its prices.
var longPrices = map[string][3]float64{
	"claude-haiku-5-5": {0.50, 2.50, 0.05},
}

const longPrompt = 100_000

// billedDeclines are the refusal categories of a decline before any output
// that the API bills; such a decline in any other category, or in none, is
// free.
var billedDeclines = []string{"bio", "frontier_llm", "reasoning_extraction"}

// usageOf is what a reply cost: each attempt (the requested model's, then
// a fallback model's) at its model's prices, unless it declined before
// any output in a category that is not billed.
func usageOf(m *anthropic.BetaMessage) Usage {
	declined := declines(m)
	u := Usage{Calls: 1}
	attempts := 0
	add := func(model string, in, out, read, writes, hourWrites int64) {
		a := attempt(model, in, out, read, writes, hourWrites)
		if attempts < len(declined) && out == 0 && !slices.Contains(billedDeclines, declined[attempts]) {
			a.CostUSD = 0
		}
		u.Add(a)
		attempts++
	}
	for _, it := range m.Usage.Iterations {
		if it.Type == "message" || it.Type == "fallback_message" {
			add(cmp.Or(it.Model, m.Model), it.InputTokens, it.OutputTokens, it.CacheReadInputTokens, it.CacheCreationInputTokens, it.CacheCreation.Ephemeral1hInputTokens)
		}
	}
	if attempts == 0 {
		x := m.Usage
		add(m.Model, x.InputTokens, x.OutputTokens, x.CacheReadInputTokens, x.CacheCreationInputTokens, x.CacheCreation.Ephemeral1hInputTokens)
	}
	return u
}

// declines are the categories of m's declined attempts, in order: each
// fallback block's (one marks each hop), then a refusal's own.
func declines(m *anthropic.BetaMessage) []string {
	var out []string
	for _, b := range m.Content {
		if b.Type == "fallback" {
			out = append(out, string(b.AsFallback().Trigger.Category))
		}
	}
	if m.StopReason == anthropic.BetaStopReasonRefusal {
		out = append(out, string(m.StopDetails.Category))
	}
	return out
}

// attempt is the usage of one attempt by model: tokens of input, output,
// cache reads and cache writes, hourWrites of which are hour-long.
func attempt(model string, in, out, read, writes, hourWrites int64) Usage {
	u := Usage{InputTokens: in, OutputTokens: out, CacheReadTokens: read, CacheWriteTokens: writes}
	if p, ok := priceOf(model, in+read+writes); ok {
		hour := min(hourWrites, writes)
		u.CostUSD = (float64(in)*p[0] + float64(out)*p[1] + float64(read)*p[2] + float64(writes-hour)*p[0]*1.25 + float64(hour)*p[0]*2) / 1e6
	}
	return u
}

// priceOf is model's prices for a prompt of prompt tokens; a dated
// snapshot (claude-opus-5-5-20261101) costs what its model does.
func priceOf(model string, prompt int64) ([3]float64, bool) {
	for name, p := range prices {
		if model != name && !strings.HasPrefix(model, name+"-2") {
			continue
		}
		if long, ok := longPrices[name]; ok && prompt > longPrompt {
			return long, true
		}
		return p, true
	}
	return [3]float64{}, false
}
