package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gm "google.golang.org/api/gmail/v1"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

var now = time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)

// newMsg builds a format=full message dated daysAgo days before now.
func newMsg(id, thread string, daysAgo int, from, subject string, payload *gm.MessagePart, labels ...string) *gm.Message {
	payload.Headers = append(hdr("From", from, "To", "Me <me@example.com>", "Subject", subject, "Message-ID", "<"+id+"@mail>"), payload.Headers...)
	return &gm.Message{
		Id: id, ThreadId: thread, LabelIds: labels, Snippet: "snippet &amp; more " + id,
		InternalDate: now.AddDate(0, 0, -daysAgo).UnixMilli(), Payload: payload, SizeEstimate: 1234,
	}
}

func TestConvert(t *testing.T) {
	ctx := context.Background()
	alt := &gm.MessagePart{MimeType: "multipart/mixed", Parts: []*gm.MessagePart{
		{MimeType: "multipart/alternative", Parts: []*gm.MessagePart{
			textPart("text/plain", "Tere!\r\n\r\n\r\n\r\nLõuna?  \r\n"),
			textPart("text/html", "<p>Tere!</p>"),
		}},
		{MimeType: "application/pdf", Filename: "=?utf-8?q?arve_=C3=B5.pdf?=", Headers: hdr("Content-Disposition", "attachment"), Body: &gm.MessagePartBody{AttachmentId: "A1", Size: 5000}},
		{MimeType: "image/png", Filename: "logo.png", Headers: hdr("Content-ID", "<logo>", "Content-Disposition", "inline"), Body: &gm.MessagePartBody{AttachmentId: "A2", Size: 300}},
	}}
	m := convert(ctx, "gmail:work", newMsg("m1", "t1", 1, `"Demo, Ann" <Ann@Example.com>`, "=?utf-8?q?Tere_p=C3=A4ev?=", alt, "INBOX", "UNREAD"), nil)
	if m.ID != "gmail:work/t1/m1" || m.From.Name != "Demo, Ann" || m.From.Email != "ann@example.com" || m.Subject != "Tere päev" ||
		m.Body != "Tere!\n\nLõuna?" || m.BodyFromHTML || !m.Unread || m.Snippet != "snippet & more m1" || m.MessageIDHeader != "<m1@mail>" {
		t.Errorf("multipart = %+v", m)
	}
	if len(m.Attachments) != 2 || m.Attachments[0].FileName != "arve õ.pdf" || m.Attachments[0].Inline || !m.Attachments[1].Inline {
		t.Errorf("attachments = %+v", m.Attachments)
	}

	// HTML only, in Latin-1.
	latin := &gm.MessagePart{MimeType: "text/html", Headers: hdr("Content-Type", "text/html; charset=iso-8859-1"),
		Body: &gm.MessagePartBody{Data: base64.URLEncoding.EncodeToString([]byte("<p>K\xe4ib k\xfcll</p><p>teine</p>"))}}
	m = convert(ctx, "gmail:work", newMsg("m2", "t2", 1, "Bob <bob@example.com>", "x", latin), nil)
	if m.Body != "Käib küll\n\nteine" || !m.BodyFromHTML {
		t.Errorf("html = %q %t", m.Body, m.BodyFromHTML)
	}

	// A placeholder text part loses to HTML; a large part comes by attachment ID.
	ph := &gm.MessagePart{MimeType: "multipart/alternative", Parts: []*gm.MessagePart{
		textPart("text/plain", "Your client does not support HTML."),
		{MimeType: "text/html", Headers: hdr("Content-Type", "text/html"), Body: &gm.MessagePartBody{AttachmentId: "BIG"}},
	}}
	fetched := ""
	m = convert(ctx, "gmail:work", newMsg("m3", "t3", 1, "news@example.com", "x", ph), func(_ context.Context, id string) ([]byte, error) {
		fetched = id
		return []byte("<p>Real <b>news</b></p>"), nil
	})
	if m.Body != "Real news" || fetched != "BIG" {
		t.Errorf("placeholder = %q (fetched %q)", m.Body, fetched)
	}
}

