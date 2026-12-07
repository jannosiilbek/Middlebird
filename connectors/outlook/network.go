package outlook

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// outlookNetwork uses the indexed email reader. All provider writes go through
// the delegated Graph client belonging to the explicitly selected mailbox.
type outlookNetwork struct{ c *Connector }

func (c *Connector) network() messaging.Network { return outlookNetwork{c} }

func (outlookNetwork) Name() string         { return ID }
func (outlookNetwork) Title() string        { return "Outlook" }
func (outlookNetwork) AppURL(string) string { return "" }

func (n outlookNetwork) Accounts(ctx context.Context) ([]messaging.AccountStatus, error) {
	return n.c.statuses(ctx)
}

func (n outlookNetwork) AccountIdentity(ctx context.Context, id string) (messaging.AccountStatus, error) {
	alias, ok := strings.CutPrefix(id, ID+":")
	box := n.c.boxes[alias]
	if !ok || box == nil {
		return messaging.AccountStatus{}, api.NotFound("no Outlook account %q", id)
	}
	box.mu.RLock()
	defer box.mu.RUnlock()
	return box.status, nil
}

func outlookID(id string, message bool) (email.ParsedID, error) {
	p, err := email.ParseID(id)
	if err != nil || p.Network != ID || !email.ValidAlias(p.Alias) || p.Thread == "" || (p.Message != "") != message {
		if message {
			return email.ParsedID{}, api.Invalid("expected an Outlook message ID from the inbox")
		}
		return email.ParsedID{}, api.Invalid("expected an Outlook conversation ID from the inbox")
	}
	return p, nil
}

func (n outlookNetwork) Messages(ctx context.Context, req messaging.MessagesRequest) (messaging.MessagesResult, error) {
	p, err := outlookID(req.ConversationID, false)
	if err != nil {
		return messaging.MessagesResult{}, err
	}
	if _, err := n.AccountIdentity(ctx, p.AccountID()); err != nil {
		return messaging.MessagesResult{}, err
	}
	cfg := &email.ToolsConfig{
		Network: ID, Title: n.Title(), Store: n.c.store, LoginCommand: "middlebird outlook login",
		FetchThread: func(context.Context, email.Account, string) ([]email.Message, error) {
			return nil, api.NotFound("the conversation is outside the indexed Outlook folders")
		},
	}
	return email.Network(cfg, nil).Messages(ctx, req)
}

func (outlookNetwork) Attachment(context.Context, messaging.AttachmentRequest) (api.File, error) {
	return api.File{}, api.Precondition("Outlook attachment downloads are unavailable")
}

func (n outlookNetwork) Reply(ctx context.Context, req messaging.ReplyRequest) (messaging.ReplyResult, error) {
	p, err := outlookID(req.ConversationID, false)
	if err != nil {
		return messaging.ReplyResult{}, err
	}
	if req.ReplyAll || len(req.Attachments) > 0 || strings.TrimSpace(req.Text) == "" {
		return messaging.ReplyResult{}, api.Invalid("Outlook replies require plain text and follow the message’s Reply-To addresses or its sender")
	}
	if req.ReplyToMessageID != "" {
		ref, err := outlookID(req.ReplyToMessageID, true)
		if err != nil || ref.ThreadID() != req.ConversationID {
			return messaging.ReplyResult{}, api.Invalid("reply_to_message_id must belong to this Outlook conversation")
		}
	}
	a, cli, err := n.c.account(ctx, p.Alias)
	if err != nil {
		return messaging.ReplyResult{}, err
	}
	if !a.Send {
		return messaging.ReplyResult{}, api.PermissionDenied("this Outlook account has not enabled sending")
	}
	// The receipt identifies the caller's original request, even if a later
	// sync changes which message is newest before that request is repeated.
	dup, err := n.c.submit(ctx, a, req.IdempotencyKey, req, func() error {
		var m email.Message
		if req.ReplyToMessageID != "" {
			var err error
			m, err = n.c.store.GetMessage(ctx, req.ReplyToMessageID)
			if err != nil && !errors.Is(err, email.ErrNotFound) {
				return beforeSubmission(err)
			}
		} else {
			msgs, err := n.c.store.ThreadMessages(ctx, req.ConversationID)
			if err != nil {
				return beforeSubmission(err)
			}
			for i := len(msgs) - 1; i >= 0; i-- {
				if !slices.Contains(msgs[i].Labels, email.LabelDraft) {
					m = msgs[i]
					break
				}
			}
		}
		if m.NativeID == "" || m.Deleted || m.AccountID != p.AccountID() || m.ThreadID != req.ConversationID || slices.Contains(m.Labels, email.LabelDraft) {
			return api.NotFound("no indexed Outlook message to reply to in this conversation")
		}
		if strings.EqualFold(a.Email, m.From.Email) {
			return api.Invalid("the selected Outlook message is yours; select an incoming reply_to_message_id")
		}
		return cli.Reply(ctx, m.NativeID, req.Text)
	})
	if err != nil {
		return messaging.ReplyResult{}, err
	}
	return messaging.ReplyResult{Accepted: true, Duplicate: dup, Summary: "Outlook accepted the reply for processing."}, nil
}

// Update applies read state to the indexed members of this conversation.
// Each successful Graph PATCH is reflected locally, even if a later one fails.
func (n outlookNetwork) Update(ctx context.Context, req messaging.UpdateRequest) (messaging.ConversationInfo, error) {
	p, err := outlookID(req.ConversationID, false)
	if err != nil {
		return messaging.ConversationInfo{}, err
	}
	if req.Read == nil || req.Archived != nil {
		return messaging.ConversationInfo{}, api.Invalid("Outlook conversation updates support read or unread only")
	}
	a, cli, err := n.c.account(ctx, p.Alias)
	if err != nil {
		return messaging.ConversationInfo{}, err
	}
	if !a.Write {
		return messaging.ConversationInfo{}, api.PermissionDenied("this Outlook account has not enabled mailbox changes")
	}
	msgs, err := n.c.store.ThreadMessages(ctx, req.ConversationID)
	if err != nil {
		return messaging.ConversationInfo{}, err
	}
	if len(msgs) == 0 {
		return messaging.ConversationInfo{}, api.NotFound("no indexed Outlook messages in the conversation")
	}
	for i, m := range msgs {
		if err := n.c.setRead(ctx, cli, p.AccountID(), m, *req.Read); err != nil {
			return messaging.ConversationInfo{}, fmt.Errorf("updated %d of %d indexed messages: %w", i, len(msgs), err)
		}
	}
	conv, err := n.c.store.Index().GetConversation(ctx, req.ConversationID)
	return messaging.ConversationInfoOf(conv), err
}

func (c *Connector) setRead(ctx context.Context, cli *graphClient, account string, m email.Message, read bool) error {
	if m.AccountID != account || m.Deleted || m.NativeID == "" {
		return api.NotFound("message is not indexed in the selected Outlook account")
	}
	if err := cli.MarkRead(ctx, m.NativeID, read); err != nil {
		return err
	}
	var add, remove []string
	if read {
		remove = []string{email.LabelUnread}
	} else {
		add = []string{email.LabelUnread}
	}
	_, err := c.store.ModifyLabels(ctx, m.ID, add, remove)
	if err != nil {
		return fmt.Errorf("unable to update the local index after Outlook updated the message: %w", err)
	}
	return nil
}
