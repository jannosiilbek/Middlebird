package gmail

import (
	"context"
	"errors"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/email"
)

type mailboxLists struct{ c *Connector }

func (l mailboxLists) DraftPage(ctx context.Context, a email.Account, page string, limit int) ([]string, string, error) {
	cli, err := l.c.liveAPI(a)
	if err != nil {
		return nil, "", err
	}
	r, err := cli.ListDrafts(ctx, page, limit)
	if err != nil {
		return nil, "", err
	}
	ids := make([]string, 0, len(r.Drafts))
	for _, d := range r.Drafts {
		if d == nil || d.Message == nil || d.Message.Id == "" || d.Message.ThreadId == "" {
			return nil, "", errors.New("provider returned an incomplete draft reference")
		}
		ids = append(ids, email.MessageID(email.ThreadID(a.ID, d.Message.ThreadId), d.Message.Id))
	}
	return ids, r.NextPageToken, nil
}
func (l mailboxLists) QueryPage(ctx context.Context, a email.Account, q, page string, limit int) ([]string, string, error) {
	cli, err := l.c.liveAPI(a)
	if err != nil {
		return nil, "", err
	}
	r, err := cli.ListMessages(ctx, q, page, limit)
	if err != nil {
		return nil, "", err
	}
	ids := make([]string, 0, len(r.Messages))
	for _, m := range r.Messages {
		if m == nil || m.Id == "" || m.ThreadId == "" {
			return nil, "", errors.New("provider returned an incomplete message reference")
		}
		ids = append(ids, email.MessageID(email.ThreadID(a.ID, m.ThreadId), m.Id))
	}
	return ids, r.NextPageToken, nil
}
func (l mailboxLists) AddLabel(ctx context.Context, a email.Account, ids []string, label string) error {
	cli, err := l.c.liveAPI(a)
	if err != nil {
		return err
	}
	native := make([]string, 0, len(ids))
	for _, id := range ids {
		p, e := email.ParseID(id)
		if e != nil || p.AccountID() != a.ID || p.Message == "" {
			return errors.New("invalid pinned message")
		}
		native = append(native, p.Message)
	}
	profile, err := cli.Profile(ctx)
	if err != nil {
		return err
	}
	if profile == nil || profile.EmailAddress == "" || !strings.EqualFold(profile.EmailAddress, a.Address) {
		return errors.New("mailbox owner changed; preview again")
	}
	return cli.AddLabel(ctx, native, label)
}