func TestParseSince(t *testing.T) {
	if got, _ := ParseSince("30d", now); !got.Equal(now.AddDate(0, 0, -30)) {
		t.Errorf("30d = %v", got)
	}
	if got, _ := ParseSince("2m", now); !got.Equal(now.AddDate(0, -2, 0)) {
		t.Errorf("2m = %v", got)
	}
	if _, err := ParseSince("soon", now); err == nil {
		t.Error("bad since accepted")
	}
}

// newFake is the fake mailbox of the tests: me@example.com, two messages a
// page, dated from now, with the user label Clients/Acme (Label_7).
func newFake() *Fake {
	f := NewFake("me@example.com")
	f.pageSize, f.now = 2, func() time.Time { return now }
	f.labels = []*gm.Label{{Id: "Label_7", Name: "Clients/Acme", Type: "user"}}
	return f
}

// faultWhile fails fake's calls of op with an error of kind (googlefake)
// while on is set; empty op is every call.
func faultWhile(fake *Fake, op, kind string, on *atomic.Bool) {
	fake.Fault = func(m string) error {
		if on.Load() && (op == "" || m == op) {
			return googlefake.Error(kind, "test")
		}
		return nil
	}
}

// --- connector tests ---

func newTestConnector(t *testing.T, fake *Fake) (*Connector, *secrets.Memory) {
	t.Helper()
	sec := secrets.NewMemory()
	_ = sec.Set(google.SecretClient, `{"client_id":"id","client_secret":"s"}`)
	_ = sec.Set(google.SecretTokenPfx+"work", `{"refresh_token":"r"}`)
	b, _ := json.Marshal([]google.Account{{Alias: "work", Email: "me@example.com", LoginAt: now}})
	_ = sec.Set(google.SecretAccounts, string(b))
	c := New()
	c.log = slog.New(slog.DiscardHandler)
	c.secrets = sec
	c.now = func() time.Time { return now }
	c.poll, c.every = 20*time.Millisecond, 20*time.Millisecond
	c.newAPI = func(context.Context, google.Account, *http.Client, *connector.Pacer) (api, error) { return fake, nil }
	if err := c.open(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop(context.Background()) })
	return c, sec
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *Connector) stateOf() string {
	st := c.accountStatus(context.Background(), email.Account{ID: "gmail:work", Alias: "work"})
	return st.State
}

func (c *Connector) count(t *testing.T) int {
	t.Helper()
	st, err := c.store.Stats(context.Background(), "gmail:work")
	if err != nil {
		t.Fatal(err)
	}
	return st.Messages
}

