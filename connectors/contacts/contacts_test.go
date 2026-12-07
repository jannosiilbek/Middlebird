package contacts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/contacts"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"

	// The networks' rules for handle IDs (see messaging.RegisterNetwork).
	_ "github.com/jannosiilbek/Middlebird/connectors/telegram"
	_ "github.com/jannosiilbek/Middlebird/connectors/whatsapp"
)

var t0 = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

// start builds an index where Mari has a Google Contacts card, a WhatsApp
// chat (by phone) and a Telegram chat (by the card's name), a second card
// has no chats, and Telegram's service account wrote once.
func start(t *testing.T) *Connector {
	t.Helper()
	ctx := context.Background()
	s, err := messaging.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	acct := sources.Account{ID: "gcontacts:work", Source: "gcontacts", Alias: "work", Name: "me@work.example"}
	if err := s.Batch(ctx, func(b *messaging.Batch) error {
		if err := b.PutContactAccount(ctx, acct); err != nil {
			return err
		}
		return b.SetContactCards(ctx, acct.ID, []messaging.ContactCard{
			{ID: "people/c1", Name: "Mari Example", Phones: []string{"+1 202 555 0144"}, Emails: []string{"mari@example.org"}},
			{ID: "people/c2", Name: "Card Only", Phones: []string{"+1 202 555 0147"}},
		})
	}); err != nil {
		t.Fatal(err)
	}
	wa, tg, svc := "whatsapp:12025550144@s.whatsapp.net", "telegram:user5", "telegram:user777000"
	if err := s.SetPersonName(ctx, svc, "Telegram", messaging.RankChat); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPersonName(ctx, tg, "Mari Example", messaging.RankChat); err != nil {
		t.Fatal(err)
	}
	put := func(conv, sender string, fromMe bool, n int) {
		m := messaging.Message{ID: messaging.MessageID(conv, sender+string(rune('a'+n))), ConversationID: conv, SenderID: sender, FromMe: fromMe,
			Timestamp: t0.Add(time.Duration(n) * time.Minute), Kind: messaging.KindText, Text: "hi"}
		if _, err := s.PutMessage(ctx, m, messaging.Direct); err != nil {
			t.Fatal(err)
		}
	}
	put(wa, wa, false, 0)
	put(wa, "whatsapp:me", true, 3)
	put(svc, svc, false, 2)
	put(tg, tg, false, 1)
	if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	c := New()
	c.store.Set(s)
	t.Cleanup(func() { _ = c.Stop(ctx) })
	return c
}

func names(cs []ContactSummary) string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Name)
	}
	return strings.Join(out, ", ")
}

func TestListContacts(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	list := func(in ListContactsInput) ListContactsOutput {
		t.Helper()
		out, _, err := c.listContacts(ctx, in)
		if err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
		return out
	}
	for _, tc := range []struct {
		in   ListContactsInput
		want string
	}{
		{ListContactsInput{}, "Mari Example, Telegram, Card Only"},
		{ListContactsInput{Automated: connector.Exclude}, "Mari Example, Card Only"},
		{ListContactsInput{Automated: connector.Only}, "Telegram"},
		{ListContactsInput{Sort: "name"}, "Card Only, Mari Example, Telegram"},
		{ListContactsInput{Sources: []string{"gcontacts"}}, "Mari Example, Card Only"},
		{ListContactsInput{Networks: []string{"telegram"}}, "Mari Example, Telegram"},
		{ListContactsInput{After: t0.Add(90 * time.Second).Format(time.RFC3339)}, "Mari Example, Telegram"},
		{ListContactsInput{Before: t0.Add(time.Hour).Format(time.RFC3339), Sort: "messages"}, "Mari Example, Telegram"},
		{ListContactsInput{Query: "+1 202 555 0144"}, "Mari Example"},
		{ListContactsInput{Query: "mari exa"}, "Mari Example"},
	} {
		if got := names(list(tc.in).Contacts); got != tc.want {
			t.Errorf("%+v = %q, want %q", tc.in, got, tc.want)
		}
	}
	mari := list(ListContactsInput{Query: "mari@example.org"}).Contacts[0]
	if len(mari.Cards) != 1 || len(mari.Handles) != 2 || mari.MessageCount != 3 || mari.Score != 1 || mari.MatchedBy != "email" {
		t.Errorf("mari = %+v", mari)
	}
	for _, h := range mari.Handles {
		if want := map[string]string{"whatsapp": "phone", "telegram": "name"}[h.Network]; h.Method != want {
			t.Errorf("%s linked by %s, want %s", h.ID, h.Method, want)
		}
	}
	if out := list(ListContactsInput{Limit: 2}); len(out.Contacts) != 2 || out.NextCursor == "" || names(list(ListContactsInput{Limit: 2, Page: connector.Page{Cursor: out.NextCursor}}).Contacts) != "Card Only" {
		t.Errorf("paging = %+v", out)
	}
}

