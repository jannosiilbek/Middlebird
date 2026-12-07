package telegram

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const (
	me       int64 = 1000
	alice    int64 = 2001
	bob      int64 = 2002
	family   int64 = 3001 // basic group
	news     int64 = 4001 // broadcast channel
	devGroup int64 = 4002 // supergroup
)

var t0 = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)

func date(min int) int { return int(t0.Add(time.Duration(min) * time.Minute).Unix()) }

func newTestConnector(t *testing.T) *Connector {
	t.Helper()
	c := New()
	c.log = slog.New(slog.DiscardHandler)
	c.secrets = secrets.NewMemory()
	if err := c.open(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.release)
	c.self.Store(me)
	return c
}

func users() map[int64]*tg.User {
	return map[int64]*tg.User{
		me:    {ID: me, Self: true, FirstName: "Casey"},
		alice: {ID: alice, FirstName: "Alice", LastName: "Demo", Contact: true, AccessHash: 111},
		bob:   {ID: bob, Username: "bobby", AccessHash: 222},
	}
}

func channels() map[int64]*tg.Channel {
	return map[int64]*tg.Channel{
		news:     {ID: news, Title: "Uudised", Broadcast: true, AccessHash: 333},
		devGroup: {ID: devGroup, Title: "Dev", Megagroup: true, AccessHash: 444},
	}
}

func text(id int, peer tg.PeerClass, from tg.PeerClass, min int, s string) *tg.Message {
	m := &tg.Message{ID: id, PeerID: peer, Date: date(min), Message: s}
	if from != nil {
		m.SetFromID(from)
	}
	return m
}

func TestStateStorage(t *testing.T) {
	ctx := context.Background()
	db, err := sqlindex.OpenMemory(ctx, stateSchema)
	if err != nil {
		t.Fatal(err)
	}
	s := &state{sqlindex.StateDB{DB: db}}
	defer func() { _ = s.Close() }()
	if _, found, _ := s.GetState(ctx, me); found {
		t.Fatal("state found in empty store")
	}
	if err := s.SetPts(ctx, me, 5); err == nil {
		t.Error("SetPts before SetState should fail")
	}
	if err := s.SetState(ctx, me, updates.State{Pts: 1, Qts: 2, Date: 3, Seq: 4}); err != nil {
		t.Fatal(err)
	}
	_ = s.SetPts(ctx, me, 10)
	_ = s.SetDateSeq(ctx, me, 30, 40)
	st, found, err := s.GetState(ctx, me)
	if err != nil || !found || st != (updates.State{Pts: 10, Qts: 2, Date: 30, Seq: 40}) {
		t.Errorf("state = %+v, %v, %v", st, found, err)
	}
	_ = s.SetChannelPts(ctx, me, news, 7)
	_ = s.SetChannelPts(ctx, me, news, 8)
	_ = s.SetChannelPts(ctx, me, devGroup, 9)
	got := map[int64]int{}
	_ = s.ForEachChannels(ctx, me, func(_ context.Context, id int64, pts int) error { got[id] = pts; return nil })
	if len(got) != 2 || got[news] != 8 {
		t.Errorf("channel pts = %v", got)
	}
	_ = s.SetChannelAccessHash(ctx, me, news, 333)
	if h, ok, _ := s.GetChannelAccessHash(ctx, me, news); !ok || h != 333 {
		t.Errorf("channel hash = %d, %v", h, ok)
	}
	if _, ok, _ := s.GetUserAccessHash(ctx, me, alice); ok {
		t.Error("unknown user hash found")
	}
}