func TestSyncBackfillHistoryAndTools(t *testing.T) {
	fake := newFake()
	// Five messages inside the 30-day window, one outside.
	fake.add(newMsg("m1", "t1", 1, "Ann <ann@acme.example>", "Pakkumine", plain("Saadan pakkumise homme."), "INBOX"))
	fake.add(newMsg("m2", "t1", 0, "Me <me@example.com>", "Re: Pakkumine", plain("Aitäh!\n\nOn Mon, 20 Oct 2026 at 10:00, Ann <ann@acme.example> wrote:\n> Saadan pakkumise homme."), "SENT"))
	fake.add(newMsg("m3", "t2", 3, "Bob <bob@beta.example>", "Lunch", plain("Lunch on Friday?"), "INBOX", "UNREAD"))
	fake.add(newMsg("m4", "t3", 10, "News <news@x.example>", "Weekly", plain("News"), "INBOX", "Label_7"))
	fake.add(newMsg("m5", "t4", 20, "Cy <cy@x.example>", "Invoice", plain("Invoice attached"), "INBOX"))
	fake.add(newMsg("old", "t9", 60, "Old <old@x.example>", "Archive offer", plain("old mail"), "INBOX"))
	fake.history = nil // the mailbox existed before Middlebird; only later changes are history

	c, _ := newTestConnector(t, fake)
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.stateOf() == email.AccountOK })
	if n := c.count(t); n != 5 {
		t.Fatalf("indexed %d messages, want the 5 inside the window", n)
	}
	if h := c.Health(context.Background()); h.Status != connector.StatusOK {
		t.Errorf("health = %+v", h)
	}

	// New mail, a label change and a deletion arrive through history.
	fake.add(newMsg("m6", "t2", 0, "Bob <bob@beta.example>", "Re: Lunch", plain("Or Saturday"), "INBOX", "UNREAD"))
	fake.relabel("m3", nil, []string{"UNREAD"}, true)
	fake.remove("m5", true)
	waitFor(t, "history", func() bool {
		m3, _ := c.store.GetMessage(context.Background(), "gmail:work/t2/m3")
		m5, _ := c.store.GetMessage(context.Background(), "gmail:work/t4/m5")
		return c.count(t) == 5 && !m3.Unread && m5.Deleted
	})

	var count int
	var message, owner string
	if err := c.store.Index().Reader().QueryRowContext(t.Context(), `SELECT COUNT(*),COALESCE(MAX(m.id),''),COALESCE(MAX(a.owner),'') FROM inbox_arrivals a JOIN messages m ON m.seq=a.message_seq`).Scan(&count, &message, &owner); err != nil || count != 1 || message != "gmail:work/t2/m6" || owner == "" {
		t.Fatalf("incremental receipts: %d %q %q %v", count, message, owner, err)
	}

	// Widening the window indexes only the older mail.
	gets := fake.gets
	if err := c.store.SetSyncWindow(context.Background(), "gmail:work", time.Time{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "widened backfill", func() bool { return c.count(t) == 6 && c.stateOf() == email.AccountOK })
	if fake.gets-gets != 1 {
		t.Errorf("widening fetched %d messages, want 1", fake.gets-gets)
	}

	// --- tools, through the gateway ---
	ctx := context.Background()
	call := toolCaller(t, c)

	n, ok := messaging.Networks.Lookup(ID)
	if !ok {
		t.Fatal("not registered for the inbox tools")
	}
	if as, err := n.Accounts(ctx); err != nil || len(as) != 1 || as[0].Name != "me@example.com" || as[0].ID != "gmail:work" || !strings.Contains(as[0].Sync, "all mail") ||
		!as[0].SyncComplete || as[0].Index.Messages != 6 || as[0].Handle != "gmail:me@example.com" {
		t.Errorf("accounts = %+v %v", as, err)
	}

	// Threads read newest first, quoted history trimmed unless kept.
	gt, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: "gmail:work/t1"})
	if err != nil || len(gt.Messages) != 2 || gt.Messages[0].Text != "Aitäh!" || !gt.Messages[0].Email.QuotedTrimmed || gt.Messages[1].SenderName != "Ann" ||
		gt.Messages[1].SenderID != "gmail:ann@acme.example" || gt.Conversation.Name != "Pakkumine" || len(gt.Participants) == 0 {
		t.Errorf("thread = %+v %v", gt, err)
	}
	if gt, _ = n.Messages(ctx, messaging.MessagesRequest{ConversationID: "gmail:work/t1", KeepQuoted: true}); !strings.Contains(gt.Messages[0].Text, "wrote:") {
		t.Errorf("untrimmed = %+v", gt.Messages)
	}
	if gt, _ = n.Messages(ctx, messaging.MessagesRequest{ConversationID: "gmail:work/t1", Limit: 1}); len(gt.Messages) != 1 || gt.NextCursor == "" {
		t.Errorf("page = %+v", gt)
	} else if older, _ := n.Messages(ctx, messaging.MessagesRequest{ConversationID: "gmail:work/t1", Limit: 1, Cursor: gt.NextCursor}); len(older.Messages) != 1 || older.Messages[0].SenderName != "Ann" || older.NextCursor != "" {
		t.Errorf("older page = %+v", older)
	}

	var gmo email.GetMessageOutput
	call("email_get_message", map[string]any{"message_id": "gmail:work/t1/m1", "include_raw": true}, &gmo)
	if gmo.Message.Subject != "Pakkumine" || gmo.Message.MessageIDHeader != "<m1@mail>" || !strings.Contains(gmo.Raw, "Subject: raw") {
		t.Errorf("message = %+v raw=%q", gmo.Message, gmo.Raw)
	}
	if msg := call("email_get_message", map[string]any{"message_id": "gmail:work/t4/m5"}, nil); !strings.Contains(msg, "deleted") {
		t.Errorf("deleted message = %q", msg)
	}

	// Server search finds threads outside the index; get_thread reads them live.
	fake.mu.Lock()
	fake.msgs["far"] = newMsg("far", "t10", 400, "Far <far@x.example>", "Ancient offer", plain("very old"), "INBOX")
	fake.mu.Unlock()
	var st email.SearchThreadsOutput
	call("email_search_threads", map[string]any{"query": "offer"}, &st)
	if len(st.Threads) != 2 {
		t.Fatalf("server search = %+v", st.Threads)
	}
	var far email.ThreadInfo
	for _, th := range st.Threads {
		if th.ID == "gmail:work/t10" {
			far = th
		}
	}
	if far.InIndex || far.Subject != "Ancient offer" {
		t.Errorf("far thread = %+v", far)
	}
	// Reading a thread outside the window indexes it, so it reads like any
	// other from then on.
	if gt, err = n.Messages(ctx, messaging.MessagesRequest{ConversationID: "gmail:work/t10"}); err != nil || len(gt.Messages) != 1 || gt.Messages[0].Text != "very old" {
		t.Errorf("far thread = %+v %v", gt, err)
	}
	if _, err := c.store.GetMessage(ctx, "gmail:work/t10/far"); err != nil {
		t.Errorf("far thread not indexed: %v", err)
	}
	if msg := call("email_search_threads", map[string]any{"query": " "}, nil); !strings.Contains(msg, "query is required") {
		t.Errorf("empty query error = %q", msg)
	}

	var ll email.ListLabelsOutput
	call("email_list_labels", map[string]any{}, &ll)
	if len(ll.Labels) != 3 || ll.Labels[0].Name != "INBOX" || ll.Labels[0].Messages != 6 {
		t.Errorf("labels = %+v", ll.Labels)
	}

}

