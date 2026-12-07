package email

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

var t0 = time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)

const work, home = "gmail:work", "gmail:home"

func newStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for _, a := range []Account{{ID: work, Network: "gmail", Alias: "work", Address: "me@work.example"}, {ID: home, Network: "gmail", Alias: "home", Address: "me@home.example"}} {
		if err := s.PutAccount(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func mail(account, thread, id string, minutes int, from, subject, body string, labels ...string) Message {
	tid := ThreadID(account, thread)
	return Message{
		ID: MessageID(tid, id), ThreadID: tid, AccountID: account, NativeID: id,
		From: Address{Name: capitalize(strings.Split(from, "@")[0]), Email: from},
		To:   []Address{{Email: "me@work.example"}}, Subject: subject, Date: t0.Add(time.Duration(minutes) * time.Minute),
		Snippet: body, Body: body, Labels: labels,
	}
}

func mustPut(t *testing.T, s *Store, m Message) {
	t.Helper()
	if _, err := s.PutMessage(context.Background(), m); err != nil {
		t.Fatal(err)
	}
}

// Mail in Sent is the user's whatever address it went out from (an old
// one); mail from a dotted variant of the user's address is the user's
// only where the provider ignores dots (Gmail).
func TestSentMailIsTheUsers(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ix := s.Index()
	if err := s.PutAccount(ctx, Account{ID: "gmail:g", Network: "gmail", Alias: "g", Address: "fixture_one.mail@gmail.com"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		m    Message
		mine bool
	}{
		{mail(work, "t1", "m1", 1, "old@retired.example", "Offer", "from my old address", "SENT"), true},
		{mail(home, "t2", "m2", 2, "M.E@home.example", "Hi", "dotted", "INBOX"), false},
		{mail("gmail:g", "t3", "m3", 3, "Fixture_Onemail+news@gmail.com", "Hi", "dotted gmail", "INBOX"), true},
	} {
		mustPut(t, s, c.m)
		if got, err := ix.GetMessage(ctx, c.m.ID); err != nil || got.FromMe != c.mine {
			t.Errorf("%s from %s: from_me %v, want %v (%v)", c.m.ID, c.m.From.Email, got.FromMe, c.mine, err)
		}
	}
}

func TestOpenFilePermissions(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(context.Background(), dir, "gmail")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if fi, err := os.Stat(filepath.Join(dir, messaging.LegacyFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi.Mode().Perm(), err)
	}
}

// TestInTheIndex covers what email is in the messaging index: a thread is
// a conversation named after its subject with Gmail's unread and inbox
// state, an email a message from the sender's handle (the user's own
// address is the user), and every address a participant whose handle
// carries the email for linking.
func TestInTheIndex(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	ix := s.Index()
	m := mail(work, "t1", "m1", 1, "Ann@Acme.example", "Offer", "Here is the offer", "INBOX", "UNREAD")
	m.Cc = []Address{{Name: "Bob", Email: "bob@beta.example"}}
	mustPut(t, s, m)
	mustPut(t, s, mail(work, "t1", "m2", 2, "me@work.example", "Re: Offer", "Thanks", "SENT"))
	conv, err := ix.GetConversation(ctx, ThreadID(work, "t1"))
	if err != nil || conv.Type != messaging.Email || conv.Name != "Offer" || conv.UnreadCount != 1 || conv.Archived {
		t.Fatalf("conversation = %+v, %v", conv, err)
	}
	im, err := ix.GetMessage(ctx, m.ID)
	if err != nil || im.SenderID != "gmail:ann@acme.example" || im.FromMe || im.Text != "Subject: Offer\n\nHere is the offer" {
		t.Errorf("index message = %+v, %v", im, err)
	}
	if mine, _ := ix.GetMessage(ctx, MessageID(ThreadID(work, "t1"), "m2")); !mine.FromMe {
		t.Errorf("the user's reply = %+v", mine)
	}
	if got, err := s.GetMessage(ctx, m.ID); err != nil || got.Body != "Here is the offer" || got.Subject != "Offer" || len(got.Cc) != 1 {
		t.Errorf("email = %+v, %v", got, err)
	}
	ps, err := ix.Participants(ctx, conv.ID)
	if err != nil || len(ps) != 3 {
		t.Errorf("participants = %+v, %v", ps, err)
	}
	// Archiving (leaving the inbox) and reading show on the conversation.
	if _, err := s.ModifyLabels(ctx, m.ID, nil, []string{"INBOX", "UNREAD"}); err != nil {
		t.Fatal(err)
	}
	if conv, _ = ix.GetConversation(ctx, conv.ID); conv.UnreadCount != 0 || !conv.Archived {
		t.Errorf("after archiving = %+v", conv)
	}
	if after, err := ix.Participants(ctx, conv.ID); err != nil || len(after) != len(ps) {
		t.Errorf("participants after archiving = %+v, %v", after, err)
	}
	if labels, err := s.ThreadLabels(ctx, []string{conv.ID}); err != nil || !slices.Equal(labels[conv.ID], []string{"SENT"}) {
		t.Errorf("thread labels = %+v, %v", labels, err)
	}
	// Deleting erases the text; removing the account removes the thread.
	if _, err := s.DeleteMessage(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if im, _ := ix.GetMessage(ctx, m.ID); !im.Deleted || im.Text != "" {
		t.Errorf("deleted = %+v", im)
	}
	if err := s.RemoveAccount(ctx, work); err != nil {
		t.Fatal(err)
	}
	if _, err := ix.GetConversation(ctx, conv.ID); !errors.Is(err, messaging.ErrNotFound) {
		t.Errorf("conversation after removing the account: %v", err)
	}
}

func TestThreadsLabelsAndDeletes(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustPut(t, s, mail(work, "t1", "m1", 1, "ann@acme.example", "Offer", "Here is the offer", "INBOX", "UNREAD"))
	mustPut(t, s, Message{ID: "x", ThreadID: ThreadID(work, "t1")}) // placeholder overwritten below
	if _, err := s.DeleteMessage(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	m2 := mail(work, "t1", "m2", 5, "me@work.example", "Re: Offer", "Thanks", "SENT")
	m2.Attachments = []Attachment{{FileName: "sig.png", Inline: true}, {FileName: "terms.pdf", MIMEType: "application/pdf", SizeBytes: 1000}}
	mustPut(t, s, m2)

	th, err := s.GetThread(ctx, ThreadID(work, "t1"))
	if err != nil {
		t.Fatal(err)
	}
	if th.Subject != "Offer" || th.MessageCount != 2 || th.UnreadCount != 1 || !th.HasAttachment || len(th.Participants) != 2 ||
		strings.Join(th.Labels, ",") != "INBOX,SENT,UNREAD" || !th.LastMessageAt.Equal(t0.Add(5*time.Minute)) || th.Snippet != "Thanks" {
		t.Errorf("thread = %+v", th)
	}

	// Re-putting the same message only changes labels.
	again := mail(work, "t1", "m1", 1, "ann@acme.example", "Offer", "Here is the offer", "INBOX")
	if changed, _ := s.PutMessage(ctx, again); !changed {
		t.Error("label change not detected")
	}
	if changed, _ := s.PutMessage(ctx, again); changed {
		t.Error("identical put reported a change")
	}
	if ok, err := s.ModifyLabels(ctx, again.ID, []string{"STARRED"}, []string{"INBOX"}); !ok || err != nil {
		t.Fatal(ok, err)
	}
	m, _ := s.GetMessage(ctx, again.ID)
	if !m.Starred || m.Unread || strings.Join(m.Labels, ",") != "STARRED" {
		t.Errorf("after labels: %+v", m)
	}
	if _, err := s.ModifyLabels(ctx, "gmail:work/t9/nope", []string{"X"}, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("modify missing = %v", err)
	}

	// Deleting erases content and updates the thread; a later put does not resurrect it.
	if ok, _ := s.DeleteMessage(ctx, again.ID); !ok {
		t.Fatal("delete")
	}
	mustPut(t, s, mail(work, "t1", "m1", 1, "ann@acme.example", "Offer", "Here is the offer", "INBOX"))
	m, _ = s.GetMessage(ctx, again.ID)
	if !m.Deleted || m.Body != "" {
		t.Errorf("deleted = %+v", m)
	}
	th, _ = s.GetThread(ctx, ThreadID(work, "t1"))
	if th.MessageCount != 1 || th.Subject != "Re: Offer" {
		t.Errorf("thread after delete = %+v", th)
	}
	if _, err := s.DeleteMessage(ctx, m2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetThread(ctx, ThreadID(work, "t1")); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty thread still there: %v", err)
	}
	known, _ := s.KnownNativeIDs(ctx, work, []string{"m1", "m2", "m3"})
	if !known["m1"] || !known["m2"] || known["m3"] {
		t.Errorf("known = %v", known)
	}
}

func TestLabels(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustPut(t, s, mail(work, "t1", "m1", 1, "ann@acme.example", "Pakkumine", "Saadan homme pakkumise", "INBOX"))
	mustPut(t, s, mail(work, "t1", "m2", 2, "me@work.example", "Re: Pakkumine", "Aitäh, ootan pakkumist", "SENT"))
	mustPut(t, s, mail(work, "t2", "m3", 3, "bob@beta.example", "Lunch", "Lunch on Friday?", "INBOX", "UNREAD"))
	mustPut(t, s, mail(home, "t3", "m4", 4, "shop@store.example", "Your order", "Pakkumine: 20% off", "INBOX", "CATEGORY_PROMOTIONS"))
	mustPut(t, s, mail(home, "t4", "m5", 5, "spam@bad.example", "Win", "pakkumine prize", "SPAM"))
	if err := s.ReplaceLabels(ctx, work, []Label{{NativeID: "INBOX", Name: "INBOX", Type: "system"}, {NativeID: "Label_1", Name: "Clients", Type: "user"}}); err != nil {
		t.Fatal(err)
	}

	// Labels resolve by name or ID, per account; system labels always.
	if ids, err := s.ResolveLabel(ctx, "gmail", "", "clients"); err != nil || !slices.Equal(ids, []string{"Label_1"}) {
		t.Errorf("user label = %v %v", ids, err)
	}
	if ids, err := s.ResolveLabel(ctx, "gmail", home, "unread"); err != nil || !slices.Equal(ids, []string{"UNREAD"}) {
		t.Errorf("system label = %v %v", ids, err)
	}
	if _, err := s.ResolveLabel(ctx, "gmail", home, "Clients"); err == nil || !strings.Contains(err.Error(), "email_list_labels") {
		t.Errorf("label of another account = %v", err)
	}

	ls, _ := s.Labels(ctx, "gmail", work)
	if len(ls) != 2 || ls[0].NativeID != "INBOX" || ls[0].Messages != 2 || ls[0].Unread != 1 || ls[1].Name != "Clients" || ls[1].Messages != 0 {
		t.Errorf("labels = %+v", ls)
	}
	if all, _ := s.Labels(ctx, "gmail", ""); len(all) != 2 || all[0].Messages != 2 {
		t.Errorf("labels of every account = %+v", all)
	}
}

func TestAddressesAndSyncState(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	m := mail(work, "t1", "m1", 1, "Ann@Acme.example", "Hi", "hi", "INBOX")
	m.Cc = []Address{{Name: "Bob", Email: "BOB@beta.example"}, {Email: "bob@beta.example"}}
	mustPut(t, s, m)
	as, err := s.Addresses(ctx, m.ID)
	if err != nil || len(as["from"]) != 1 || as["from"][0].Email != "ann@acme.example" || len(as["cc"]) != 1 || as["to"][0].Email != "me@work.example" {
		t.Errorf("addresses = %+v %v", as, err)
	}
	if _, err := s.DeleteMessage(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if as, _ := s.Addresses(ctx, m.ID); len(as) != 0 {
		t.Errorf("addresses after delete = %+v", as)
	}

	if err := s.EnsureSync(ctx, work, t0); err != nil {
		t.Fatal(err)
	}
	st, ok, _ := s.Sync(ctx, work)
	if !ok || st.WindowSince != t0.UnixMilli() || st.Complete() || st.RunSince != -1 {
		t.Fatalf("initial = %+v", st)
	}
	_ = s.StartSyncRun(ctx, work, st.WindowSince)
	_ = s.SaveSyncPage(ctx, work, st.WindowSince, "p2", 3)
	if ok, err := s.FinishSyncRun(ctx, work, st.WindowSince, nil); !ok || err != nil {
		t.Fatalf("finish = %t %v", ok, err)
	}
	st, _, _ = s.Sync(ctx, work)
	if !st.Complete() || st.Fetched != 3 || st.PageToken != "" {
		t.Errorf("finished = %+v", st)
	}
	// Widening reopens; all mail needs a full run.
	_ = s.SetSyncWindow(ctx, work, time.Time{})
	if st, _, _ = s.Sync(ctx, work); st.Complete() {
		t.Errorf("widened still complete: %+v", st)
	}
	_ = s.StartSyncRun(ctx, work, 0)
	_, _ = s.FinishSyncRun(ctx, work, 0, nil)
	st, _, _ = s.Sync(ctx, work)
	if !st.Complete() || st.CoveredSince != 0 || st.Resync {
		t.Errorf("all = %+v", st)
	}
}

// After lost change history the run in progress is dropped: its page and
// its end change nothing. The next run is a resync whatever the backfill
// last read; it deletes mail it did not list, older than the window or
// not, only when the provider no longer has it.
func TestResync(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	for i, id := range []string{"old", "a", "b", "gone"} {
		mustPut(t, s, mail(work, "t-"+id, id, i*60-30, "ann@acme.example", "Hi", "hi", "INBOX"))
	}
	since := t0.UnixMilli()
	_ = s.EnsureSync(ctx, work, t0)
	_ = s.StartSyncRun(ctx, work, since)
	read, _, _ := s.Sync(ctx, work)

	if err := s.ResetSyncCoverage(ctx, work, "42"); err != nil {
		t.Fatal(err)
	}
	_ = s.SaveSyncPage(ctx, work, since, "p2", 2)
	if ok, err := s.FinishSyncRun(ctx, work, since, nil); ok || err != nil {
		t.Fatalf("dropped run finished: %t %v", ok, err)
	}
	st, _, _ := s.Sync(ctx, work)
	if st.Complete() || !st.Resync || st.RunSince != -1 || st.PageToken != "" || st.Fetched != 0 || st.ChangeCursor != "42" {
		t.Fatalf("after the reset = %+v", st)
	}

	// The backfill starts the next run from what it read before the reset.
	_ = s.StartSyncRun(ctx, work, read.WindowSince)
	if st, _, _ = s.Sync(ctx, work); !st.Resync || st.RunSince != since {
		t.Fatalf("the run after the reset is no resync: %+v", st)
	}
	_ = s.MarkResyncSeen(ctx, work, []string{"a"})
	mustPut(t, s, mail(work, "t-new", "new", 300, "bob@beta.example", "New", "new", "INBOX"))
	_ = s.MarkResyncSeen(ctx, work, []string{"b"})
	unlisted, err := s.ResyncUnlisted(ctx, work)
	slices.Sort(unlisted)
	if err != nil || !slices.Equal(unlisted, []string{"gone", "new", "old"}) {
		t.Fatalf("unlisted = %v %v", unlisted, err)
	}
	if ok, err := s.FinishSyncRun(ctx, work, since, []string{"gone"}); !ok || err != nil {
		t.Fatalf("resync finish = %t %v", ok, err)
	}
	for id, deleted := range map[string]bool{"old": false, "a": false, "b": false, "new": false, "gone": true} {
		m, err := s.GetMessage(ctx, MessageID(ThreadID(work, "t-"+id), id))
		if err != nil || m.Deleted != deleted {
			t.Errorf("%s: deleted = %t, want %t (%v)", id, m.Deleted, deleted, err)
		}
	}
	if st, _, _ = s.Sync(ctx, work); !st.Complete() || st.Resync {
		t.Errorf("after the resync = %+v", st)
	}
	var seen int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM email_resync_seen`).Scan(&seen)
	if seen != 0 {
		t.Errorf("%d seen rows kept", seen)
	}
}

func TestResetMessages(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	mustPut(t, s, mail(work, "t1", "m1", 1, "ann@acme.example", "Hi", "hi", "INBOX"))
	mustPut(t, s, mail(home, "t2", "m2", 1, "bob@beta.example", "Hi", "hi", "INBOX"))
	_ = s.EnsureSync(ctx, work, t0)
	_ = s.StartSyncRun(ctx, work, t0.UnixMilli())
	_, _ = s.FinishSyncRun(ctx, work, t0.UnixMilli(), nil)
	_ = s.SetChangeCursor(ctx, work, "42")
	if err := s.ResetMessages(ctx, work); err != nil {
		t.Fatal(err)
	}
	st, _, _ := s.Sync(ctx, work)
	w, _ := s.Stats(ctx, work)
	h, _ := s.Stats(ctx, home)
	if st.Complete() || st.ChangeCursor != "42" || st.WindowSince != t0.UnixMilli() || w.Messages != 0 || w.Threads != 0 || h.Messages != 1 {
		t.Errorf("after reset: %+v work=%+v home=%+v", st, w, h)
	}
}

func TestBatch(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	err := s.Batch(ctx, func(b *Batch) error {
		for i, id := range []string{"a", "b", "c"} {
			if _, err := b.PutMessage(ctx, mail(work, "t1", id, i, "ann@x.example", "Hi", "body "+id, "INBOX", "UNREAD")); err != nil {
				return err
			}
		}
		if _, err := b.ModifyLabels(ctx, MessageID(ThreadID(work, "t1"), "a"), nil, []string{"UNREAD"}); err != nil {
			return err
		}
		// SetLabels takes the labels as the provider has them, in any order.
		c := MessageID(ThreadID(work, "t1"), "c")
		if ok, err := b.SetLabels(ctx, c, []string{"STARRED", "INBOX"}); !ok || err != nil {
			t.Errorf("setting c's labels = %v, %v", ok, err)
		}
		if ok, err := b.SetLabels(ctx, c, []string{"INBOX", "STARRED"}); ok || err != nil {
			t.Errorf("setting c's labels again = %v, %v", ok, err)
		}
		if _, err := b.SetLabels(ctx, MessageID(ThreadID(work, "t9"), "nope"), nil); !errors.Is(err, ErrNotFound) {
			t.Errorf("setting a missing message's labels = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	th, err := s.GetThread(ctx, ThreadID(work, "t1"))
	if err != nil || th.MessageCount != 3 || th.UnreadCount != 1 || !slices.Contains(th.Labels, "STARRED") {
		t.Fatalf("thread = %+v, %v", th, err)
	}
	if changed, err := s.PutMessage(ctx, mail(work, "t1", "b", 1, "ann@x.example", "Hi", "body b", "INBOX", "UNREAD")); changed || err != nil {
		t.Errorf("putting an unchanged message = %v, %v", changed, err)
	}
}

func capitalize(s string) string { return strings.ToUpper(s[:1]) + s[1:] }
