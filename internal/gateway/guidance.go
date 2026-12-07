package gateway

import (
	"context"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The catalog is authoritative even when a client caches its handshake and the
// user's grants subsequently change.
const basicInstructions = "Use the tools listed for this connection. Follow-up operations mentioned in tool descriptions may need separate access. Each call is audited. Times are RFC 3339 unless a field says otherwise."

// Each hint has exactly one callable prerequisite. Avoid naming related tools
// from another domain or scope in the same hint.
var taskHints = []struct{ tool, purpose string }{
	{"inbox_search", "find a message by words or meaning across accessible conversations"},
	{"inbox_list_conversations", "find a chat by name; for unread use status=unread, for people awaiting a reply use status=awaiting_reply"},
	{"inbox_find_similar", "find messages like a known message by message ID"},
	{"inbox_get_updates", "follow message changes from a cursor; to include earlier changes on the first call, supply since"},
	{"inbox_get_messages", "read a thread by conversation ID or a person's history by name, email or handle; ask if the match is ambiguous"},
	{"inbox_list_accounts", "check connected accounts, sync coverage and account capabilities"},
	{"inbox_reply", "reply in the conversation the user selected"},
	{"email_send_message", "compose a new email from an authorized mailbox when the user asks to send"},
	{"email_search_threads", "search Gmail beyond the local index with a native mailbox query"},
	{"email_update_messages", "change selected mail, including read state"},
	{"email_create_draft", "save a Gmail draft for review without sending"},
	{"contacts_list_contacts", "resolve an ambiguous person across accounts"},
	{"todo_list_tasks", "find open or overdue tasks"},
	{"calendar_list_events", "read the agenda"},
	{"calendar_find_free_time", "find an available time slot"},
	{"inbox_preview_event_filter", "preview a notification filter for one account without subscribing"},
}

func (g *Gateway) instructions(ctx context.Context, endpoint string, who api.Caller) string {
	var b strings.Builder
	b.WriteString(basicInstructions)
	for _, hint := range taskHints {
		r, ok := g.registrations[hint.tool]
		if !ok || (endpoint != "" && endpoint != r.owner) || !r.visible(ctx, who) {
			continue
		}
		b.WriteString("\n- " + hint.tool + ": " + hint.purpose + ".")
		if hint.tool == "inbox_preview_event_filter" && g.opts.InboxEvents != nil {
			b.WriteString(" For future notifications, use the client's MCP Events subscription flow.")
		}
	}
	return b.String()
}

func (g *Gateway) guide(endpoint string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			res, err := next(ctx, method, req)
			if err == nil && (method == "initialize" || method == "server/discover") {
				setInstructions(res, g.instructions(ctx, endpoint, g.callerOf(req)))
			}
			return res, err
		}
	}
}

func setInstructions(result mcp.Result, instructions string) {
	switch r := result.(type) {
	case *mcp.InitializeResult:
		r.Instructions = instructions
	case *mcp.DiscoverResult:
		r.Instructions = instructions
	}
}