func TestLostHistoryResync(t *testing.T) {
	fake := newFake()
	fake.add(newMsg("a", "ta", 1, "a@x.example", "A", plain("a"), "INBOX"))
	fake.add(newMsg("b", "tb", 2, "b@x.example", "B", plain("b"), "INBOX"))
	c, _ := newTestConnector(t, fake)
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.count(t) == 2 && c.stateOf() == email.AccountOK })

	// A label changed outside retained history is reconciled without an invented tag event.
	fake.relabel("a", []string{"Label_7"}, nil, false)
	// History expires while a message is deleted and another arrives.
	fake.remove("b", false)
	fake.add(newMsg("c", "tc", 0, "c@x.example", "C", plain("c"), "INBOX"))
	fake.expireHistory()
	waitFor(t, "resync", func() bool {
		b, _ := c.store.GetMessage(context.Background(), "gmail:work/tb/b")
		return c.count(t) == 2 && b.Deleted && c.stateOf() == email.AccountOK
	})
	var count int
	if err := c.store.Index().Reader().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM inbox_tag_events").Scan(&count); err != nil || count != 0 {
		t.Fatalf("resync invented tag receipts %d: %v", count, err)
	}
}

// until waits up to 5 s for cond, off the test's goroutine (where waitFor,
// which fails the test, may not run).
func until(cond func() bool) {
	for deadline := time.Now().Add(5 * time.Second); !cond() && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
}

// History that expires while the backfill lists the window drops the run:
// the resync lists the window from the start, and deletes none of it.
func TestHistoryLostDuringBackfill(t *testing.T) {
	ctx := context.Background()
	fake := newFake()
	fake.pageSize = 1
	for i, id := range []string{"a", "b", "c"} {
		fake.add(newMsg(id, "t"+id, i+1, id+"@x.example", id, plain(id), "INBOX"))
	}
	c, _ := newTestConnector(t, fake)
	var lists atomic.Int32
	fake.Fault = func(op string) error {
		if op == "ListMessages" && lists.Add(1) == 2 {
			// The second page comes back once Middlebird has found the history gone.
			fake.expireHistory()
			until(func() bool { st, _, _ := c.store.Sync(ctx, "gmail:work"); return st.Resync })
		}
		return nil
	}
	c.startLoop()
	waitFor(t, "resync", func() bool { return c.count(t) == 3 && c.stateOf() == email.AccountOK })
	for _, id := range []string{"a", "b", "c"} {
		if m, err := c.store.GetMessage(ctx, "gmail:work/t"+id+"/"+id); err != nil || m.Deleted {
			t.Errorf("%s = %+v %v", id, m, err)
		}
	}
}

