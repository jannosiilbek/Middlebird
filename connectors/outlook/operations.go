package outlook

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

type sendInput struct {
	Account        string   `json:"account" jsonschema:"Explicit Outlook mailbox alias or account ID from inbox_list_accounts, such as outlook:work."`
	To             []string `json:"to,omitempty" jsonschema:"Primary recipients as email addresses or Name <address>."`
	Cc             []string `json:"cc,omitempty" jsonschema:"Visible copy recipients as email addresses or Name <address>."`
	Bcc            []string `json:"bcc,omitempty" jsonschema:"Blind copy recipients as email addresses or Name <address>."`
	Subject        string   `json:"subject" jsonschema:"Subject of the new email."`
	Text           string   `json:"text" jsonschema:"Plain-text body to send from the selected account."`
	IdempotencyKey string   `json:"idempotency_key" jsonschema:"Unique key for this send. Reuse it with the same input when retrying."`
}

type sendOutput struct {
	Accepted  bool `json:"accepted" jsonschema:"Microsoft Graph accepted the request for processing."`
	Duplicate bool `json:"duplicate" jsonschema:"This request was already accepted with the same key."`
}

type markReadInput struct {
	Account   string `json:"account" jsonschema:"Explicit Outlook mailbox alias or account ID from inbox_list_accounts."`
	MessageID string `json:"message_id" jsonschema:"Indexed Outlook message ID in that account, from inbox_get_messages."`
	Read      bool   `json:"read" jsonschema:"True to mark the message read, false to mark it unread."`
}

type markReadOutput struct {
	MessageID string `json:"message_id" jsonschema:"The Outlook message whose read state was set."`
	Read      bool   `json:"read" jsonschema:"The new read state confirmed by Outlook."`
}

// Operations exposes mailbox-scoped Outlook compose and read-state changes.
func (c *Connector) Operations() []api.Operation {
	return []api.Operation{
		api.New(api.Spec{Name: "outlook_send_message", Title: "Send an Outlook email", Route: "POST /v1/outlook/accounts/{account}/messages",
			Description: "Composes and submits a plain-text email from the selected Outlook mailbox to the specified recipients. Requires sending to be enabled for that mailbox. A successful response means Microsoft Graph accepted the request for processing. Reuse the same idempotency key and input after a lost response. If the result is uncertain, check Sent Items before attempting another send.",
			Input:       api.Schema[sendInput](api.Required("account", "subject", "text", "idempotency_key")), Scope: ID + ":send", Effect: api.Write(false, true),
		}, c.sendMessage),
		api.New(api.Spec{Name: "outlook_mark_read", Title: "Set an Outlook message's read state", Route: "PATCH /v1/outlook/accounts/{account}/messages/{message_id}",
			Description: "Marks one indexed Outlook message read or unread in the explicitly selected mailbox and updates its local index. Requires mailbox changes to be enabled. For all indexed messages in a conversation use inbox_update_conversations.",
			Input:       api.Schema[markReadInput](api.Required("account", "message_id", "read")), Scope: ID + ":write", Effect: api.Write(false, true),
		}, c.markMessage),
	}
}

func mailboxAlias(ref string) (string, error) {
	alias := strings.TrimPrefix(ref, ID+":")
	if !email.ValidAlias(alias) {
		return "", api.Invalid("give an Outlook mailbox alias or outlook:<alias> from inbox_list_accounts")
	}
	return alias, nil
}

func (c *Connector) sendMessage(ctx context.Context, in sendInput) (sendOutput, string, error) {
	alias, err := mailboxAlias(in.Account)
	if err != nil {
		return sendOutput{}, "", err
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" || strings.TrimSpace(in.Text) == "" {
		return sendOutput{}, "", api.Invalid("give a nonempty idempotency_key and plain-text body")
	}
	to, err := email.ParseRecipients("to", in.To)
	if err != nil {
		return sendOutput{}, "", err
	}
	cc, err := email.ParseRecipients("cc", in.Cc)
	if err != nil {
		return sendOutput{}, "", err
	}
	bcc, err := email.ParseRecipients("bcc", in.Bcc)
	if err != nil {
		return sendOutput{}, "", err
	}
	if len(to)+len(cc)+len(bcc) == 0 {
		return sendOutput{}, "", api.Invalid("give at least one to, cc or bcc recipient")
	}
	a, cli, err := c.account(ctx, alias)
	if err != nil {
		return sendOutput{}, "", err
	}
	if !a.Send {
		return sendOutput{}, "", api.PermissionDenied("this Outlook account has not enabled sending")
	}
	in.Account = alias
	dup, err := c.submit(ctx, a, in.IdempotencyKey, in, func() error { return cli.Send(ctx, to, cc, bcc, in.Subject, in.Text) })
	if err != nil {
		return sendOutput{}, "", err
	}
	return sendOutput{Accepted: true, Duplicate: dup}, "Outlook accepted the email for processing.", nil
}

