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

// sendReceipt keeps the original JSON layout used to fingerprint Outlook sends.
type sendReceipt struct {
	Account        string   `json:"account"`
	To             []string `json:"to,omitempty"`
	Cc             []string `json:"cc,omitempty"`
	Bcc            []string `json:"bcc,omitempty"`
	Subject        string   `json:"subject"`
	Text           string   `json:"text"`
	IdempotencyKey string   `json:"idempotency_key"`
}

// MailNetwork names this provider for qualified account routing.
func (*Connector) MailNetwork() string { return ID }

// MailWritesReady reports whether the running connector has a mailbox with
// a configured Graph client and an explicit write or send grant.
func (c *Connector) MailWritesReady(access string) bool {
	for _, box := range c.boxes {
		if box.client != nil && ((access == "write" && box.account.Write) || (access == "send" && box.account.Send)) {
			return true
		}
	}
	return false
}

// SubmitMail submits a new plain-text message. Keep the receipt fingerprint
// identical to previous Outlook versions so an existing key still deduplicates.
func (c *Connector) SubmitMail(ctx context.Context, in email.SendMessageInput) (bool, error) {
	alias, ok := strings.CutPrefix(in.Account, ID+":")
	if !ok || !email.ValidAlias(alias) {
		return false, api.Invalid("give an explicitly qualified Outlook mailbox such as outlook:work")
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" || strings.TrimSpace(in.Text) == "" {
		return false, api.Invalid("give a nonempty idempotency_key and plain-text body")
	}
	to, err := email.ParseRecipients("to", in.To)
	if err != nil {
		return false, err
	}
	cc, err := email.ParseRecipients("cc", in.Cc)
	if err != nil {
		return false, err
	}
	bcc, err := email.ParseRecipients("bcc", in.Bcc)
	if err != nil {
		return false, err
	}
	if len(to)+len(cc)+len(bcc) == 0 {
		return false, api.Invalid("give at least one to, cc or bcc recipient")
	}
	a, cli, err := c.account(ctx, alias)
	if err != nil {
		return false, err
	}
	if !a.Send {
		return false, api.PermissionDenied("this Outlook account has not enabled sending")
	}
	receipt := sendReceipt{Account: alias, To: in.To, Cc: in.Cc, Bcc: in.Bcc, Subject: in.Subject, Text: in.Text, IdempotencyKey: in.IdempotencyKey}
	return c.submit(ctx, a, in.IdempotencyKey, receipt, func() error { return cli.Send(ctx, to, cc, bcc, in.Subject, in.Text) })
}

// SetMailRead validates the complete selection before any PATCH. A thread
// selects its indexed messages; a message ID always selects just that item.
func (c *Connector) SetMailRead(ctx context.Context, ids []string, read bool) (email.UpdateMessagesOutput, string, error) {
	out := email.UpdateMessagesOutput{Updated: []email.UpdatedInfo{}, Failed: []string{}}
	targets := make([]email.ParsedID, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		p, err := email.ParseID(id)
		if err != nil || p.Network != ID || p.Thread == "" || !email.ValidAlias(p.Alias) {
			return out, "", api.Invalid("expected an indexed Outlook thread or message ID")
		}
		if len(targets) > 0 && p.Alias != targets[0].Alias {
			return out, "", api.Invalid("use a separate call for each Outlook account")
		}
		if !seen[id] {
			targets = append(targets, p)
			seen[id] = true
		}
	}
	if len(targets) == 0 {
		return out, "", api.Invalid("give at least one Outlook thread or message ID")
	}
	a, cli, err := c.account(ctx, targets[0].Alias)
	if err != nil {
		return out, "", err
	}
	if !a.Write {
		return out, "", api.PermissionDenied("this Outlook account has not enabled mailbox changes")
	}
	members := make([][]email.Message, len(targets))
	for i, p := range targets {
		if p.Message == "" {
			members[i], err = c.store.ThreadMessages(ctx, p.ThreadID())
		} else {
			var m email.Message
			m, err = c.store.GetMessage(ctx, email.MessageID(p.ThreadID(), p.Message))
			members[i] = []email.Message{m}
		}
		if errors.Is(err, email.ErrNotFound) || (err == nil && len(members[i]) == 0) {
			return out, "", api.NotFound("target is outside the indexed Outlook mailbox")
		}
		if err != nil {
			return out, "", err
		}
		for _, m := range members[i] {
			if m.Deleted || m.NativeID == "" || m.ThreadID != p.ThreadID() || m.AccountID != p.AccountID() {
				return out, "", api.NotFound("message is outside the selected Outlook mailbox")
			}
		}
	}
	for i, p := range targets {
		u, err := c.markReadTarget(ctx, cli, p, members[i], read)
		if err != nil {
			out.Failed = append(out.Failed, u.ID+": "+err.Error())
			continue
		}
		out.Updated = append(out.Updated, u)
	}
	return out, fmt.Sprintf("Updated %d, failed %d.", len(out.Updated), len(out.Failed)), nil
}

func (c *Connector) markReadTarget(ctx context.Context, cli *graphClient, p email.ParsedID, msgs []email.Message, read bool) (email.UpdatedInfo, error) {
	u := email.UpdatedInfo{ID: p.ThreadID(), Labels: []string{}}
	if p.Message != "" {
		u.ID = email.MessageID(u.ID, p.Message)
	}
	for i, m := range msgs {
		if err := c.setRead(ctx, cli, p.AccountID(), m, read); err != nil {
			return u, fmt.Errorf("updated %d of %d indexed messages: %w", i, len(msgs), err)
		}
	}
	if p.Message != "" {
		m, err := c.store.GetMessage(ctx, u.ID)
		if err != nil {
			return u, err
		}
		u.Labels = append(u.Labels, m.Labels...)
		u.Unread = m.Unread
		u.Starred = m.Starred
	} else {
		t, err := c.store.GetThread(ctx, u.ID)
		if err != nil {
			return u, err
		}
		u.Labels = append(u.Labels, t.Labels...)
		u.Unread = t.UnreadCount > 0
		u.Starred = t.Starred
	}
	return u, nil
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