// Mail that arrives while a resync lists the window is kept, though the
// listing had got past it.
func TestMailDuringResync(t *testing.T) {
	ctx := context.Background()
	fake := newFake()
	fake.pageSize = 1
	fake.add(newMsg("a", "ta", 1, "a@x.example", "A", plain("a"), "INBOX"))
	fake.add(newMsg("b", "tb", 2, "b@x.example", "B", plain("b"), "INBOX"))
	c, _ := newTestConnector(t, fake)
	var resyncing atomic.Bool
	var lists atomic.Int32
	indexed := func() bool { _, err := c.store.GetMessage(ctx, "gmail:work/tn/n"); return err == nil }
	fake.Fault = func(op string) error {
		if op == "ListMessages" && resyncing.Load() && lists.Add(1) == 2 {
			// New mail comes while the resync lists its second page,
			// which comes back once the mail is indexed.
			fake.add(newMsg("n", "tn", 0, "n@x.example", "N", plain("n"), "INBOX"))
			until(indexed)
		}
		return nil
	}
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.count(t) == 2 && c.stateOf() == email.AccountOK })

	resyncing.Store(true)
	fake.expireHistory()
	waitFor(t, "resync", func() bool {
		st, _, _ := c.store.Sync(ctx, "gmail:work")
		return indexed() && st.Complete() && !st.Resync && c.stateOf() == email.AccountOK
	})
	if n, _ := c.store.GetMessage(ctx, "gmail:work/tn/n"); n.Deleted || c.count(t) != 3 {
		t.Errorf("after the resync: n = %+v, %d messages", n, c.count(t))
	}
}

// A resync deletes only what Gmail no longer has: its listing leaves out
// spam and trash, which stay. The mail it keeps gets the labels Gmail has
// for it, which changed while the history was lost too.
func TestResyncKeepsSpamAndTrash(t *testing.T) {
	ctx := context.Background()
	fake := newFake()
	ids := []string{"a", "b", "g", "t", "p", "r"}
	for i, id := range ids {
		fake.add(newMsg(id, "t"+id, i+1, id+"@x.example", id, plain(id), email.LabelInbox, email.LabelUnread))
	}
	c, _ := newTestConnector(t, fake)
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.count(t) == len(ids) && c.stateOf() == email.AccountOK })

	// b goes to the trash and spam s arrives; then the history expires
	// while g is deleted, t goes to the trash, p to spam, and r is read
	// and archived.
	fake.relabel("b", []string{email.LabelTrash}, []string{email.LabelInbox}, true)
	fake.add(newMsg("s", "ts", 0, "s@x.example", "s", plain("s"), email.LabelSpam))
	get := func(id string) (email.Message, error) { return c.store.GetMessage(ctx, "gmail:work/t"+id+"/"+id) }
	labelled := func(id, label string) bool { m, err := get(id); return err == nil && slices.Contains(m.Labels, label) }
	waitFor(t, "trash and spam", func() bool { return labelled("b", email.LabelTrash) && labelled("s", email.LabelSpam) })
	fake.remove("g", false)
	fake.relabel("t", []string{email.LabelTrash}, []string{email.LabelInbox}, false)
	fake.relabel("p", []string{email.LabelSpam}, []string{email.LabelInbox}, false)
	fake.relabel("r", nil, []string{email.LabelInbox, email.LabelUnread}, false)
	fake.expireHistory()
	waitFor(t, "resync", func() bool {
		st, _, _ := c.store.Sync(ctx, "gmail:work")
		g, _ := get("g")
		return g.Deleted && st.Complete() && !st.Resync && c.stateOf() == email.AccountOK
	})
	for id, want := range map[string][]string{
		"a": {email.LabelInbox, email.LabelUnread},
		"b": {email.LabelTrash, email.LabelUnread},
		"s": {email.LabelSpam},
		"t": {email.LabelTrash, email.LabelUnread},
		"p": {email.LabelSpam, email.LabelUnread},
		"r": {},
	} {
		if m, err := get(id); err != nil || m.Deleted || !slices.Equal(m.Labels, want) || m.Unread != slices.Contains(want, email.LabelUnread) {
			t.Errorf("%s: deleted %t, labels %v, unread %t (%v); want labels %v", id, m.Deleted, m.Labels, m.Unread, err, want)
		}
	}
}

