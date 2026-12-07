package messaging

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestUpdateCallsHooksAndMirrorsIndex(t *testing.T) {
	c, wc, _, _ := sendSetup(t)
	ctx := context.Background()
	conv := "whatsapp:1@s.whatsapp.net"
	yes, no := true, false

	var gotRead []bool
	var gotLast Message
	wc.MarkRead = func(_ context.Context, cv Conversation, read bool, last Message) error {
		gotRead, gotLast = append(gotRead, read), last
		return nil
	}
	wc.Archive = func(_ context.Context, cv Conversation, archived bool, _ Message) error {
		if cv.ID != conv {
			t.Errorf("archive conv = %s", cv.ID)
		}
		return nil
	}
	info, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Read: &no, Archived: &yes})
	if err != nil || info.UnreadCount != 1 || !info.Archived || gotLast.ID != conv+"/orig" || len(gotRead) != 1 || gotRead[0] {
		t.Fatalf("unread+archive = %+v last=%s %v", info, gotLast.ID, err)
	}
	if info, err = c.update(ctx, wc, UpdateRequest{ConversationID: conv, Read: &yes, Archived: &no}); err != nil || info.UnreadCount != 0 || info.Archived {
		t.Fatalf("read+unarchive = %+v %v", info, err)
	}

	wc.Archive = func(context.Context, Conversation, bool, Message) error { return errors.New("offline") }
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Archived: &yes}); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Errorf("network error = %v", err)
	}
	if got, _ := c.Store.GetConversation(ctx, conv); got.Archived {
		t.Error("failed archive was mirrored into the index")
	}
	for name, q := range map[string]UpdateRequest{
		"nothing":       {ConversationID: conv},
		"unknown":       {ConversationID: "whatsapp:999@s.whatsapp.net", Read: &yes},
		"other network": {ConversationID: "telegram:user1", Read: &yes},
	} {
		if _, err := c.update(ctx, wc, q); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// A network without hooks gets every change kept in Middlebird: the inbox shows
// it, sync does not undo it, and new messages end it as documented.
func TestUpdateKeepsWhatTheNetworkCannot(t *testing.T) {
	c, wc, _, _ := sendSetup(t)
	ctx := context.Background()
	s := c.Store
	conv := "whatsapp:1@s.whatsapp.net"
	yes, no := true, false
	if got := wc.MiddlebirdOnly(); len(got) != 3 {
		t.Fatalf("MiddlebirdOnly without hooks = %v", got)
	}
	state := func(what string, unread int, archived bool) {
		t.Helper()
		got, err := s.GetConversation(ctx, conv)
		if err != nil || got.UnreadCount != unread || got.Archived != archived {
			t.Fatalf("%s: unread %d archived %t, want %d %t (%v)", what, got.UnreadCount, got.Archived, unread, archived, err)
		}
	}
	at := func(min int, fromMe bool, id string) Message {
		m := msg(conv, id, 0, id)
		m.Timestamp, m.FromMe = time.Now().Add(time.Duration(min)*time.Minute), fromMe
		return m
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Read: holds against the network's count, counts only what is new.
	must(s.SetUnread(ctx, conv, 3))
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Read: &yes}); err != nil {
		t.Fatal(err)
	}
	state("read in Middlebird", 0, false)
	must(s.SetUnread(ctx, conv, 3))
	state("network still unread", 0, false)
	mustPut(t, s, at(1, false, "new1"), Direct)
	must(s.SetUnread(ctx, conv, 4))
	state("one new message", 1, false)
	must(s.SetUnread(ctx, conv, 0))
	must(s.SetUnread(ctx, conv, 2))
	state("network caught up, then its own count", 2, false)

	// Unread: at least one until the next message.
	must(s.SetUnread(ctx, conv, 0))
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Read: &no}); err != nil {
		t.Fatal(err)
	}
	must(s.SetUnread(ctx, conv, 0))
	state("unread in Middlebird", 1, false)
	mustPut(t, s, at(2, true, "mine1"), Direct)
	state("the user wrote", 0, false)

	// Archive: survives sync and the user's own messages, ends when
	// someone else writes.
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Archived: &yes}); err != nil {
		t.Fatal(err)
	}
	must(s.UpsertConversation(ctx, Conversation{ID: conv, Type: Direct}, RankChat))
	mustPut(t, s, at(3, true, "mine2"), Direct)
	state("archived in Middlebird", 0, true)
	mustPut(t, s, at(4, false, "new2"), Direct)
	state("they wrote again", 0, false)
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Archived: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Archived: &no}); err != nil {
		t.Fatal(err)
	}
	state("unarchived in Middlebird", 0, false)

	// The network's own archive cannot be undone from Middlebird.
	must(s.Batch(ctx, func(b *Batch) error { return b.SetArchived(ctx, conv, true) }))
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Archived: &no}); err == nil || !strings.Contains(err.Error(), "own archive") {
		t.Errorf("unarchive of a network archive = %v", err)
	}
	state("still archived on the network", 0, true)

	// A network that can only mark read: read on the network, unread in
	// Middlebird, and reading in Middlebird ends the unread mark.
	var marked []bool
	wc.MarkRead = func(_ context.Context, _ Conversation, read bool, _ Message) error {
		marked = append(marked, read)
		return nil
	}
	wc.NoMarkUnread = true
	if got := wc.MiddlebirdOnly(); len(got) != 2 || got[0] != ChangeUnread {
		t.Fatalf("MiddlebirdOnly = %v", got)
	}
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Read: &no}); err != nil {
		t.Fatal(err)
	}
	state("unread in Middlebird only", 1, true)
	if _, err := c.update(ctx, wc, UpdateRequest{ConversationID: conv, Read: &yes}); err != nil {
		t.Fatal(err)
	}
	state("read on the network", 0, true)
	if len(marked) != 1 || !marked[0] {
		t.Errorf("MarkRead calls = %v, want one read", marked)
	}
}