func TestSessionStorage(t *testing.T) {
	ctx := context.Background()
	s := newSessionStorage(secrets.NewMemory(), t.TempDir())
	if _, err := s.LoadSession(ctx); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("empty LoadSession = %v, want session.ErrNotFound", err)
	}
	if s.Has() {
		t.Error("has on empty store")
	}
	if err := s.StoreSession(ctx, []byte(`{"auth":"key"}`)); err != nil {
		t.Fatal(err)
	}
	b, err := s.LoadSession(ctx)
	if err != nil || string(b) != `{"auth":"key"}` || !s.Has() {
		t.Fatalf("LoadSession = %q, %v", b, err)
	}
	if err := s.Delete(); err != nil || s.Has() {
		t.Errorf("delete: %v, has=%v", err, s.Has())
	}
}

func TestSetupAndCredentials(t *testing.T) {
	store := secrets.NewMemory()
	var out bytes.Buffer
	if err := Setup(store, &prompt.Prompter{In: strings.NewReader("12345\n0123456789ABCDEF0123456789abcdef\n"), Out: &out}); err != nil {
		t.Fatal(err)
	}
	id, hash, err := loadCredentials(store)
	if err != nil || id != 12345 || hash != "0123456789abcdef0123456789abcdef" {
		t.Errorf("credentials = %d, %q, %v", id, hash, err)
	}
	for _, in := range []string{"abc\nx\n", "1\nnot-a-hash\n"} {
		if err := Setup(secrets.NewMemory(), &prompt.Prompter{In: strings.NewReader(in), Out: &out}); err == nil {
			t.Errorf("Setup accepted %q", in)
		}
	}
	if _, _, err := loadCredentials(secrets.NewMemory()); err == nil {
		t.Error("loadCredentials on empty store succeeded")
	}
}

func TestToMessage(t *testing.T) {
	c := New()
	c.self.Store(me)
	user := &tg.PeerUser{UserID: alice}
	ch := &tg.PeerChannel{ChannelID: devGroup}

	m, ok := c.toMessage(text(10, user, nil, 1, "Tere"))
	if !ok || m.ID != "telegram:user2001/10" || m.SenderID != "telegram:user2001" || m.Kind != messaging.KindText || !m.Timestamp.Equal(t0.Add(time.Minute)) {
		t.Errorf("text = %+v", m)
	}
	out := text(11, user, nil, 2, "Jah")
	out.Out = true
	out.SetReplyTo(&tg.MessageReplyHeader{ReplyToMsgID: 10})
	out.SetEditDate(date(3))
	if m, _ := c.toMessage(out); !m.FromMe || m.SenderID != "telegram:user1000" || m.ReplyToID != "telegram:user2001/10" || !m.Edited {
		t.Errorf("outgoing reply = %+v", m)
	}
	grp := text(5, ch, &tg.PeerUser{UserID: bob}, 4, "")
	grp.SetMedia(&tg.MessageMediaDocument{Document: &tg.Document{MimeType: "audio/ogg", Size: 999, Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: true, Duration: 12}}}})
	if m, ok := c.toMessage(grp); !ok || m.Kind != messaging.KindVoice || m.Media.DurationSeconds != 12 || m.SenderID != "telegram:user2002" || m.ConversationID != "telegram:channel4002" {
		t.Errorf("voice = %+v", m)
	}
	doc := text(6, ch, nil, 5, "spec")
	doc.SetMedia(&tg.MessageMediaDocument{Document: &tg.Document{MimeType: "application/pdf", Size: 5, Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "spec.pdf"}}}})
	if m, _ := c.toMessage(doc); m.Kind != messaging.KindDocument || m.Media.FileName != "spec.pdf" || m.Text != "spec" {
		t.Errorf("document = %+v", m)
	}
	poll := text(7, ch, nil, 6, "")
	poll.SetMedia(&tg.MessageMediaPoll{Poll: tg.Poll{Question: tg.TextWithEntities{Text: "Lõuna?"}, Answers: []tg.PollAnswerClass{&tg.PollAnswer{Text: tg.TextWithEntities{Text: "Jah"}}, &tg.PollAnswer{Text: tg.TextWithEntities{Text: "Ei"}}}}})
	if m, _ := c.toMessage(poll); m.Kind != messaging.KindPoll || m.Text != "Lõuna? (Jah / Ei)" {
		t.Errorf("poll = %+v", m)
	}
	photo := text(8, user, nil, 7, "")
	photo.SetMedia(&tg.MessageMediaPhoto{})
	if m, ok := c.toMessage(photo); !ok || m.Kind != messaging.KindImage {
		t.Errorf("photo = %+v", m)
	}
	if _, ok := c.toMessage(&tg.MessageService{ID: 9, PeerID: user}); ok {
		t.Error("service message converted")
	}
	if _, ok := c.toMessage(text(12, user, nil, 8, "")); ok {
		t.Error("empty message converted")
	}
}