// A resync left half done without a record of all it listed (as an older
// build could leave it) goes on from its page, and keeps the mail it
// missed: only what Gmail no longer has is deleted.
func TestResumedResync(t *testing.T) {
	ctx := context.Background()
	fake := newFake()
	fake.pageSize = 1
	for i, id := range []string{"a", "b", "c", "g"} {
		fake.add(newMsg(id, "t"+id, i+1, id+"@x.example", id, plain(id), "INBOX"))
	}
	c, _ := newTestConnector(t, fake)
	var msgs []email.Message
	for _, id := range []string{"a", "b", "c", "g"} {
		m, _ := fake.GetMessage(ctx, id, "full")
		msgs = append(msgs, convert(ctx, "gmail:work", m, nil))
	}
	fake.remove("g", false)
	const acct = "gmail:work"
	since := now.AddDate(0, 0, -defaultWindowDays).UnixMilli()
	for _, err := range []error{
		c.store.PutMessages(ctx, msgs),
		c.store.EnsureSync(ctx, acct, sqlindex.FromMS(since)),
		c.resetCoverage(ctx, acct, fake.historyID),
		c.store.StartSyncRun(ctx, acct, since),
		c.store.SaveSyncPage(ctx, acct, since, "1", 0), // a, on the first page, is not recorded as listed
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	c.startLoop()
	waitFor(t, "resync", func() bool {
		st, _, _ := c.store.Sync(ctx, acct)
		return st.Complete() && !st.Resync && c.stateOf() == email.AccountOK
	})
	for id, deleted := range map[string]bool{"a": false, "b": false, "c": false, "g": true} {
		if m, err := c.store.GetMessage(ctx, "gmail:work/t"+id+"/"+id); err != nil || m.Deleted != deleted {
			t.Errorf("%s: deleted = %t, want %t (%v)", id, m.Deleted, deleted, err)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !slices.Equal(fake.pages, []string{"1", "2"}) {
		t.Errorf("listed pages %q, want the resync to go on from page 1", fake.pages)
	}
}

// failGets is the fake with the next get of each message in next, by
// format and ID ("minimal/t"), failing with its error.
type failGets struct {
	*Fake
	mu   sync.Mutex
	next map[string]error
}

func (f *failGets) GetMessage(ctx context.Context, id, format string) (*gm.Message, error) {
	f.mu.Lock()
	err, ok := f.next[format+"/"+id]
	delete(f.next, format+"/"+id)
	f.mu.Unlock()
	if ok {
		return nil, err
	}
	return f.Fake.GetMessage(ctx, id, format)
}

// throttled is Gmail asking to wait, for no time.
func throttled() error {
	return &connector.Limited{Account: "gmail:work", Until: time.Now(), Err: errors.New("429")}
}

// A page whose fetches fail partway (Gmail throttles b, after a is
// fetched: fetches start in the page's order) is listed again, and counts
// what it stored once: the page listed again finds a indexed.
func TestPageFetchFails(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ids   []string
		pages []string
	}{
		{"last page", []string{"a", "b"}, []string{"", ""}},
		{"first of two", []string{"a", "b", "c"}, []string{"", "", "2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fake := newFake()
			for i, id := range tc.ids {
				fake.add(newMsg(id, "t"+id, i+1, id+"@x.example", id, plain(id), email.LabelInbox))
			}
			c, _ := newTestConnector(t, fake)
			faults := &failGets{Fake: fake, next: map[string]error{"full/b": throttled()}}
			c.newAPI = func(context.Context, google.Account, *http.Client, *connector.Pacer) (api, error) { return faults, nil }
			c.startLoop()
			var st email.SyncState
			waitFor(t, "backfill", func() bool {
				st, _, _ = c.store.Sync(ctx, "gmail:work")
				return c.count(t) == len(tc.ids) && st.Complete() && c.stateOf() == email.AccountOK
			})
			if st.Fetched != len(tc.ids) {
				t.Errorf("fetched %d, want %d: each message once", st.Fetched, len(tc.ids))
			}
			fake.mu.Lock()
			defer fake.mu.Unlock()
			if !slices.Equal(fake.pages, tc.pages) {
				t.Errorf("listed pages %q, want %q", fake.pages, tc.pages)
			}
		})
	}
}

// A resync that fails at its end, looking up the mail it did not list,
// lists its last page again, not the whole window, and counts what that
// page fetched once.
func TestResyncEndFails(t *testing.T) {
	ctx := context.Background()
	fake := newFake()
	ids := []string{"a", "b", "c", "d", "t"}
	for i, id := range ids {
		fake.add(newMsg(id, "t"+id, i+1, id+"@x.example", id, plain(id), email.LabelInbox))
	}
	c, _ := newTestConnector(t, fake)
	faults := &failGets{Fake: fake, next: map[string]error{}}
	c.newAPI = func(context.Context, google.Account, *http.Client, *connector.Pacer) (api, error) { return faults, nil }
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.count(t) == len(ids) && c.stateOf() == email.AccountOK })

	// While the history is lost, t goes to the trash, and Gmail throttles
	// the first lookup of it, at the resync's end; o, never indexed (it was
	// in the spam, say), comes back on the window's last page.
	fake.relabel("t", []string{email.LabelTrash}, []string{email.LabelInbox}, false)
	faults.mu.Lock()
	faults.next["minimal/t"] = throttled()
	faults.mu.Unlock()
	fake.mu.Lock()
	o := newMsg("o", "to", 25, "o@x.example", "o", plain("o"), email.LabelInbox)
	fake.msgs[o.Id] = o
	fake.pages = nil
	fake.mu.Unlock()
	fake.expireHistory()
	var st email.SyncState
	waitFor(t, "resync", func() bool {
		st, _, _ = c.store.Sync(ctx, "gmail:work")
		m, _ := c.store.GetMessage(ctx, "gmail:work/tt/t")
		return st.Complete() && !st.Resync && c.stateOf() == email.AccountOK && slices.Contains(m.Labels, email.LabelTrash)
	})
	if st.Fetched != 1 {
		t.Errorf("fetched %d, want 1: o, once", st.Fetched)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !slices.Equal(fake.pages, []string{"", "2", "4", "4"}) {
		t.Errorf("listed pages %q, want the window once and then its last page again", fake.pages)
	}
}

// A resync looks up the indexed mail older than its window too: threads
// read outside the window are indexed, and their changes went with the
// history as well.
func TestResyncOutsideWindow(t *testing.T) {
	ctx := context.Background()
	fake := newFake()
	fake.add(newMsg("a", "ta", 1, "a@x.example", "a", plain("a"), email.LabelInbox, email.LabelUnread))
	c, _ := newTestConnector(t, fake)
	c.startLoop()
	waitFor(t, "backfill", func() bool { return c.count(t) == 1 && c.stateOf() == email.AccountOK })

	// Old threads are read, which indexes them: far, gone, and o, which
	// then gets a reply n inside the window.
	fake.mu.Lock()
	for _, m := range []*gm.Message{
		newMsg("far", "tfar", 400, "far@x.example", "Far", plain("far"), email.LabelInbox, email.LabelUnread),
		newMsg("gone", "tgone", 400, "gone@x.example", "Gone", plain("gone"), email.LabelInbox),
		newMsg("o", "to", 400, "o@x.example", "Old", plain("old"), email.LabelInbox, email.LabelUnread),
	} {
		fake.msgs[m.Id] = m
	}
	fake.mu.Unlock()
	n, _ := messaging.Networks.Lookup(ID)
	for _, conv := range []string{"gmail:work/tfar", "gmail:work/tgone", "gmail:work/to"} {
		if _, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: conv}); err != nil {
			t.Fatal(err)
		}
	}
	fake.add(newMsg("n", "to", 1, "o@x.example", "Re: Old", plain("new"), email.LabelInbox, email.LabelUnread))
	waitFor(t, "the reply", func() bool { _, err := c.store.GetMessage(ctx, "gmail:work/to/n"); return err == nil })

	// While the history is lost, far goes to the trash, gone is deleted,
	// and o's thread is read and archived.
	fake.relabel("far", []string{email.LabelTrash}, []string{email.LabelInbox}, false)
	fake.remove("gone", false)
	fake.relabel("o", nil, []string{email.LabelInbox, email.LabelUnread}, false)
	fake.relabel("n", nil, []string{email.LabelInbox, email.LabelUnread}, false)
	fake.expireHistory()
	waitFor(t, "resync", func() bool {
		st, _, _ := c.store.Sync(ctx, "gmail:work")
		gone, _ := c.store.GetMessage(ctx, "gmail:work/tgone/gone")
		return gone.Deleted && st.Complete() && !st.Resync && c.stateOf() == email.AccountOK
	})
	if far, err := c.store.GetMessage(ctx, "gmail:work/tfar/far"); err != nil || !slices.Equal(far.Labels, []string{email.LabelTrash, email.LabelUnread}) {
		t.Errorf("far: labels %v (%v), want [TRASH UNREAD]", far.Labels, err)
	}
	if conv, err := c.store.Index().GetConversation(ctx, "gmail:work/to"); err != nil || !conv.Archived || conv.UnreadCount != 0 {
		t.Errorf("o's conversation: archived %t, unread %d (%v); want archived and read", conv.Archived, conv.UnreadCount, err)
	}
}

