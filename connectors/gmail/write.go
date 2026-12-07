package gmail

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/google"
)

const (
	// ScopeSend allows sending email and drafts and unsubscribing, like email:send.
	ScopeSend = "gmail:send"
	// ScopeWrite allows changing the mailbox, like email:write: drafts, labels,
	// read state, archive and trash.
	ScopeWrite = "gmail:write"

	// maxAttachmentBytes is Gmail's limit for the attachments of one email.
	maxAttachmentBytes = 25 << 20
)

// mailer implements email.Mailer on the Gmail API.
type mailer struct{ c *Connector }

// fetch reads a message the API just wrote, as the index stores it.
func (m mailer) fetch(ctx context.Context, cli api, a email.Account, id string) (email.Message, error) {
	full, err := cli.GetMessage(ctx, id, "full")
	if err != nil {
		return email.Message{}, fmt.Errorf("done, but reading it back failed: %w", err)
	}
	return convert(ctx, a.ID, full, func(ctx context.Context, att string) ([]byte, error) { return cli.Attachment(ctx, id, att) }), nil
}

func (m mailer) Send(ctx context.Context, a email.Account, raw []byte, thread string) (email.Message, error) {
	cli, err := m.c.liveAPI(a)
	if err != nil {
		return email.Message{}, err
	}
	sent, err := cli.Send(ctx, raw, thread)
	if err != nil {
		return email.Message{}, err
	}
	return m.fetch(ctx, cli, a, sent.Id)
}

func (m mailer) CreateDraft(ctx context.Context, a email.Account, raw []byte, thread string) (email.Message, error) {
	cli, err := m.c.liveAPI(a)
	if err != nil {
		return email.Message{}, err
	}
	d, err := cli.CreateDraft(ctx, raw, thread)
	if err != nil {
		return email.Message{}, err
	}
	return m.fetch(ctx, cli, a, d.Message.Id)
}

// draftID finds the draft whose message is messageID.
func draftID(ctx context.Context, cli api, messageID string) (string, error) {
	page := ""
	for {
		r, err := cli.ListDrafts(ctx, page, listPageSize)
		if err != nil {
			return "", err
		}
		for _, d := range r.Drafts {
			if d.Message != nil && d.Message.Id == messageID {
				return d.Id, nil
			}
		}
		if page = r.NextPageToken; page == "" {
			return "", errors.New("no such draft in Gmail (it may have been sent or deleted)")
		}
	}
}

// draft is the live client of a and the draft ID of message messageID.
func (m mailer) draft(ctx context.Context, a email.Account, messageID string) (api, string, error) {
	cli, err := m.c.liveAPI(a)
	if err != nil {
		return nil, "", err
	}
	id, err := draftID(ctx, cli, messageID)
	return cli, id, err
}

func (m mailer) UpdateDraft(ctx context.Context, a email.Account, messageID string, raw []byte, thread string) (email.Message, error) {
	cli, id, err := m.draft(ctx, a, messageID)
	if err != nil {
		return email.Message{}, err
	}
	d, err := cli.UpdateDraft(ctx, id, raw, thread)
	if err != nil {
		return email.Message{}, err
	}
	return m.fetch(ctx, cli, a, d.Message.Id)
}

func (m mailer) DeleteDraft(ctx context.Context, a email.Account, messageID string) error {
	cli, id, err := m.draft(ctx, a, messageID)
	if err != nil {
		return err
	}
	return cli.DeleteDraft(ctx, id)
}

func (m mailer) SendDraft(ctx context.Context, a email.Account, messageID string) (email.Message, error) {
	cli, id, err := m.draft(ctx, a, messageID)
	if err != nil {
		return email.Message{}, err
	}
	sent, err := cli.SendDraft(ctx, id)
	if err != nil {
		return email.Message{}, err
	}
	return m.fetch(ctx, cli, a, sent.Id)
}

func (m mailer) Modify(ctx context.Context, a email.Account, target email.ParsedID, ch email.LabelChange) error {
	cli, err := m.c.liveAPI(a)
	if err != nil {
		return err
	}
	if ch.Trash != nil {
		if err := cli.Trash(ctx, target.Thread, target.Message, *ch.Trash); err != nil {
			return explainNotFound(err)
		}
	}
	if len(ch.Add) == 0 && len(ch.Remove) == 0 {
		return nil
	}
	if target.Message != "" {
		err = cli.ModifyMessage(ctx, target.Message, ch.Add, ch.Remove)
	} else {
		err = cli.ModifyThread(ctx, target.Thread, ch.Add, ch.Remove)
	}
	return explainNotFound(err)
}

// CreateLabel creates name and any missing parent (Gmail nests labels by
// the / in their names).
func (m mailer) CreateLabel(ctx context.Context, a email.Account, name string) (email.Label, error) {
	cli, err := m.c.liveAPI(a)
	if err != nil {
		return email.Label{}, err
	}
	ls, err := cli.Labels(ctx)
	if err != nil {
		return email.Label{}, err
	}
	have := map[string]bool{}
	for _, l := range ls {
		have[strings.ToLower(l.Name)] = true
	}
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		parent := strings.Join(parts[:i], "/")
		if have[strings.ToLower(parent)] {
			continue
		}
		pl, err := cli.CreateLabel(ctx, parent)
		if err != nil {
			return email.Label{}, fmt.Errorf("creating parent label %q: %w", parent, err)
		}
		_ = m.c.store.PutLabel(ctx, a.ID, email.Label{NativeID: pl.Id, Name: pl.Name, Type: "user"})
	}
	l, err := cli.CreateLabel(ctx, name)
	if err != nil {
		return email.Label{}, err
	}
	return email.Label{NativeID: l.Id, Name: l.Name, Type: "user"}, nil
}

func explainNotFound(err error) error {
	if google.IsNotFound(err) {
		return errors.New("no such thread or message in Gmail")
	}
	return err
}

var _ email.Mailer = mailer{}