func TestEntitiesAndUpdates(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	d := tg.NewUpdateDispatcher()
	c.registerHandlers(d)
	us, chs := users(), channels()
	chats := map[int64]*tg.Chat{family: {ID: family, Title: "Pere"}}
	ucl := func() []tg.UserClass {
		var out []tg.UserClass
		for _, u := range us {
			out = append(out, u)
		}
		return out
	}
	ccl := func() []tg.ChatClass {
		out := []tg.ChatClass{chats[family]}
		for _, ch := range chs {
			out = append(out, ch)
		}
		return out
	}
	handle := func(us ...tg.UpdateClass) {
		t.Helper()
		if err := d.Handle(ctx, &tg.Updates{Updates: us, Users: ucl(), Chats: ccl(), Date: date(0)}); err != nil {
			t.Fatal(err)
		}
	}

	handle(
		&tg.UpdateNewMessage{Message: text(1, &tg.PeerUser{UserID: alice}, nil, 1, "Tere Casey")},
		&tg.UpdateNewMessage{Message: text(2, &tg.PeerChat{ChatID: family}, &tg.PeerUser{UserID: bob}, 2, "Õhtusöök kell 7")},
		&tg.UpdateNewChannelMessage{Message: text(1, &tg.PeerChannel{ChannelID: news}, nil, 3, "Uudis")},
		&tg.UpdateNewChannelMessage{Message: text(1, &tg.PeerChannel{ChannelID: devGroup}, &tg.PeerUser{UserID: alice}, 4, "deploy")},
	)
	var receipts int
	if err := c.msgs.Reader().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM inbox_arrivals WHERE owner=?", userID(c.selfID())).Scan(&receipts); err != nil || receipts != 4 {
		t.Fatalf("incoming receipts = %d, want 4: %v", receipts, err)
	}
	if _, mine := c.dialogs.Load(channelID(devGroup)); !mine {
		t.Error("a live message does not mark its chat as the user's")
	}

	for id, want := range map[string]struct {
		name string
		typ  messaging.ConversationType
	}{
		userID(alice):       {"Alice Demo", messaging.Direct},
		chatID(family):      {"Pere", messaging.Group},
		channelID(news):     {"Uudised", messaging.Channel},
		channelID(devGroup): {"Dev", messaging.Group},
	} {
		conv, err := c.msgs.GetConversation(ctx, id)
		if err != nil || conv.Name != want.name || conv.Type != want.typ || conv.UnreadCount != 1 {
			t.Errorf("%s = %+v, %v; want %+v", id, conv, err, want)
		}
	}
	if h, ok, _ := c.st.GetUserAccessHash(ctx, me, alice); !ok || h != 111 {
		t.Errorf("alice access hash = %d, %v", h, ok)
	}
	ms, _, _ := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: chatID(family)})
	if len(ms) != 1 || ms[0].SenderName != "@bobby" {
		t.Errorf("group sender = %+v", ms)
	}

	// Edit, delete (private: by ID only; channel: with channel ID), read.
	edited := text(1, &tg.PeerUser{UserID: alice}, nil, 1, "Tere, Casey!")
	edited.SetEditDate(date(5))
	handle(
		&tg.UpdateEditMessage{Message: edited},
		&tg.UpdateDeleteMessages{Messages: []int{2}},
		&tg.UpdateDeleteChannelMessages{ChannelID: news, Messages: []int{1}},
		&tg.UpdateReadHistoryInbox{Peer: &tg.PeerUser{UserID: alice}, StillUnreadCount: 0},
	)
	ms, _, _ = c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: userID(alice)})
	if len(ms) != 1 || ms[0].Text != "Tere, Casey!" || !ms[0].Edited {
		t.Errorf("edited = %+v", ms)
	}
	for _, conv := range []string{chatID(family), channelID(news)} {
		ms, _, _ := c.msgs.ListMessages(ctx, messaging.MessageQuery{ConversationID: conv})
		if len(ms) != 1 || !ms[0].Deleted {
			t.Errorf("%s not deleted: %+v", conv, ms)
		}
	}
	if conv, _ := c.msgs.GetConversation(ctx, userID(alice)); conv.UnreadCount != 0 {
		t.Errorf("unread after read = %d", conv.UnreadCount)
	}

	// Reactions: on their own in a private chat (counts, the user's marked),
	// and with a message in a group (by name); neither is unread.
	mine := tg.ReactionCount{Reaction: &tg.ReactionEmoji{Emoticon: "👍"}, Count: 1}
	mine.SetChosenOrder(0)
	withReactions := text(2, &tg.PeerChannel{ChannelID: devGroup}, &tg.PeerUser{UserID: alice}, 6, "deployed")
	withReactions.SetReactions(tg.MessageReactions{RecentReactions: []tg.MessagePeerReaction{{PeerID: &tg.PeerUser{UserID: bob}, Reaction: &tg.ReactionEmoji{Emoticon: "🎉"}}}})
	handle(
		&tg.UpdateMessageReactions{Peer: &tg.PeerUser{UserID: alice}, MsgID: 1, Reactions: tg.MessageReactions{Results: []tg.ReactionCount{
			{Reaction: &tg.ReactionEmoji{Emoticon: "❤️"}, Count: 1}, mine}}},
		&tg.UpdateNewChannelMessage{Message: withReactions},
	)
	m, _ := c.msgs.GetMessage(ctx, messaging.MessageID(userID(alice), "1"))
	byWho := map[string]messaging.Reaction{}
	for _, r := range m.Reactions {
		byWho[r.SenderID] = r
	}
	if len(byWho) != 2 || byWho[userID(alice)].Emoji != "❤️" || !byWho[userID(me)].FromMe || byWho[userID(me)].Emoji != "👍" || byWho[userID(me)].SenderName != "" {
		t.Errorf("private reactions = %+v", m.Reactions)
	}
	if conv, _ := c.msgs.GetConversation(ctx, userID(alice)); conv.UnreadCount != 0 {
		t.Errorf("a reaction counted as unread: %d", conv.UnreadCount)
	}
	m, _ = c.msgs.GetMessage(ctx, messaging.MessageID(channelID(devGroup), "2"))
	if got := m.Reactions; len(got) != 1 || got[0].SenderID != userID(bob) || got[0].Emoji != "🎉" {
		t.Errorf("group reactions = %+v", got)
	}
}