func (c *Connector) markMessage(ctx context.Context, in markReadInput) (markReadOutput, string, error) {
	alias, err := mailboxAlias(in.Account)
	if err != nil {
		return markReadOutput{}, "", err
	}
	p, err := outlookID(in.MessageID, true)
	if err != nil || p.Alias != alias {
		return markReadOutput{}, "", api.Invalid("message_id must belong to the selected Outlook account")
	}
	a, cli, err := c.account(ctx, alias)
	if err != nil {
		return markReadOutput{}, "", err
	}
	if !a.Write {
		return markReadOutput{}, "", api.PermissionDenied("this Outlook account has not enabled mailbox changes")
	}
	m, err := c.store.GetMessage(ctx, in.MessageID)
	if errors.Is(err, email.ErrNotFound) {
		return markReadOutput{}, "", api.NotFound("message is not indexed in the selected Outlook account")
	}
	if err != nil {
		return markReadOutput{}, "", err
	}
	if err := c.setRead(ctx, cli, p.AccountID(), m, in.Read); err != nil {
		return markReadOutput{}, "", err
	}
	return markReadOutput{MessageID: in.MessageID, Read: in.Read}, "", nil
}

// submit reserves a key before dispatch and only records acceptance after Graph
// acknowledges. A crash or uncertain response leaves the reservation in place.
func (c *Connector) submit(ctx context.Context, a Account, key string, input any, dispatch func() error) (bool, error) {
	if key != "" && (strings.TrimSpace(key) == "" || len(key) > 256) {
		return false, api.Invalid("idempotency_key must contain 1 to 256 bytes")
	}
	var record, digest string
	if key != "" {
		body, err := json.Marshal(input)
		if err != nil {
			return false, err
		}
		record = fmt.Sprintf("outlook:%s/send/%x", a.Alias, sha256.Sum256([]byte(a.Owner+"\x00"+key)))
		digest = fmt.Sprintf("%x", sha256.Sum256(body))
		var reserved bool
		err = c.store.Index().Batch(ctx, func(b *messaging.Batch) error {
			var err error
			reserved, err = b.ReserveMeta(ctx, record, "pending:"+digest)
			return err
		})
		if err != nil {
			return false, err
		}
		if !reserved {
			prev, err := c.store.Meta(ctx, record)
			if err != nil {
				return false, err
			}
			if prev == "accepted:"+digest {
				return true, nil
			}
			if prev == "pending:"+digest {
				return false, api.Conflict("this send is running or its outcome is uncertain; check Sent Items before sending again")
			}
			return false, api.Conflict("this Outlook idempotency key is already associated with another request")
		}
	}
	if err := dispatch(); err != nil {
		var ge *graphHTTPError
		rejected := errors.Is(err, errNotSubmitted) || api.KindOf(err) == api.KindInvalid || api.KindOf(err) == api.KindNotFound ||
			(errors.As(err, &ge) && ge.Status >= 400 && ge.Status < 500 && ge.Status != 408)
		if rejected {
			if key != "" {
				cleanup := context.WithoutCancel(ctx)
				cerr := c.store.Index().Batch(cleanup, func(b *messaging.Batch) error { return b.ReleaseMeta(cleanup, record) })
				return false, errors.Join(err, cerr)
			}
			return false, err
		}
		return false, fmt.Errorf("the Outlook send outcome is uncertain; check Sent Items before retrying: %w", err)
	}
	if key != "" {
		if err := c.store.SetMeta(context.WithoutCancel(ctx), record, "accepted:"+digest); err != nil {
			return false, fmt.Errorf("saving the receipt failed after Outlook accepted this send; check Sent Items before retrying: %w", err)
		}
	}
	return false, nil
}