func TestScopes(t *testing.T) {
	c := start(t)
	as := func(scopes ...string) context.Context {
		return api.WithCaller(context.Background(), api.Caller{Scopes: scopes})
	}
	// A contacts app alone: cards, no handles or messages.
	out, _, err := c.listContacts(as("gcontacts:read"), ListContactsInput{Query: "Mari"})
	if err != nil || len(out.Contacts) != 1 || len(out.Contacts[0].Handles) != 0 || len(out.Contacts[0].Cards) != 1 || out.Contacts[0].MessageCount != 0 {
		t.Fatalf("cards only = %+v, %v", out, err)
	}
	// Contacts and WhatsApp: no Telegram.
	out, _, err = c.listContacts(as("contacts:read", "whatsapp:read"), ListContactsInput{})
	if err != nil || names(out.Contacts) != "Mari Example, Card Only" || len(out.Contacts[0].Handles) != 1 || out.Contacts[0].MessageCount != 2 {
		t.Fatalf("contacts+whatsapp = %+v, %v", out, err)
	}
	if _, _, err := c.listContacts(as("contacts:read", "whatsapp:read"), ListContactsInput{Networks: []string{"telegram"}}); err == nil {
		t.Error("networks beyond the token: no error")
	}
	// A network alone is not the address book.
	if _, _, err := c.listContacts(as("whatsapp:read"), ListContactsInput{}); err == nil || !strings.Contains(err.Error(), "contacts:read") {
		t.Errorf("whatsapp only: %v", err)
	}
}

func TestGetAndLinkContact(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	l, _, _ := c.listContacts(ctx, ListContactsInput{Query: "Mari Example"})
	id := l.Contacts[0].ID
	out, _, err := c.getContact(ctx, GetContactInput{ContactID: id})
	if err != nil || len(out.Conversations) != 2 || out.Contact.MessageCount != 3 || out.Contact.LastContactAt == "" {
		t.Fatalf("get = %+v, %v", out, err)
	}
	if _, _, err := c.getContact(ctx, GetContactInput{ContactID: "p_nobody"}); err == nil {
		t.Error("unknown contact: no error")
	}
	// Telegram's Mari is someone else: split, and it stays split.
	lk, _, err := c.linkContacts(ctx, LinkContactsInput{Action: "split", HandleIDs: []string{"telegram:user5"}})
	if err != nil || len(lk.Contacts) != 1 || lk.Contacts[0].ID == id {
		t.Fatalf("split = %+v, %v", lk, err)
	}
	if s, err := c.open(); err != nil {
		t.Fatal(err)
	} else if _, err := s.RelinkPeople(ctx); err != nil {
		t.Fatal(err)
	}
	if out, _, _ = c.getContact(ctx, GetContactInput{ContactID: id}); len(out.Contact.Handles) != 1 || len(out.Contact.Possible) != 1 {
		t.Errorf("after split = %+v", out.Contact)
	}
	// The organisation the user sets shows on the contact.
	acme, none := "Acme OÜ", ""
	up, res, err := c.updateContact(ctx, UpdateContactInput{ContactID: id, Organization: &acme})
	if err != nil || up.Contact.Organization != "Acme OÜ" || !strings.Contains(res, "Acme OÜ") {
		t.Errorf("update = %+v %q %v", up, res, err)
	}
	if l, _, _ = c.listContacts(ctx, ListContactsInput{Query: "Mari Example"}); l.Contacts[0].Organization != "Acme OÜ" {
		t.Errorf("listed = %+v", l.Contacts[0])
	}
	if up, _, _ = c.updateContact(ctx, UpdateContactInput{ContactID: id, Organization: &none}); up.Contact.Organization != "" {
		t.Errorf("cleared = %+v", up.Contact)
	}
	for _, in := range []UpdateContactInput{{ContactID: id}, {ContactID: "p_nobody", Organization: &acme}} {
		if _, _, err := c.updateContact(ctx, in); err == nil {
			t.Errorf("%+v: no error", in)
		}
	}
	// Accounts list the card count.
	contacts.Registry.Register(fakeSource{})
	defer contacts.Registry.Unregister(fakeSource{})
	accts, _, err := c.listAccounts(ctx, ListAccountsInput{})
	if err != nil || len(accts.Accounts) != 1 || accts.Accounts[0].Cards != 2 || accts.Accounts[0].State != sources.AccountOK {
		t.Errorf("accounts = %+v, %v", accts, err)
	}
	// The photo comes from the card that has one.
	if f, _, err := c.getPhoto(ctx, GetPhotoInput{ContactID: id}); err != nil || f.MIMEType != "image/png" || f.Name != id+".png" {
		t.Errorf("photo = %+v, %v", f.FileInfo, err)
	}
	cardOnly, _, _ := c.listContacts(ctx, ListContactsInput{Query: "Card Only"})
	if _, _, err := c.getPhoto(ctx, GetPhotoInput{ContactID: cardOnly.Contacts[0].ID}); api.KindOf(err) != api.KindNotFound {
		t.Errorf("no photo = %v", err)
	}
}

type fakeSource struct{}

func (fakeSource) Name() string  { return "gcontacts" }
func (fakeSource) Title() string { return "Google Contacts" }
func (fakeSource) Photo(_ context.Context, cardID string) ([]byte, error) {
	if cardID == "gcontacts:work/people/c1" {
		return []byte("\x89PNG\r\n\x1a\n"), nil
	}
	return nil, messaging.ErrNotFound
}
func (fakeSource) Status(context.Context) []sources.AccountStatus {
	return []sources.AccountStatus{{Account: sources.Account{ID: "gcontacts:work", Source: "gcontacts", Alias: "work"}, State: sources.AccountOK}}
}