// fakeTelegram answers messages.getHistory from a canned history.
type fakeTelegram struct {
	mu      sync.Mutex
	history map[int64][]tg.MessageClass // channel ID -> messages, newest first
	calls   int
}

func (f *fakeTelegram) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	req, ok := input.(*tg.MessagesGetHistoryRequest)
	if !ok {
		return errors.New("unexpected request")
	}
	f.calls++
	peer := req.Peer.(*tg.InputPeerChannel)
	var page []tg.MessageClass
	for _, m := range f.history[peer.ChannelID] {
		if req.OffsetID == 0 || m.GetID() < req.OffsetID {
			page = append(page, m)
			if len(page) == req.Limit {
				break
			}
		}
	}
	box := output.(*tg.MessagesMessagesBox)
	box.Messages = &tg.MessagesChannelMessages{Messages: page, Count: len(f.history[peer.ChannelID])}
	return nil
}

func TestNetworkWithLazyBackfill(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error { return c.storeEntities(ctx, b, users(), nil, channels()) }); err != nil {
		t.Fatal(err)
	}
	// 250 messages in the Dev supergroup; the newest 100 are "already synced".
	fake := &fakeTelegram{history: map[int64][]tg.MessageClass{}}
	for id := 250; id >= 1; id-- {
		word := "tavaline"
		if id%50 == 0 {
			word = "verstapost"
		}
		fake.history[devGroup] = append(fake.history[devGroup], text(id, &tg.PeerChannel{ChannelID: devGroup}, &tg.PeerUser{UserID: alice}, id, word))
	}
	api := tg.NewClient(fake)
	if _, err := c.fetchOlder(ctx, api, channelID(devGroup)); err != nil {
		t.Fatal(err)
	}
	c.api.Store(api)
	c.SetStatus(func(s *runState) { s.configured, s.loggedIn, s.connected = true, true, true })

	n, ok := messaging.Networks.Lookup(ID)
	if !ok {
		t.Fatal("not registered for the inbox tools")
	}

	if cv, err := c.msgs.GetConversation(ctx, channelID(news)); err != nil || cv.Type != messaging.Channel || cv.Name != "Uudised" {
		t.Errorf("channel = %+v %v", cv, err)
	}

	// A channel known only from entities (a forward's origin) is not fetched.
	before := fake.calls
	if n, err := c.backfill(ctx, channelID(news)); n != 0 || err != nil || fake.calls != before {
		t.Errorf("backfill of a channel the user is not in: n = %d, err = %v, calls = %d, want no calls", n, err, fake.calls-before)
	}

	// Reading pages through the local 100 and asks for the rest, which the
	// history runner fetches from "Telegram"; then the whole chat reads.
	c.dialogs.Store(channelID(devGroup), true)
	for {
		n, err := c.backfill(ctx, channelID(devGroup))
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	seen, cursor, pages := 0, "", 0
	for {
		gm, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: channelID(devGroup), Limit: 80, Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		seen += len(gm.Messages)
		pages++
		if gm.NextCursor == "" {
			break
		}
		cursor = gm.NextCursor
	}
	if seen != 250 {
		t.Errorf("paged %d messages in %d pages, want 250", seen, pages)
	}
	if b, _ := c.st.backfill(ctx, channelID(devGroup)); !b.Complete || b.OldestID != 1 {
		t.Errorf("backfill state = %+v", b)
	}
	before = fake.calls
	if _, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: channelID(devGroup), Limit: 200, Cursor: cursor}); err != nil || fake.calls != before {
		t.Errorf("complete history fetched again (%v)", err)
	}

	if hits, _, err := c.msgs.Search(ctx, messaging.SearchQuery{Conversations: messaging.ConversationFilter{Networks: []string{ID}}, Query: "verstapost"}); err != nil || len(hits) != 5 {
		t.Errorf("search hits = %d, want 5 (%v)", len(hits), err)
	}

	as, err := n.Accounts(ctx)
	if err != nil || len(as) != 1 || as[0].State != "ok" || as[0].Index.Messages != 250 || as[0].Handle != userID(me) || !strings.Contains(as[0].Sync, "1 complete") {
		t.Errorf("accounts = %+v %v", as, err)
	}

	// Without a connection, reading still works and fetching history
	// explains itself.
	c.api.Store(nil)
	if _, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: channelID(news)}); err != nil {
		t.Errorf("offline read = %v", err)
	}
	if _, err := c.backfill(ctx, channelID(news)); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("offline backfill error = %v", err)
	}
}

