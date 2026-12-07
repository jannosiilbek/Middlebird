package inbox

import (
	"context"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/email"
)

// TestMail covers email in the inbox: what an email connector writes
// through email.Store is a conversation like any chat.
func TestMail(t *testing.T) {
	ctx := context.Background()
	c := start(t)
	mail := email.On(c.store)
	if err := mail.PutAccount(ctx, email.Account{ID: "gmail:personal", Network: "gmail", Alias: "personal", Address: "me@example.com"}); err != nil {
		t.Fatal(err)
	}
	put := func(native, from, to, subject, body string, n int) {
		th := "gmail:personal/t1"
		if _, err := mail.PutMessage(ctx, email.Message{ID: th + "/" + native, ThreadID: th, AccountID: "gmail:personal", NativeID: native,
			From: email.Address{Email: from, Name: "Alice Example"}, To: []email.Address{{Email: to}}, Subject: subject, Body: body,
			Date: t0.Add(time.Duration(n) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	put("a", "Alice@Example.org", "me@example.com", "Invoice for October", "Please find the invoice attached.", 0)
	put("b", "me@example.com", "alice@example.org", "Re: Invoice for October", "Thanks, paid.", 1)
	relink(t, c)
	// Keyword search finds the email, the thread is a conversation with Alice,
	// and my reply counts as mine.
	out, _, err := c.search(ctx, SearchInput{Query: "invoice", Mode: ModeKeyword, Filters: Filters{Where: Where{Networks: []string{"gmail"}}}})
	if err != nil || len(out.Results) != 2 {
		t.Fatalf("search = %+v, %v", out, err)
	}
	lc, _, err := c.listConversations(ctx, ListConversationsInput{Filters: Filters{Contact: "alice@example.org"}})
	if err != nil || len(lc.Conversations) != 1 || lc.Conversations[0].Type != "email" || lc.Conversations[0].Name != "Invoice for October" {
		t.Fatalf("conversations with alice = %+v, %v", lc, err)
	}
	if lc.Conversations[0].ResourceURI != "middlebird://inbox/conversations/gmail:personal/t1" {
		t.Errorf("resource = %s", lc.Conversations[0].ResourceURI)
	}
	s2, _, _ := c.getMessages(ctx, GetMessagesInput{Filters: Filters{Contact: "alice@example.org"}})
	if len(s2.Messages) != 2 || !s2.Messages[0].FromMe {
		t.Errorf("mail with alice = %+v", s2.Messages)
	}
	// Deleting in Gmail removes it from the index.
	if _, err := mail.DeleteMessage(ctx, "gmail:personal/t1/a"); err != nil {
		t.Fatal(err)
	}
	if got, err := c.store.GetMessage(ctx, "gmail:personal/t1/a"); err != nil || !got.Deleted {
		t.Errorf("after delete = %+v, %v", got, err)
	}
	// Email is embedded only in email-meaning.
	for _, sp := range []string{"chat-meaning", "email-meaning"} {
		if err := c.sem.Update(ctx, sp); err != nil {
			t.Fatal(err)
		}
	}
	for _, st := range c.sem.Spaces(ctx) {
		if st.ID == "email-meaning" && st.Items != 1 {
			t.Errorf("email-meaning items = %d, want 1", st.Items)
		}
	}
}

func TestSearchByGmailAlias(t *testing.T) {
	ctx := t.Context()
	c := start(t)
	mail := email.On(c.store)
	for _, alias := range []string{"work_box", "workxbox"} {
		account := email.AccountID("gmail", alias)
		if err := mail.PutAccount(ctx, email.Account{ID: account, Network: "gmail", Alias: alias, Address: alias + "@example.org"}); err != nil {
			t.Fatal(err)
		}
		thread := account + "/ThreadA"
		if _, err := mail.PutMessage(ctx, email.Message{ID: thread + "/MsgA", ThreadID: thread, AccountID: account, NativeID: "MsgA",
			From: email.Address{Email: "sender@example.org"}, Subject: "Invoice", Body: "Invoice receipt", Date: t0}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.sem.Update(ctx, "email-meaning"); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{ModeKeyword, ModeSemantic} {
		for _, account := range []string{"work_box", "WoRk_BoX", "gmail:WoRk_BoX"} {
			out, _, err := c.search(ctx, SearchInput{Query: "invoice", Mode: mode, Spaces: []string{"email-meaning"},
				Filters: Filters{Where: Where{Accounts: []string{account}}}})
			if err != nil || out.Mode != mode || len(out.Results) != 1 || out.Results[0].Message.ID != "gmail:work_box/ThreadA/MsgA" {
				t.Errorf("%s search with account %q: %+v, %v", mode, account, out, err)
			}
		}
	}
}