func TestAuthErrorAndNewLogin(t *testing.T) {
	fake := newFake()
	var revoked atomic.Bool
	revoked.Store(true)
	faultWhile(fake, "", googlefake.AuthRevoked, &revoked)
	c, sec := newTestConnector(t, fake)
	c.startLoop()
	waitFor(t, "auth error", func() bool { return c.stateOf() == email.AccountAuthError })
	h := c.Health(context.Background())
	if h.Status != connector.StatusDown || !strings.Contains(h.Detail, "work") || !strings.Contains(h.Detail, "middlebird gmail login --alias work") {
		t.Errorf("health = %+v", h)
	}
	// A new login (new login_at) restarts the account.
	revoked.Store(false)
	b, _ := json.Marshal([]google.Account{{Alias: "work", Email: "me@example.com", LoginAt: now.Add(time.Hour)}})
	_ = sec.Set(google.SecretAccounts, string(b))
	waitFor(t, "recovery", func() bool { return c.stateOf() == email.AccountOK })

	// Logging out stops the worker.
	_ = sec.Set(google.SecretAccounts, "[]")
	waitFor(t, "logout", func() bool { return c.stateOf() == email.AccountRemoved })
	if h := c.Health(context.Background()); h.Status != connector.StatusDown {
		t.Errorf("health after logout = %+v", h)
	}
}