func TestHealthAndStatus(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if h := c.Health(ctx); h.Status != connector.StatusDown || !strings.Contains(h.Detail, "setup") {
		t.Errorf("unconfigured = %+v", h)
	}
	c.SetStatus(func(s *runState) { s.configured = true })
	if st, _ := c.Snapshot(); st.Conn().State != sources.AccountAuthError {
		t.Errorf("state = %s", st.Conn().State)
	}
	c.SetStatus(func(s *runState) { s.loggedIn = true })
	if h := c.Health(ctx); h.Status != connector.StatusDegraded {
		t.Errorf("logged in, not connected = %+v", h)
	}
	if _, _, err := parseConvID("telegram:bogus1"); err == nil {
		t.Error("bad conversation ID parsed")
	}
	if k, id, err := parseConvID("telegram:channel42"); err != nil || k != "channel" || id != 42 {
		t.Errorf("parse = %s %d %v", k, id, err)
	}
}

func TestStartWithoutSetupReleasesLock(t *testing.T) {
	dir := t.TempDir()
	c := New()
	if err := c.Start(context.Background(), connector.Env{DataDir: dir, Secrets: secrets.NewMemory(), Logger: slog.New(slog.DiscardHandler)}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(context.Background()) }()
	// `middlebird telegram login` must be able to take the lock while serve runs.
	c2 := New()
	c2.secrets = secrets.NewMemory()
	if err := c2.open(context.Background(), dir); err != nil {
		t.Fatalf("lock still held by an unconfigured connector: %v", err)
	}
	c2.release()
}

