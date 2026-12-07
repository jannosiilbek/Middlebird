package inbox

import (
	"context"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// ScopeSend allows answering on every network through inbox_reply; a
// network's own <network>:send allows just that network.
const ScopeSend = "inbox:send"

// ReplyInput is the input of inbox_reply.
type ReplyInput struct {
	ConversationID   string                `json:"conversation_id" jsonschema:"ID of a conversation from inbox_list_conversations or inbox_search: a chat, group or email thread on any network."`
	Text             string                `json:"text,omitempty" jsonschema:"The reply text. Required unless attachments are given."`
	ReplyToMessageID string                `json:"reply_to_message_id,omitempty" jsonschema:"ID of the message in that conversation to answer (shown as a quoted reply in chats). Email: default the thread's latest message."`
	ReplyAll         bool                  `json:"reply_all,omitempty" jsonschema:"Gmail only: answer everyone on the message, not only its sender. Chat messages always reach the whole conversation."`
	Attachments      []connector.FileInput `json:"attachments,omitempty" jsonschema:"Local files to send with Gmail or supported chats. Outlook supports plain text only."`
	IdempotencyKey   string                `json:"idempotency_key,omitempty" jsonschema:"Optional unique key for this reply (e.g. a UUID). Retry with the same key to avoid sending again. Outlook can confirm acceptance without a message ID."`
}

// ReplyOutput is the output of inbox_reply, shaped like email_send_message's.
type ReplyOutput struct {
	Message   *messaging.MessageInfo `json:"message,omitempty" jsonschema:"The sent message when the provider returned a receipt."`
	Accepted  bool                   `json:"accepted,omitempty" jsonschema:"True when the provider accepted submission asynchronously without confirming delivery."`
	Duplicate bool                   `json:"duplicate" jsonschema:"True if idempotency_key matched an earlier send."`
}

func (c *Connector) replyOp() api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_reply",
		Route: "POST /v1/inbox/conversations/{conversation_id}/replies",
		Title: "Reply in any conversation",
		Description: "Answers a conversation on any network (WhatsApp, Telegram, iMessage, Messenger, LinkedIn, Slack chats, Gmail and Outlook threads) as the user, " +
			"through that network's connector, with its checks: only send what the user asked for because it cannot be unsent through Middlebird. " +
			"Take conversation_id from inbox_list_conversations (e.g. status=awaiting_reply) or inbox_search. Outlook accepts plain text and replies to every address in the selected message's email.reply_to, or to the sender when absent. " +
			"Needs inbox:send, or the network's own send scope (e.g. whatsapp:send). Returns the sent message when available. Outlook returns accepted=true while Graph processes the submission.",
		Effect: api.Write(false, false),
		Input: api.Schema[ReplyInput](func(s *jsonschema.Schema) {
			api.Required("conversation_id")(s)
			if a := s.Properties["attachments"]; a != nil && a.Items != nil {
				api.Required("path")(a.Items)
			}
		}),
		Scope: ScopeSend,
		MCPAvailable: func(ctx context.Context, who api.Caller) bool {
			return anyLiveNetwork(who, "send", func(n messaging.Network) bool {
				p, ok := n.(interface{ ReplyReady(context.Context) bool })
				return ok && p.ReplyReady(ctx)
			})
		},
	}, c.reply).WithAnyOf(messaging.NetworkScopes("send")...)
}

func (c *Connector) reply(ctx context.Context, in ReplyInput) (ReplyOutput, string, error) {
	r, err := writable(ctx, in.ConversationID, "send", ScopeSend, "answering on %s")
	if err != nil {
		return ReplyOutput{}, "", err
	}
	req := messaging.ReplyRequest{ConversationID: in.ConversationID, Text: in.Text, ReplyToMessageID: in.ReplyToMessageID, ReplyAll: in.ReplyAll, IdempotencyKey: in.IdempotencyKey}
	for _, a := range in.Attachments {
		req.Attachments = append(req.Attachments, a.Path)
	}
	res, err := r.Reply(ctx, req)
	if err != nil {
		return ReplyOutput{}, "", err
	}
	out := ReplyOutput{Accepted: res.Accepted, Duplicate: res.Duplicate}
	if !res.Accepted {
		out.Message = &res.Message
	}
	return out, connector.Text(res.Summary), nil
}

// running lists the running networks, in inbox order.
func running() string {
	var names []string
	for _, n := range messaging.Networks.All() {
		names = append(names, n.Name())
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}
