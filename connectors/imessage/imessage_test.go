package imessage

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

func init() {
	pollInterval = 10 * time.Millisecond
	appearTimeout = 300 * time.Millisecond
	settleTimeout = 200 * time.Millisecond
	verifyPoll = 10 * time.Millisecond
}

// chat.db schema subset, with the columns the connector reads.
const fixtureSchema = `
CREATE TABLE handle (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL, service TEXT);
CREATE TABLE chat (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE NOT NULL, style INTEGER, chat_identifier TEXT,
	service_name TEXT, display_name TEXT, is_archived INTEGER DEFAULT 0);
CREATE TABLE message (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, guid TEXT UNIQUE NOT NULL, text TEXT, attributedBody BLOB,
	handle_id INTEGER DEFAULT 0, is_from_me INTEGER DEFAULT 0, date INTEGER, date_edited INTEGER DEFAULT 0, date_retracted INTEGER DEFAULT 0,
	item_type INTEGER DEFAULT 0, associated_message_type INTEGER DEFAULT 0, cache_has_attachments INTEGER DEFAULT 0,
	is_audio_message INTEGER DEFAULT 0, is_read INTEGER DEFAULT 0, error INTEGER DEFAULT 0, is_sent INTEGER DEFAULT 0,
	is_delivered INTEGER DEFAULT 0, thread_originator_guid TEXT, associated_message_guid TEXT);
CREATE TABLE chat_message_join (chat_id INTEGER, message_id INTEGER, PRIMARY KEY (chat_id, message_id));
CREATE TABLE chat_handle_join (chat_id INTEGER, handle_id INTEGER);
CREATE TABLE attachment (ROWID INTEGER PRIMARY KEY AUTOINCREMENT, filename TEXT, mime_type TEXT, transfer_name TEXT, total_bytes INTEGER, is_sticker INTEGER DEFAULT 0);
CREATE TABLE message_attachment_join (message_id INTEGER, attachment_id INTEGER);

INSERT INTO handle (ROWID, id) VALUES (1, '+12025550161'), (2, 'jane@example.com'), (3, '+12025550165');
INSERT INTO chat (ROWID, guid, style, chat_identifier, service_name, display_name) VALUES
	(1, 'any;-;+12025550161', 45, '+12025550161', 'iMessage', ''),
	(2, 'any;+;chat111', 43, 'chat111', 'iMessage', 'Family'),
	(3, 'SMS;-;+12025550161', 45, '+12025550161', 'SMS', ''),
	(4, 'any;+;chat222', 43, 'chat222', 'iMessage', '');
INSERT INTO chat_handle_join VALUES (1, 1), (2, 1), (2, 2), (3, 1), (4, 2), (4, 3);
`

// Contacts fixture: AddressBook-v22.abcddb tables.
const addressBookSchema = `
CREATE TABLE ZABCDRECORD (Z_PK INTEGER PRIMARY KEY, ZFIRSTNAME TEXT, ZLASTNAME TEXT, ZNICKNAME TEXT, ZORGANIZATION TEXT);
CREATE TABLE ZABCDPHONENUMBER (Z_PK INTEGER PRIMARY KEY, ZOWNER INTEGER, ZFULLNUMBER TEXT);
CREATE TABLE ZABCDEMAILADDRESS (Z_PK INTEGER PRIMARY KEY, ZOWNER INTEGER, ZADDRESS TEXT);
INSERT INTO ZABCDRECORD VALUES (1, 'Mari', 'Example', NULL, NULL), (2, NULL, NULL, NULL, 'Jane Corp');
INSERT INTO ZABCDPHONENUMBER VALUES (1, 1, '+12025550161');
INSERT INTO ZABCDEMAILADDRESS VALUES (1, 2, 'Jane@Example.com');
`

// appleNS converts a time to chat.db's nanoseconds since 2001.
func appleNS(t time.Time) int64 { return t.UnixNano() - appleEpoch*1e9 }

// body builds a minimal typedstream attributedBody holding s.
func body(s string) []byte {
	b := []byte("\x04\x0bstreamtyped\x81\xe8\x03\x84\x01@\x84\x84\x84\x12NSAttributedString\x00\x84\x84\x08NSObject\x00\x85\x92\x84\x84\x84\x08NSString\x01\x94\x84\x01+")
	if len(s) < 0x80 {
		b = append(b, byte(len(s)))
	} else {
		b = append(b, 0x81, byte(len(s)), byte(len(s)>>8))
	}
	b = append(b, s...)
	return append(b, "\x86\x84\x02iI\x01"...)
}