// fakeSendTelegram answers uploads and sends like Telegram does.
type fakeSendTelegram struct {
	mu    sync.Mutex
	sends []bin.Encoder
	parts int
	fail  error
}

func (f *fakeSendTelegram) Invoke(_ context.Context, input bin.Encoder, output bin.Decoder) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	out := func(rid int64, peer tg.PeerClass) {
		box := output.(*tg.UpdatesBox)
		box.Updates = &tg.Updates{Date: date(30), Updates: []tg.UpdateClass{
			&tg.UpdateMessageID{ID: 76 + len(f.sends), RandomID: rid},
			&tg.UpdateNewMessage{Message: &tg.Message{ID: 76 + len(f.sends), Out: true, PeerID: peer, Date: date(30)}},
		}}
	}
	switch r := input.(type) {
	case *tg.UploadSaveFilePartRequest:
		f.parts++
		output.(*tg.BoolBox).Bool = &tg.BoolTrue{}
	case *tg.MessagesSendMessageRequest:
		f.sends = append(f.sends, r)
		out(r.RandomID, &tg.PeerUser{UserID: me})
	case *tg.MessagesSendMediaRequest:
		f.sends = append(f.sends, r)
		out(r.RandomID, &tg.PeerUser{UserID: me})
	default:
		return errors.New("unexpected request")
	}
	return nil
}

