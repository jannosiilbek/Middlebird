package inbox

import (
	"context"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// GetAttachmentInput is the input of inbox_get_attachment.
type GetAttachmentInput struct {
	MessageID string `json:"message_id" jsonschema:"ID of a message with media or attachments, from inbox_get_messages or inbox_search."`
	Index     int    `json:"index,omitempty" jsonschema:"Email: which attachment, counting from 0 in the order of email.attachments. Chat messages have one; leave it out."`
}

func (c *Connector) attachmentOp(read []string) api.Operation {
	return api.New(api.Spec{
		Name:  "inbox_get_attachment",
		Route: "GET /v1/inbox/messages/{message_id}/attachment",
		Title: "Download an attachment",
		Description: "Downloads a file from a connected account that reports can_download_attachments: a chat message's photo, video, voice message or document (its media), or an email's attachment by index. " +
			"It is fetched from the network at once (iMessage reads it from the Mac's disk), up to 50 MB. " +
			"MCP clients get images and audio as such and other files as an embedded resource; the HTTP API answers with the file itself. " +
			"Messenger, LinkedIn, Slack and Outlook attachments cannot be downloaded through Middlebird.",
		MCPAvailable: attachmentAvailable,
		Effect:       api.Read(true),
		Input:        api.Schema[GetAttachmentInput](api.Refine(api.Required("message_id"), api.Bounds("index", 0, 1000, 0))),
		Scope:        ScopeRead,
	}, c.getAttachment).WithAnyOf(read...)
}

// Only advertise a live download if at least one readable provider can serve
// it. Historical messages remain searchable when their provider is offline.
func attachmentAvailable(ctx context.Context, who api.Caller) bool {
	return anyLiveNetwork(who, "read", func(n messaging.Network) bool {
		p, ok := n.(interface{ AttachmentDownloadsReady(context.Context) bool })
		return ok && p.AttachmentDownloadsReady(ctx)
	})
}

func anyLiveNetwork(who api.Caller, access string, ready func(messaging.Network) bool) bool {
	for _, n := range messaging.Networks.All() {
		if (who.Allows("inbox:"+access) || who.Allows(n.Name()+":"+access)) && ready(n) {
			return true
		}
	}
	return false
}

func (c *Connector) getAttachment(ctx context.Context, in GetAttachmentInput) (api.File, string, error) {
	r, err := network(ctx, in.MessageID)
	if err != nil {
		return api.File{}, "", err
	}
	f, err := r.Attachment(ctx, messaging.AttachmentRequest{MessageID: in.MessageID, Index: in.Index})
	if err != nil {
		return api.File{}, "", err
	}
	return f, connector.Text(f.Summary()), nil
}
