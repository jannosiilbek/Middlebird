package inbox

import (
	"context"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"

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

func TestMailboxFiltersAcrossProviders(t *testing.T) {
	ctx := t.Context()
	c := start(t)
	mail := email.On(c.store)
	for _, account := range []email.Account{
		{ID: "gmail:work", Network: "gmail", Alias: "work"},
		{ID: "gmail:other", Network: "gmail", Alias: "other"},
		{ID: "outlook:work", Network: "outlook", Alias: "work"},
		{ID: "outlook:work_box", Network: "outlook", Alias: "work_box"},
	} {
		account.Address = "me@example.org"
		if err := mail.PutAccount(ctx, account); err != nil {
			t.Fatal(err)
		}
		if account.ID == "gmail:work" {
			if err := mail.PutLabel(ctx, account.ID, email.Label{ID: account.ID + "/Label_1", Name: "Clients", NativeID: "Label_1", Type: "user"}); err != nil {
				t.Fatal(err)
			}
		}
		thread := account.ID + "/ThreadA"
		if _, err := mail.PutMessage(ctx, email.Message{ID: thread + "/MsgA", ThreadID: thread, AccountID: account.ID, NativeID: "MsgA",
			From: email.Address{Email: "sender@example.org"}, Subject: "Invoice", Body: "Invoice receipt", Date: t0, Labels: []string{"INBOX", "Label_1"}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.sem.Update(ctx, "email-meaning"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ account, scope, want string }{
		{"WoRk", "inbox:read", "gmail:work"},
		{"gmail:WoRk", "inbox:read", "gmail:work"},
		{"outlook:WoRk", "inbox:read", "outlook:work"},
		{"outlook:work_box", "outlook:read", "outlook:work_box"},
		{"outlook:work", "gmail:read", ""},
		{"gmail:work", "outlook:read", ""},
	} {
		caller := api.WithCaller(ctx, api.Caller{Scopes: []string{tc.scope}})
		for _, mode := range []string{ModeSemantic, ModeKeyword} {
			r, _, err := c.search(caller, SearchInput{Query: "invoice", Mode: mode, Spaces: []string{"email-meaning"}, Filters: Filters{Where: Where{Accounts: []string{tc.account}}}})
			if err != nil || r.Mode != mode {
				t.Fatalf("%s/%s/%s: %+v %v", tc.account, tc.scope, mode, r, err)
			}
			if tc.want == "" {
				if len(r.Results) != 0 {
					t.Errorf("%s returned unauthorized %s results: %+v", tc.scope, mode, r.Results)
				}
			} else if len(r.Results) != 1 || r.Results[0].Message.ID != tc.want+"/ThreadA/MsgA" {
				t.Errorf("%s/%s/%s: %+v", tc.account, tc.scope, mode, r.Results)
			}
		}
	}
	// The same native label ID may mean something else in another mailbox.
	r, _, err := c.listConversations(ctx, ListConversationsInput{Labels: []string{"Clients"}})
	if err != nil || len(r.Conversations) != 1 || r.Conversations[0].ID != "gmail:work/ThreadA" {
		t.Fatalf("Gmail label: %+v %v", r, err)
	}
	outlook := api.WithCaller(ctx, api.Caller{Scopes: []string{"outlook:read"}})
	for _, label := range []string{"Clients", "NoSuchLabel"} {
		if _, _, err := c.listConversations(outlook, ListConversationsInput{Labels: []string{label}}); api.KindOf(err) != api.KindInvalid {
			t.Fatalf("Outlook resolving Gmail label: %v", err)
		}
	}
	as, _, err := c.listAccounts(outlook, ListAccountsInput{})
	if err != nil || len(as.Accounts) != 2 || as.Accounts[0].Account != "outlook:work" || as.Accounts[1].Account != "outlook:work_box" {
		t.Fatalf("indexed Outlook mailbox identities: %+v %v", as, err)
	}
}