func TestSendMessage(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	fake := &fakeSendTelegram{}
	c.api.Store(tg.NewClient(fake))
	self := messaging.Conversation{ID: userID(me), Type: messaging.Direct}

	m, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: self, Text: "Middlebird send test", IdempotencyKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	req := fake.sends[0].(*tg.MessagesSendMessageRequest)
	if _, ok := req.Peer.(*tg.InputPeerSelf); !ok || req.Message != "Middlebird send test" {
		t.Errorf("request = %+v", req)
	}
	if want, _ := randomIDFor("k"); req.RandomID != want {
		t.Error("idempotency key not mapped to random_id")
	}
	if m.ID != userID(me)+"/77" || !m.FromMe || m.SenderID != userID(me) || !m.Timestamp.Equal(t0.Add(30*time.Minute)) {
		t.Errorf("sent message = %+v", m)
	}

	// Reply with a document attachment (uploaded in parts).
	path := t.TempDir() + "/notes.pdf"
	if err := os.WriteFile(path, bytes.Repeat([]byte("%PDF"), 1000), 0o600); err != nil {
		t.Fatal(err)
	}
	reply := messaging.Message{ID: userID(me) + "/77"}
	m, err = c.sendMessage(ctx, messaging.SendRequest{Conversation: self, ReplyTo: &reply,
		Attachment: &messaging.Attachment{Path: path, FileName: "notes.pdf", MIMEType: "application/pdf", Kind: messaging.KindDocument, Size: 4000, Caption: "märkmed"}})
	if err != nil {
		t.Fatal(err)
	}
	media := fake.sends[1].(*tg.MessagesSendMediaRequest)
	doc, ok := media.Media.(*tg.InputMediaUploadedDocument)
	if !ok || doc.MimeType != "application/pdf" || media.Message != "märkmed" || fake.parts == 0 {
		t.Errorf("media request = %+v (parts %d)", media, fake.parts)
	}
	if r, ok := media.ReplyTo.(*tg.InputReplyToMessage); !ok || r.ReplyToMsgID != 77 {
		t.Errorf("reply_to = %+v", media.ReplyTo)
	}
	if m.Kind != messaging.KindDocument || m.Media.FileName != "notes.pdf" || m.ReplyToID != reply.ID {
		t.Errorf("sent media = %+v", m)
	}

	// Errors an agent can act on.
	fake.fail = &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 30}
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: self, Text: "x"}); err == nil || !strings.Contains(err.Error(), "wait 30s") {
		t.Errorf("flood wait error = %v", err)
	}
	fake.fail = tgerr.New(403, "CHAT_WRITE_FORBIDDEN")
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: self, Text: "x"}); err == nil || !strings.Contains(err.Error(), "not allowed to post") {
		t.Errorf("forbidden error = %v", err)
	}
	c.api.Store(nil)
	if _, err := c.sendMessage(ctx, messaging.SendRequest{Conversation: self, Text: "x"}); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("offline error = %v", err)
	}
}

func TestAwaitLoginAfterSetupAndLogin(t *testing.T) {
	old := newLoginPoll
	newLoginPoll = 20 * time.Millisecond
	defer func() { newLoginPoll = old }()

	c := newTestConnector(t)
	ctx := context.Background()
	done := make(chan bool, 1)
	go func() { done <- c.awaitLogin(ctx, nil) }()

	// While waiting, the lock is free for `middlebird telegram login`.
	time.Sleep(50 * time.Millisecond)
	login := New()
	login.secrets = c.secrets
	if err := login.open(ctx, c.dir); err != nil {
		t.Fatalf("login could not take the lock: %v", err)
	}
	if err := login.sess.StoreSession(ctx, []byte(`{"auth":"key"}`)); err != nil {
		t.Fatal(err)
	}
	login.release()
	select {
	case <-done:
		t.Fatal("a session without API credentials counted as a login")
	case <-time.After(100 * time.Millisecond):
	}
	_ = c.secrets.Set(secretAPIID, "12345")
	_ = c.secrets.Set(secretAPIHash, strings.Repeat("a", 32))
	select {
	case ok := <-done:
		if !ok || c.lock == nil {
			t.Errorf("did not pick up the login (ok=%v)", ok)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("new login not detected")
	}
	if st, _ := c.Snapshot(); st.Conn().State != sources.AccountStarting {
		t.Errorf("status after login = %+v", st)
	}

	// A session Telegram rejected does not count until it is replaced.
	dead, _ := c.sess.Get()
	go func() { done <- c.awaitLogin(ctx, dead) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("the rejected session counted as a new login")
	default:
	}
	_ = c.sess.Set([]byte(`{"auth":"new"}`))
	select {
	case ok := <-done:
		if !ok {
			t.Error("replaced session not picked up")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("replaced session not detected")
	}
}

func TestRandomIDFromKey(t *testing.T) {
	// A retried send must derive the same random_id, or Telegram sends it twice.
	if got, err := randomIDFor("k1"); err != nil || got != -7359555962273519498 {
		t.Errorf("randomIDFor = %d, %v", got, err)
	}
}