type fixture struct {
	t    *testing.T
	home string
	db   *sql.DB
	mu   sync.Mutex
	next int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, "Library", "Messages")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "chat.db")+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(fixtureSchema); err != nil {
		t.Fatal(err)
	}
	ab := filepath.Join(home, "Library", "Application Support", "AddressBook", "Sources", "ABC")
	if err := os.MkdirAll(ab, 0o700); err != nil {
		t.Fatal(err)
	}
	adb, err := sql.Open("sqlite", "file:"+filepath.Join(ab, "AddressBook-v22.abcddb"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adb.Exec(addressBookSchema); err != nil {
		t.Fatal(err)
	}
	_ = adb.Close()
	return &fixture{t: t, home: home, db: db}
}

type row struct {
	chat, handle      int64
	text              string
	body              []byte
	fromMe            bool
	at                time.Time
	itemType, assoc   int
	assocGUID         string
	sent, read        bool
	errCode           int
	thread            string
	attachMIME, aName string
}

func (f *fixture) insert(r row) (int64, string) {
	f.t.Helper()
	f.mu.Lock()
	f.next++
	guid := "GUID-" + strings.Repeat("0", 3) + string(rune('A'+f.next%26)) + "-" + time.Now().Format("150405.000000000")
	f.mu.Unlock()
	var text any
	if r.text != "" {
		text = r.text
	}
	if r.at.IsZero() {
		r.at = time.Now()
	}
	res, err := f.db.Exec(`INSERT INTO message (guid, text, attributedBody, handle_id, is_from_me, date, item_type, associated_message_type,
		cache_has_attachments, is_read, error, is_sent, thread_originator_guid, associated_message_guid) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		guid, text, r.body, r.handle, r.fromMe, appleNS(r.at), r.itemType, r.assoc, r.attachMIME != "", r.read, r.errCode, r.sent, nullable(r.thread),
		nullable(r.assocGUID))
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := f.db.Exec(`INSERT INTO chat_message_join VALUES (?, ?)`, r.chat, id); err != nil {
		f.t.Fatal(err)
	}
	if r.attachMIME != "" {
		res, err := f.db.Exec(`INSERT INTO attachment (filename, mime_type, transfer_name, total_bytes) VALUES (?, ?, ?, 1234)`,
			"~/Library/Messages/Attachments/ab/"+r.aName, r.attachMIME, r.aName)
		if err != nil {
			f.t.Fatal(err)
		}
		aid, _ := res.LastInsertId()
		if _, err := f.db.Exec(`INSERT INTO message_attachment_join VALUES (?, ?)`, id, aid); err != nil {
			f.t.Fatal(err)
		}
	}
	return id, guid
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func (f *fixture) start(ctx context.Context) *Connector {
	f.t.Helper()
	c := New()
	c.home = f.home
	if err := c.Start(ctx, connector.Env{DataDir: filepath.Join(f.t.TempDir(), "data", "connectors", ID), Secrets: secrets.NewMemory(), Logger: quiet()}); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = c.Stop(context.Background()) })
	return c
}

// waitFor polls cond until it holds or a second passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDecodeAttributedBody(t *testing.T) {
	for _, s := range []string{"hello", "Tere! 👋 kuidas läheb?", strings.Repeat("long text ", 40)} {
		if got := decodeAttributedBody(body(s)); got != s {
			t.Errorf("decode(%q) = %q", s, got)
		}
	}
	for _, b := range [][]byte{nil, []byte("NSString"), []byte("NSString\x01\x94\x84\x01+\x7fshort"), []byte("no string here")} {
		if got := decodeAttributedBody(b); got != "" {
			t.Errorf("decode(%q) = %q, want empty", b, got)
		}
	}
}

func TestAppleTime(t *testing.T) {
	want := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	if got := appleTime(appleNS(want)); !got.Equal(want) {
		t.Errorf("ns: got %v", got)
	}
	if got := appleTime(want.Unix() - appleEpoch); !got.Equal(want) {
		t.Errorf("seconds: got %v", got)
	}
}

func TestIngest(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	t0 := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	_, g1 := f.insert(row{chat: 1, handle: 1, text: "Tere!", at: t0, read: true})
	f.insert(row{chat: 3, handle: 1, body: body("SMS from the attributed body"), at: t0.Add(time.Minute)})
	f.insert(row{chat: 1, handle: 0, fromMe: true, text: "reply", at: t0.Add(2 * time.Minute), thread: g1, sent: true, read: true})
	f.insert(row{chat: 1, handle: 1, text: "Loved “Tere!”", assoc: 2000, assocGUID: "p:0/" + g1, at: t0.Add(3 * time.Minute)})    // tapback: a reaction
	f.insert(row{chat: 1, fromMe: true, text: "Liked “Tere!”", assoc: 2001, assocGUID: "p:0/" + g1, at: t0.Add(3 * time.Minute)}) // taken back below
	f.insert(row{chat: 1, fromMe: true, text: "Removed a like", assoc: 3001, assocGUID: "p:0/" + g1, at: t0.Add(3 * time.Minute)})
	f.insert(row{chat: 2, handle: 0, itemType: 2, at: t0.Add(4 * time.Minute)}) // group renamed: skipped
	f.insert(row{chat: 2, handle: 2, text: "￼", attachMIME: "image/jpeg", aName: "IMG_1.jpeg", at: t0.Add(5 * time.Minute)})
	f.insert(row{chat: 4, handle: 3, text: "hi all", at: t0.Add(6 * time.Minute)})
	f.insert(row{chat: 1, handle: 1, text: "see https://example.com", attachMIME: "", at: t0.Add(7 * time.Minute)})

	c := f.start(ctx)
	waitFor(t, "initial sync", func() bool { return c.Health(ctx).Status == connector.StatusOK })

	conv, err := c.msgs.GetConversation(ctx, "imessage:+12025550161")
	if err != nil {
		t.Fatal(err)
	}
	if conv.Name != "Mari Example" || conv.Type != messaging.Direct {
		t.Errorf("direct conversation = %+v; want contact name via suffix match", conv)
	}
	if conv.UnreadCount != 2 {
		t.Errorf("unread = %d, want 2 (the SMS and the link; tapbacks do not count)", conv.UnreadCount)
	}
	msgs, _, err := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: conv.ID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("got %d messages in merged iMessage+SMS conversation, want 4: %+v", len(msgs), msgs)
	}
	if msgs[2].Text != "SMS from the attributed body" {
		t.Errorf("attributedBody text = %q", msgs[2].Text)
	}
	if r := msgs[1]; !r.FromMe || r.SenderID != selfID || r.ReplyToID != "imessage:+12025550161/"+g1 {
		t.Errorf("reply = %+v", r)
	}
	if msgs[3].SenderName != "Mari Example" {
		t.Errorf("sender name = %q", msgs[3].SenderName)
	}
	if r := msgs[3].Reactions; len(r) != 1 || r[0].Emoji != "❤️" || r[0].SenderID != personID("+12025550161") {
		t.Errorf("tapbacks = %+v", r)
	}

	fam, _ := c.msgs.GetConversation(ctx, "imessage:chat111")
	if fam.Name != "Family" || fam.Type != messaging.Group {
		t.Errorf("group = %+v", fam)
	}
	fm, _, _ := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: fam.ID, Limit: 10})
	if len(fm) != 1 || fm[0].Kind != messaging.KindImage || fm[0].Text != "" || fm[0].Media == nil || fm[0].SenderName != "Jane Corp" {
		t.Errorf("group image = %+v", fm)
	}
	// The image is read from Messages' attachments folder, and only there.
	if _, err := c.download(ctx, fm[0]); err == nil || !strings.Contains(err.Error(), "not on this Mac") {
		t.Errorf("missing file = %v", err)
	}
	adir := filepath.Join(f.home, "Library", "Messages", "Attachments", "ab")
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, "IMG_1.jpeg"), []byte("jpeg"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := c.download(ctx, fm[0]); err != nil || string(data) != "jpeg" {
		t.Errorf("download = %q, %v", data, err)
	}
	if _, err := f.db.Exec(`UPDATE attachment SET filename = '/etc/passwd'`); err != nil {
		t.Fatal(err)
	}
	if _, err := c.download(ctx, fm[0]); err == nil {
		t.Error("read a file outside the attachments folder")
	}
	unnamed, _ := c.msgs.GetConversation(ctx, "imessage:chat222")
	if unnamed.Name != "Jane Corp, +12025550165" {
		t.Errorf("unnamed group name = %q", unnamed.Name)
	}
	ps, _ := c.msgs.Participants(ctx, fam.ID)
	if len(ps) != 2 {
		t.Errorf("participants = %+v", ps)
	}

	// Live: a new message, then an edit and an unsend, are picked up.
	id, guid := f.insert(row{chat: 1, handle: 1, text: "live one"})
	mid := "imessage:+12025550161/" + guid
	waitFor(t, "live message", func() bool { _, err := c.msgs.GetMessage(ctx, mid); return err == nil })
	var receipts int
	if err := c.msgs.Reader().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM inbox_arrivals WHERE owner=?", ID).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("incoming receipts = %d, want 1: %v", receipts, err)
	}
	// Only changed unread counts are written, and this one changed.
	waitFor(t, "unread count", func() bool { cv, _ := c.msgs.GetConversation(ctx, conv.ID); return cv.UnreadCount == 3 })
	if _, err := f.db.Exec(`UPDATE message SET text = 'live one (fixed)', date_edited = ? WHERE ROWID = ?`, appleNS(time.Now()), id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "edit", func() bool { m, _ := c.msgs.GetMessage(ctx, mid); return m.Edited && m.Text == "live one (fixed)" })
	if _, err := f.db.Exec(`UPDATE message SET text = NULL, date_retracted = ? WHERE ROWID = ?`, appleNS(time.Now())+1, id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "unsend", func() bool { m, _ := c.msgs.GetMessage(ctx, mid); return m.Deleted && m.Text == "" })

	// Tapbacks read before Middlebird kept them are indexed once.
	var filler string
	for range overlap { // past the rows re-read on every pass
		_, filler = f.insert(row{chat: 4, handle: 3, text: "filler"})
	}
	waitFor(t, "fillers", func() bool { _, err := c.msgs.GetMessage(ctx, "imessage:chat222/"+filler); return err == nil })
	tere := "imessage:+12025550161/" + g1
	if err := c.msgs.React(ctx, tere, messaging.Reaction{SenderID: personID("+12025550161")}); err != nil {
		t.Fatal(err)
	}
	if err := c.msgs.SetMeta(ctx, metaTapbacks, ""); err != nil {
		t.Fatal(err)
	}
	_, wake := f.insert(row{chat: 1, handle: 1, text: "wakes the sync"})
	waitFor(t, "old tapbacks", func() bool {
		m, _ := c.msgs.GetMessage(ctx, tere)
		_, err := c.msgs.GetMessage(ctx, "imessage:+12025550161/"+wake)
		return len(m.Reactions) == 1 && err == nil
	})

	// Restart: the watermark persists, nothing is lost or duplicated.
	before, _ := c.msgs.Stats(ctx, ID)
	dir := c.dir
	_ = c.Stop(ctx)
	f.insert(row{chat: 4, handle: 2, text: "while down"})
	c2 := New()
	c2.home = f.home
	if err := c2.Start(ctx, connector.Env{DataDir: dir, Logger: quiet()}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Stop(ctx) }()
	waitFor(t, "catch-up after restart", func() bool { s, _ := c2.msgs.Stats(ctx, ID); return s.Messages == before.Messages+1 })
}

func TestNoAccess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not stop root")
	}
	ctx := context.Background()
	f := newFixture(t)
	p := filepath.Join(f.home, "Library", "Messages", "chat.db")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(p, 0o600) }()
	c := f.start(ctx)
	waitFor(t, "no_access", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.status.conn(c.db != nil).State == sources.AccountAuthError
	})
	if h := c.Health(ctx); h.Status != connector.StatusDown || !strings.Contains(h.Detail, "Full Disk Access") {
		t.Errorf("health = %+v", h)
	}
	if st, err := ReadStatus(ctx, t.TempDir(), f.home); err != nil || st.State != "auth_error" || !strings.Contains(st.Detail, "Full Disk Access") {
		t.Errorf("ReadStatus = %+v, %v", st, err)
	}
}

// fakeMessages simulates Messages.app: each send inserts an outgoing row
// into chat.db, unless told otherwise.
type fakeMessages struct {
	f        *fixture
	calls    [][]string
	failChat bool // chat-id addressing fails with -1728
	drop     bool // report success, record nothing
	errCode  int
}

func (m *fakeMessages) run(_ context.Context, script string, args ...string) error {
	if script != sendScript {
		return errors.New("unexpected script")
	}
	m.calls = append(m.calls, args)
	mode, target, kind, payload := args[0], args[1], args[3], args[4]
	if mode == "chat" && m.failChat {
		return scriptError("execution error: Messages got an error: Can’t get chat id \""+target+"\". (-1728)", errors.New("exit 1"))
	}
	if m.drop {
		return nil
	}
	var chat int64
	if err := m.f.db.QueryRow(`SELECT ROWID FROM chat WHERE guid = ? OR (chat_identifier = ? AND style = 45) ORDER BY ROWID LIMIT 1`, target, target).Scan(&chat); err != nil {
		return err
	}
	r := row{chat: chat, fromMe: true, sent: m.errCode == 0, errCode: m.errCode, read: true}
	if kind == "file" {
		r.text, r.attachMIME, r.aName = "￼", "image/png", filepath.Base(payload)
	} else {
		r.body = body(payload)
	}
	m.f.insert(r)
	return nil
}

func TestSend(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.insert(row{chat: 1, handle: 1, text: "Tere!"})
	c := f.start(ctx)
	waitFor(t, "initial sync", func() bool { return c.Health(ctx).Status == connector.StatusOK })
	fake := &fakeMessages{f: f}
	c.runScript = fake.run

	conv, _ := c.msgs.GetConversation(ctx, "imessage:+12025550161")
	m, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "Hello from Middlebird"})
	if err != nil {
		t.Fatal(err)
	}
	if !m.FromMe || m.Text != "Hello from Middlebird" || !strings.HasPrefix(m.ID, "imessage:+12025550161/GUID-") {
		t.Errorf("sent = %+v", m)
	}
	// The most recently used chat with that person is addressed by GUID.
	if got := fake.calls[0]; got[0] != "chat" || got[1] != "any;-;+12025550161" {
		t.Errorf("osascript args = %q", got)
	}

	// -1728 on a one-to-one chat falls back to addressing the participant.
	fake.failChat = true
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "self-chat fallback"}); err != nil {
		t.Fatal(err)
	}
	if got := fake.calls[len(fake.calls)-1]; got[0] != "participant" || got[1] != "+12025550161" || got[2] != "iMessage" {
		t.Errorf("fallback args = %q", got)
	}
	fake.failChat = false

	// A send Messages.app silently drops is reported, not claimed.
	fake.drop = true
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "lost"}); err == nil || !strings.Contains(err.Error(), "most likely not sent") {
		t.Errorf("dropped send: err = %v", err)
	}
	fake.drop = false

	// An error recorded on the row fails the send.
	fake.errCode = 22
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "fails"}); err == nil || !strings.Contains(err.Error(), "error 22") {
		t.Errorf("failed send: err = %v", err)
	}
	fake.errCode = 0

	// Files are staged where Messages.app can read them; captions follow.
	src := filepath.Join(t.TempDir(), "pic.png")
	if err := os.WriteFile(src, []byte("\x89PNG\r\n\x1a\n...."), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err = c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Attachment: &messaging.Attachment{Path: src, FileName: "pic.png", MIMEType: "image/png", Kind: messaging.KindImage, Size: 12, Caption: "look"}})
	if err != nil {
		t.Fatal(err)
	}
	if m.Kind != messaging.KindImage {
		t.Errorf("file message = %+v", m)
	}
	n := len(fake.calls)
	if file, caption := fake.calls[n-2], fake.calls[n-1]; file[3] != "file" || !strings.HasPrefix(file[4], filepath.Join(f.home, "Library", "Messages", "Attachments", "middlebird")) || caption[4] != "look" {
		t.Errorf("attachment calls = %q, %q", file, caption)
	}

	// Threaded replies are refused before anything is sent.
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: conv, Text: "x", ReplyTo: &messaging.Message{ID: "imessage:+12025550161/G"}}); err == nil {
		t.Error("reply was not refused")
	}
}

func TestContactsMatching(t *testing.T) {
	t.Setenv(messaging.EnvPhoneRegion, "US")
	c := &contacts{byAddress: map[string]string{}}
	c.add("+1 202 555 0161", "Mari")
	c.add("+1 202 555 0123", "Robert")
	c.add("Ann@Example.com", "Ann")
	for handle, want := range map[string]string{
		"+12025550161":    "Mari",
		"2025550161":      "Mari", // an SMS from a local number
		"+12025550123":    "Robert",
		"+12125550123":    "", // the same last digits elsewhere are someone else
		"ann@example.com": "Ann",
		"DEMO_BANK":       "",
	} {
		if got := c.Name(handle); got != want {
			t.Errorf("Name(%q) = %q, want %q", handle, got, want)
		}
	}
}

func TestChatsForMostRecentFirst(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	db, err := openChatDB(ctx, filepath.Join(f.home, "Library", "Messages", "chat.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	guids := func() []string {
		ts, err := db.chatsFor(ctx, "+12025550161")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, ct := range ts {
			out = append(out, ct.GUID)
		}
		return out
	}
	f.insert(row{chat: 3, handle: 1, text: "by SMS"})
	if got := guids(); !slices.Equal(got, []string{"SMS;-;+12025550161", "any;-;+12025550161"}) {
		t.Errorf("after an SMS: %v", got)
	}
	f.insert(row{chat: 1, handle: 1, text: "by iMessage"})
	if got := guids(); !slices.Equal(got, []string{"any;-;+12025550161", "SMS;-;+12025550161"}) {
		t.Errorf("after an iMessage: %v", got)
	}
}