func TestLoginRejectsBadAlias(t *testing.T) {
	err := Login(context.Background(), LoginOptions{Alias: "Work Mail", Secrets: secrets.NewMemory(), Out: &strings.Builder{}})
	if err == nil || !strings.Contains(err.Error(), "not valid") {
		t.Errorf("err = %v", err)
	}
	err = Login(context.Background(), LoginOptions{Alias: "work", Secrets: secrets.NewMemory(), Out: &strings.Builder{}})
	if !errors.Is(err, google.ErrNoClient) {
		t.Errorf("no client err = %v", err)
	}
}

func TestLoginWithoutGmailScope(t *testing.T) {
	c, sec := newTestConnector(t, newFake())
	b, _ := json.Marshal([]google.Account{{Alias: "work", Email: "me@example.com", LoginAt: now, Scopes: []string{google.ScopeTasks}}})
	_ = sec.Set(google.SecretAccounts, string(b))
	c.startLoop()
	waitFor(t, "auth error", func() bool { return c.stateOf() == email.AccountAuthError })
	st := c.accountStatus(context.Background(), email.Account{ID: "gmail:work", Alias: "work"})
	if !strings.Contains(st.Detail, "middlebird gmail login --alias work") || !strings.Contains(st.Detail, "allow Gmail") {
		t.Errorf("detail = %q", st.Detail)
	}
}
