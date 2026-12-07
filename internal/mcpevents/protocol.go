package mcpevents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"

	middlebirdauth "github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type rpcParams struct {
	mcp.ParamsBase
	subscriptionRequest
}
type rpcSubscription struct {
	mcp.ResultBase
	subscriptionResult
}
type definitions struct {
	mcp.ResultBase
	Events []definition `json:"events"`
}
type definition struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Delivery    []string `json:"delivery"`
	Input       any      `json:"inputSchema"`
	Payload     any      `json:"payloadSchema"`
}

// Unknown filter keys must fail rather than silently broadening delivery.
func (f *filters) UnmarshalJSON(data []byte) error {
	type plain filters
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode((*plain)(f)); err != nil {
		return err
	}
	return validateEnvelopeFields(data)
}

func validateEnvelopeFields(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for _, k := range []string{"sender_domain", "subject_contains", "attachment_type", "has_attachment"} {
		if value, ok := raw[k]; ok && (string(value) == "null" || string(value) == `""`) {
			return errors.New("empty envelope filter")
		}
	}
	return nil
}

func object(properties map[string]string, required ...string) map[string]any {
	props := map[string]any{}
	for k, desc := range properties {
		props[k] = map[string]any{"type": "string", "description": desc}
	}
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

func eventFilterSchema() any {
	schema := object(map[string]string{
		"account":         "Exact account ID from inbox_list_accounts.",
		"conversation_id": "Exact conversation ID. For a chat name, use inbox_list_conversations with sources and name_contains, then select the matching ID.",
		"sender_id":       "Optional exact sender handle.",
	}, "account")
	props := schema["properties"].(map[string]any)
	for k, d := range map[string]string{"sender_domain": "Exact From address domain; excludes subdomains. Does not authenticate the sender.", "subject_contains": "Literal case-insensitive subject substring.", "attachment_type": "Exact MIME type or final extension, e.g. application/pdf or .pdf. Inline parts are excluded."} {
		props[k] = map[string]any{"type": "string", "minLength": 1, "description": d}
	}
	props["has_attachment"] = map[string]any{"type": "boolean", "description": "Whether the message has any non-inline attachments."}
	for key, description := range map[string]string{
		"include_any_tags": "Match at least one of these message tag names at arrival. Names are case-insensitive. Requires supports_message_tags on the account.",
		"exclude_any_tags": "Skip messages with any of these tag names at arrival, even when an included tag matches. Requires supports_message_tags on the account.",
	} {
		props[key] = map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}, "minItems": 1, "description": description}
	}
	return schema
}

var inboxEvent = definition{
	Name: eventName, Description: "A new incoming message in the subscribed Middlebird account. Use inbox_get_messages with the conversation_id to read it.", Delivery: []string{"webhook"},
	Input:   eventFilterSchema(),
	Payload: object(map[string]string{"conversation_id": "Middlebird conversation ID.", "message_id": "Middlebird message ID."}, "conversation_id", "message_id"),
}

var tagEvent = definition{Name: tagEventName, Description: "A tracked incoming message already in the account gains one or more specified tags.", Delivery: []string{"webhook"}, Input: map[string]any{"type": "object", "additionalProperties": false, "required": []string{"account", "include_any_tags"}, "properties": map[string]any{"account": map[string]string{"type": "string", "description": "Exact account ID with message tag history support."}, "include_any_tags": map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}, "minItems": 1, "description": "Case-insensitive names of tags whose addition should trigger this event."}}}, Payload: inboxEvent.Payload}

func principal(ctx context.Context) string {
	if info := auth.TokenInfoFromContext(ctx); info != nil {
		id, _ := info.Extra[middlebirdauth.TokenIDContextKey].(string)
		return id
	}
	return ""
}

// SDK v1.8 supports custom methods but its typed discovery capabilities do
// not yet have the top-level events field. Decorate just the discovery result.
type wireDiscovery struct {
	mcp.Result
	modern     bool
	capability json.RawMessage
}

// WithEventCapability adds the wire-level capability to a successful SDK handshake.
func WithEventCapability(result mcp.Result, method string, capability json.RawMessage) mcp.Result {
	return &wireDiscovery{Result: result, modern: method == "server/discover", capability: capability}
}

func (d *wireDiscovery) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(d.Result)
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	if err = json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	var caps map[string]json.RawMessage
	if err = json.Unmarshal(obj["capabilities"], &caps); err != nil {
		return nil, err
	}
	caps["events"] = d.capability
	obj["capabilities"], err = json.Marshal(caps)
	if err != nil {
		return nil, err
	}
	if d.modern {
		obj["resultType"] = json.RawMessage(`"complete"`)
	}
	return json.Marshal(obj)
}

// Register installs discovery and subscription handlers on the authenticated MCP server.
func (s *Service) Register(server *mcp.Server) error {
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if err == nil && (method == "initialize" || method == "server/discover") {
				return WithEventCapability(result, method, json.RawMessage("{}")), nil
			}
			return result, err
		}
	})
	if err := mcp.AddReceivingCustomMethod(server, "events/list", func(ctx context.Context, _ *mcp.ServerSession, _ *mcp.ParamsBase) (*definitions, error) {
		out := &definitions{Events: []definition{}}
		if info := auth.TokenInfoFromContext(ctx); info != nil && slices.ContainsFunc(messaging.NetworkOrder, func(network string) bool { return canRead(info.Scopes, network) }) {
			out.Events = append(out.Events, inboxEvent)
			if canRead(info.Scopes, "gmail") {
				out.Events = append(out.Events, tagEvent)
			}
		}
		return out, nil
	}); err != nil {
		return err
	}
	if err := mcp.AddReceivingCustomMethod(server, "events/subscribe", func(ctx context.Context, _ *mcp.ServerSession, p *rpcParams) (*rpcSubscription, error) {
		r, err := s.subscribe(ctx, principal(ctx), p.subscriptionRequest)
		if errors.Is(err, errVerify) {
			return nil, &jsonrpc.Error{Code: -32015, Message: "Callback verification failed", Data: json.RawMessage(`{"reason":"challenge_failed"}`)}
		}
		if err != nil {
			return nil, err
		}
		return &rpcSubscription{subscriptionResult: r}, nil
	}); err != nil {
		return err
	}
	return mcp.AddReceivingCustomMethod(server, "events/unsubscribe", func(ctx context.Context, _ *mcp.ServerSession, p *rpcParams) (*mcp.ResultBase, error) {
		return &mcp.ResultBase{}, s.unsubscribe(ctx, principal(ctx), p.subscriptionRequest)
	})
}
