package inbox

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

func TestGroupNameLookupAcrossAccounts(t *testing.T) {
	ctx := t.Context()
	c := start(t)
	networks := []string{"whatsapp", "messenger", "telegram", "imessage", "linkedin"}
	for _, network := range networks {
		for _, suffix := range []string{"one", "two"} {
			err := c.store.UpsertConversation(ctx, messaging.Conversation{ID: network + ":" + suffix, Network: network, Type: messaging.Group, Name: "Family"}, messaging.RankChat)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, network := range networks {
		out, _, err := c.listConversations(ctx, ListConversationsInput{Filters: Filters{Where: Where{Networks: []string{network}}, Types: []string{"group"}}, NameContains: "family"})
		if err != nil || len(out.Conversations) != 2 {
			t.Fatalf("%s candidates: %v %v", network, out.Conversations, err)
		}
		if out.Conversations[0].ID == out.Conversations[1].ID {
			t.Fatal("merged same-name groups")
		}
		for _, g := range out.Conversations {
			if g.Network != network || g.Name != "Family" {
				t.Fatalf("wrong candidate: %+v", g)
			}
		}
	}
}

func TestListConversationsByState(t *testing.T) {
	ctx := context.Background()
	c := start(t)
	// Alice wrote on WhatsApp, iMessage and Telegram. The user answers on
	// WhatsApp; Telegram reports one unread.
	wa := "whatsapp:12025550154@s.whatsapp.net"
	if _, err := c.store.PutMessage(ctx, messaging.Message{ID: wa + "/r", ConversationID: wa, SenderID: "whatsapp:me", FromMe: true,
		Timestamp: t0.Add(10 * time.Minute), Kind: messaging.KindText, Text: "hi back"}, messaging.Direct); err != nil {
		t.Fatal(err)
	}
	if err := c.store.SetUnread(ctx, "telegram:user9", 1); err != nil {
		t.Fatal(err)
	}

	// Email: a personal mail in Primary awaiting a reply, a promotion, an
	// automated notice in Primary and an archived thread.
	mail := email.On(c.store)
	if err := mail.PutAccount(ctx, email.Account{ID: "gmail:personal", Network: "gmail", Alias: "personal", Address: "me@example.com"}); err != nil {
		t.Fatal(err)
	}
	put := func(th, from, subject string, labels []string, n int) {
		id := "gmail:personal/" + th
		if _, err := mail.PutMessage(ctx, email.Message{ID: id + "/m", ThreadID: id, AccountID: "gmail:personal", NativeID: th,
			From: email.Address{Email: from, Name: from}, To: []email.Address{{Email: "me@example.com"}}, Subject: subject, Body: subject,
			Labels: labels, Date: t0.Add(time.Duration(n) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	put("t1", "bob@example.org", "Lunch tomorrow?", []string{"INBOX", "CATEGORY_PERSONAL"}, 1)
	put("t2", "deals@shop.example", "50% off", []string{"INBOX", "CATEGORY_PROMOTIONS", "UNREAD"}, 2)
	put("t3", "no-reply@bank.example", "Your statement", []string{"INBOX"}, 3)
	put("t4", "carol@example.org", "Old thread", []string{"CATEGORY_PERSONAL", "UNREAD"}, 4)

	ids := func(out ListConversationsOutput) map[string]ConversationItem {
		m := map[string]ConversationItem{}
		for _, it := range out.Conversations {
			m[it.ID] = it
		}
		return m
	}
	out, _, err := c.listConversations(ctx, ListConversationsInput{Status: StatusNeedsMe})
	if err != nil {
		t.Fatal(err)
	}
	got := ids(out)
	// iMessage and Telegram await a reply, WhatsApp was answered; Bob's
	// mail awaits a reply; the promotion, the no-reply notice and the
	// archived thread are left out.
	if len(got) != 3 || got["imessage:+12025550154"].ID == "" || got["gmail:personal/t1"].ID == "" {
		t.Fatalf("pending = %+v", out.Conversations)
	}
	tg := got["telegram:user9"]
	if tg.UnreadCount != 1 || !tg.AwaitingReply || tg.UnansweredCount != 1 || tg.Contact == nil || tg.Contact.Name != "Alice Example" || tg.LastMessage == nil {
		t.Errorf("telegram item = %+v", tg)
	}
	if b := got["gmail:personal/t1"]; !b.AwaitingReply || b.Contact == nil || b.Contact.HandleID != "gmail:bob@example.org" {
		t.Errorf("bob's mail = %+v", b)
	}
	// Most recent first.
	if out.Conversations[0].ID != "gmail:personal/t1" {
		t.Errorf("first = %s", out.Conversations[0].ID)
	}

	// Unread only: Telegram. With every inbox tab and archived mail: the
	// promotion and Carol's archived thread too.
	out, _, _ = c.listConversations(ctx, ListConversationsInput{Status: StatusUnread})
	if len(out.Conversations) != 1 || out.Conversations[0].ID != "telegram:user9" {
		t.Errorf("unread = %+v", out.Conversations)
	}
	out, _, _ = c.listConversations(ctx, ListConversationsInput{Status: StatusUnread, Email: EmailAll, Archived: connector.Include})
	if got := ids(out); len(got) != 3 || got["gmail:personal/t2"].ID == "" || got["gmail:personal/t4"].ID == "" {
		t.Errorf("unread incl. all mail = %+v", out.Conversations)
	}

	// Labels list email only, by name; spam needs naming.
	out, _, err = c.listConversations(ctx, ListConversationsInput{Labels: []string{"unread"}})
	if got := ids(out); err != nil || len(got) != 2 || got["gmail:personal/t2"].ID == "" || got["gmail:personal/t4"].ID == "" {
		t.Errorf("labels=[unread] = %+v %v", out.Conversations, err)
	}
	out, _, _ = c.listConversations(ctx, ListConversationsInput{Labels: []string{"INBOX", "CATEGORY_PERSONAL"}, Status: StatusNeedsMe})
	if len(out.Conversations) != 1 || out.Conversations[0].ID != "gmail:personal/t1" {
		t.Errorf("labels with status = %+v", out.Conversations)
	}
	if _, _, err := c.listConversations(ctx, ListConversationsInput{Labels: []string{"nope"}}); err == nil || !strings.Contains(err.Error(), "unknown label") {
		t.Errorf("unknown label = %v", err)
	}
	if _, _, err := c.listConversations(ctx, ListConversationsInput{Labels: []string{"INBOX"}, Filters: Filters{Types: []string{"direct"}}}); err == nil {
		t.Error("labels with chat types: no error")
	}

	// Paging returns every item once.
	seen := map[string]bool{}
	cur := ""
	for i := 0; i < 5; i++ {
		out, _, err = c.listConversations(ctx, ListConversationsInput{Status: StatusNeedsMe, Limit: 1, Cursor: cur})
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range out.Conversations {
			if seen[it.ID] {
				t.Fatalf("%s twice", it.ID)
			}
			seen[it.ID] = true
		}
		if cur = out.NextCursor; cur == "" {
			break
		}
	}
	if len(seen) != 3 {
		t.Errorf("paged = %v", seen)
	}

	// A token limited to WhatsApp and iMessage sees only iMessage.
	lim := api.WithCaller(ctx, api.Caller{Scopes: []string{"whatsapp:read", "imessage:read"}})
	out, _, err = c.listConversations(lim, ListConversationsInput{Status: StatusNeedsMe})
	if err != nil || len(out.Conversations) != 1 || out.Conversations[0].Network != "imessage" {
		t.Errorf("limited = %+v, %v", out.Conversations, err)
	}
	if _, _, err := c.listConversations(ctx, ListConversationsInput{Status: "maybe"}); err == nil {
		t.Error("unknown status accepted")
	}

	// Reading the mail in Gmail clears it from unread.
	if _, err := mail.ModifyLabels(ctx, "gmail:personal/t2/m", nil, []string{"UNREAD"}); err != nil {
		t.Fatal(err)
	}
	if conv, _ := c.store.GetConversation(ctx, "gmail:personal/t2"); conv.UnreadCount != 0 || conv.Archived {
		t.Errorf("promotion after reading = %+v", conv)
	}
	if conv, _ := c.store.GetConversation(ctx, "gmail:personal/t4"); conv.UnreadCount != 1 || !conv.Archived {
		t.Errorf("carol's thread = %+v", conv)
	}
}
