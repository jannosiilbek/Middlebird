package email

import (
	"context"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// MailWriter is a mailbox provider that accepts plain-text submissions and
// changes read state on indexed mail through the shared email operations.
type MailWriter interface {
	MailNetwork() string
	MailWritesReady(access string) bool
	SubmitMail(context.Context, SendMessageInput) (duplicate bool, err error)
	SetMailRead(context.Context, []string, bool) (UpdateMessagesOutput, string, error)
}

// Submission is either the indexed Gmail message or acknowledgement from an
// asynchronous provider. Gmail's original response fields retain their shape.
type Submission struct {
	Message   *MessageInfo `json:"message,omitempty" jsonschema:"The sent message when the provider returned it for indexing."`
	Accepted  bool         `json:"accepted,omitempty" jsonschema:"The provider accepted submission for processing without a sent message receipt."`
	Duplicate bool         `json:"duplicate" jsonschema:"True when this idempotency key matched a previously submitted request."`
}

// targetWriter authorizes the target after operation discovery. Existing
// email grants cover the original provider. Other mailboxes require the
// corresponding provider grant even if the caller sees the shared tool.
func (c *ToolsConfig) targetWriter(ctx context.Context, network, access string, writers []MailWriter) (MailWriter, error) {
	own := network + ":" + access
	legacyGrant := network == c.Network && api.CallerAllows(ctx, ToolPrefix+":"+access)
	if !legacyGrant && !api.CallerAllows(ctx, own) {
		return nil, api.PermissionDenied("permission denied: this mailbox requires %s", own)
	}
	if network == c.Network {
		return nil, nil
	}
	for _, p := range writers {
		if p.MailNetwork() == network {
			return p, nil
		}
	}
	return nil, api.Invalid("unsupported mail provider %q", network)
}

func (c *ToolsConfig) submitMail(ctx context.Context, wc *WriteConfig, writers []MailWriter, in SendMessageInput) (Submission, string, error) {
	network := c.Network
	if source, alias, ok := strings.Cut(in.Account, ":"); ok {
		if !ValidAlias(alias) {
			return Submission{}, "", api.Invalid("account must be a provider-qualified mailbox such as outlook:work")
		}
		network = source
	}
	p, err := c.targetWriter(ctx, network, "send", writers)
	if err != nil {
		return Submission{}, "", err
	}
	if in.ForwardMessageID != "" {
		id, err := ParseID(in.ForwardMessageID)
		if err != nil || id.Network != network || id.Message == "" {
			return Submission{}, "", api.Invalid("forward_message_id must be a message in the selected provider")
		}
	}
	if p != nil {
		if in.ForwardMessageID != "" || in.From != "" || in.Signature != nil || len(in.Attachments) > 0 {
			return Submission{}, "", api.Invalid("%s compose supports plain text from the mailbox owner; omit forward_message_id, from, signature and attachments", network)
		}
		duplicate, err := p.SubmitMail(ctx, in)
		if err != nil {
			return Submission{}, "", err
		}
		return Submission{Accepted: true, Duplicate: duplicate}, connector.Text("The mailbox accepted the email for processing."), nil
	}
	out, summary, err := c.sendMessage(ctx, wc, in, ReplyInput{})
	if err != nil {
		return Submission{}, "", err
	}
	return Submission{Message: &out.Message, Duplicate: out.Duplicate}, connector.Text(summary), nil
}

func (c *ToolsConfig) updateMail(ctx context.Context, wc *WriteConfig, writers []MailWriter, in UpdateMessagesInput) (UpdateMessagesOutput, string, error) {
	if len(in.IDs) == 0 {
		return UpdateMessagesOutput{}, "", api.Invalid("give at least one thread or message ID")
	}
	// Historically malformed unqualified Gmail IDs are reported individually
	// in failed. Keep that contract when all targets use the original provider.
	sourceOf := func(id string) string {
		if source, _, ok := strings.Cut(id, ":"); ok {
			return source
		}
		return c.Network
	}
	network := sourceOf(in.IDs[0])
	for _, id := range in.IDs[1:] {
		if sourceOf(id) != network {
			return UpdateMessagesOutput{}, "", api.Invalid("use a separate email_update_messages call for each provider")
		}
	}
	p, err := c.targetWriter(ctx, network, "write", writers)
	if err != nil {
		return UpdateMessagesOutput{}, "", err
	}
	if p == nil {
		return c.updateMessages(ctx, wc, in)
	}
	if in.Read == nil || in.Starred != nil || in.Archived != nil || in.Trashed != nil || in.Spam != nil || len(in.AddLabels) > 0 || len(in.RemoveLabels) > 0 {
		return UpdateMessagesOutput{}, "", api.Invalid("%s supports only the read field on email_update_messages", network)
	}
	return p.SetMailRead(ctx, in.IDs, *in.Read)
}
