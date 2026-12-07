package whatsapp

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

var (
	me    = types.NewJID("12025550156", types.DefaultUserServer)
	alice = types.NewJID("12025550157", types.DefaultUserServer)
	bob   = types.NewJID("12025550158", types.DefaultUserServer)
	carol = types.NewJID("12025550159", types.DefaultUserServer)
	team  = types.NewJID("120363000000000001", types.GroupServer)
	t0    = time.Date(2026, 10, 20, 8, 0, 0, 0, time.UTC)
)

func cid(j types.JID) string { return ID + ":" + j.String() }

// newTestConnector returns a connector with real (temporary) stores and a
// whatsmeow client that is linked on paper but never connects.
func newTestConnector(t *testing.T) *Connector {
	t.Helper()
	c := New()
	c.log = slog.New(slog.DiscardHandler)
	if err := c.open(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.release)
	dev := c.sessions.NewDevice()
	dev.ID = &types.JID{User: me.User, Server: me.Server, Device: 7}
	dev.PushName = "Casey"
	c.newClient(dev)
	return c
}

func message(chat, sender types.JID, id string, minute int, m *waE2E.Message) *events.Message {
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsFromMe: sender == me, IsGroup: chat.Server == types.GroupServer},
			ID:            id, PushName: map[types.JID]string{alice: "Alice", bob: "Bob"}[sender],
			Timestamp: t0.Add(time.Duration(minute) * time.Minute),
		},
		Message: m,
	}
}

func textMsg(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func messages(t *testing.T, c *Connector, conv string) []messaging.Message {
	t.Helper()
	ms, _, err := c.msgs.ListMessages(context.Background(), messaging.MessageQuery{ConversationID: conv, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func TestLockPreventsSecondProcess(t *testing.T) {
	dir := t.TempDir()
	a := New()
	if err := a.open(context.Background(), dir); err != nil {
		t.Fatal(err)
	}
	defer a.release()
	b := New()
	if err := b.open(context.Background(), dir); !errors.Is(err, ErrLocked) {
		t.Fatalf("second open err = %v, want ErrLocked", err)
	}
}

func TestIngestLiveMessages(t *testing.T) {
	c := newTestConnector(t)
	h := c.handleEvent

	h(message(alice, alice, "A1", 1, textMsg("Tere! Kas homme sobib?")))
	h(message(alice, me, "A2", 2, &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("Jah, sobib"), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("A1")},
	}}))
	h(message(alice, alice, "A3", 3, &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("vaade"), Mimetype: proto.String("image/jpeg"), FileLength: proto.Uint64(12345),
	}}))
	h(message(alice, alice, "A4", 4, &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		PTT: proto.Bool(true), Seconds: proto.Uint32(7), Mimetype: proto.String("audio/ogg"),
	}}))
	// Not stored: reactions, status updates, empty protocol noise.
	h(message(alice, alice, "R1", 5, &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}))
	h(message(types.StatusBroadcastJID, alice, "S1", 5, textMsg("my status")))
	// Group message.
	h(message(team, bob, "G1", 6, textMsg("Standup in 5")))

	ms := messages(t, c, cid(alice))
	if len(ms) != 4 {
		t.Fatalf("alice has %d messages, want 4", len(ms))
	}
	byID := map[string]messaging.Message{}
	for _, m := range ms {
		byID[strings.TrimPrefix(m.ID, cid(alice)+"/")] = m
	}
	if m := byID["A2"]; !m.FromMe || m.SenderID != cid(me) || m.ReplyToID != cid(alice)+"/A1" {
		t.Errorf("reply = %+v", m)
	}
	if m := byID["A3"]; m.Kind != messaging.KindImage || m.Text != "vaade" || m.Media == nil || m.Media.SizeBytes != 12345 {
		t.Errorf("image = %+v", m)
	}
	if m := byID["A4"]; m.Kind != messaging.KindVoice || m.Media.DurationSeconds != 7 {
		t.Errorf("voice = %+v", m)
	}
	if m := byID["A1"]; m.SenderName != "Alice" || m.Timestamp != t0.Add(time.Minute) {
		t.Errorf("text = %+v", m)
	}

	ctx := context.Background()
	conv, err := c.msgs.GetConversation(ctx, cid(alice))
	if err != nil {
		t.Fatal(err)
	}
	// Two incoming after my reply (A3, A4); the reply reset the count.
	if conv.Name != "Alice" || conv.Type != messaging.Direct || conv.UnreadCount != 2 {
		t.Errorf("alice conversation = %+v", conv)
	}
	g, err := c.msgs.GetConversation(ctx, cid(team))
	if err != nil || g.Type != messaging.Group {
		t.Errorf("group = %+v, %v", g, err)
	}
	if _, err := c.msgs.GetConversation(ctx, cid(types.StatusBroadcastJID)); !errors.Is(err, messaging.ErrNotFound) {
		t.Error("status broadcast was stored")
	}

	var receipts int
	if err := c.msgs.Reader().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM inbox_arrivals WHERE owner=?", cid(me)).Scan(&receipts); err != nil || receipts != 4 {
		t.Fatalf("incoming receipts = %d, want 4: %v", receipts, err)
	}
	// Reading on the phone clears unread.
	h(&events.Receipt{MessageSource: types.MessageSource{Chat: alice, Sender: me, IsFromMe: true}, Type: types.ReceiptTypeReadSelf})
	if conv, _ := c.msgs.GetConversation(ctx, cid(alice)); conv.UnreadCount != 0 {
		t.Errorf("unread after read receipt = %d", conv.UnreadCount)
	}
}

func TestIngestEditAndRevoke(t *testing.T) {
	c := newTestConnector(t)
	h := c.handleEvent
	h(message(alice, alice, "E1", 1, textMsg("kohtume kell 10")))
	h(message(alice, alice, "E2", 2, textMsg("salajane")))

	h(message(alice, alice, "X1", 3, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("E1")},
		EditedMessage: textMsg("kohtume kell 11"),
	}}))
	h(message(alice, alice, "X2", 4, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("E2")},
	}}))
	// Edit of an unknown message is ignored.
	h(message(alice, alice, "X3", 5, &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("nope")}, EditedMessage: textMsg("x"),
	}}))

	// Reactions: replaced by the next one, taken back with an empty one.
	react := func(target, emoji string) *waE2E.Message {
		return &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Key: &waCommon.MessageKey{ID: proto.String(target)}, Text: proto.String(emoji)}}
	}
	h(message(alice, alice, "R1", 6, react("E1", "👍")))
	h(message(alice, alice, "R2", 7, react("E1", "❤️")))
	h(message(alice, alice, "R3", 8, react("nope", "👍")))

	ms := messages(t, c, cid(alice))
	if len(ms) != 2 {
		t.Fatalf("%d messages, want 2 (protocol messages and reactions are not stored as messages)", len(ms))
	}
	if r := ms[1].Reactions; len(r) != 1 || r[0].Emoji != "❤️" || r[0].SenderID != cid(alice) {
		t.Errorf("reactions = %+v", r)
	}
	if ms[1].Text != "kohtume kell 11" || !ms[1].Edited {
		t.Errorf("edited = %+v", ms[1])
	}
	if !ms[0].Deleted || ms[0].Text != "" {
		t.Errorf("revoked = %+v", ms[0])
	}
}

// web is a history-sync message.
func web(chat types.JID, id string, fromMe bool, minute int, text string) *waHistorySync.HistorySyncMsg {
	return &waHistorySync.HistorySyncMsg{Message: &waWeb.WebMessageInfo{
		Key:              &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), FromMe: proto.Bool(fromMe), ID: proto.String(id)},
		MessageTimestamp: proto.Uint64(uint64(t0.Add(time.Duration(minute) * time.Minute).Unix())),
		Message:          textMsg(text),
	}}
}

// withReaction adds a reaction by who (or the user) to a history message.
func withReaction(m *waHistorySync.HistorySyncMsg, chat types.JID, fromMe bool, emoji string) *waHistorySync.HistorySyncMsg {
	m.Message.Reactions = append(m.Message.Reactions, &waWeb.Reaction{
		Key: &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), FromMe: proto.Bool(fromMe), ID: proto.String("react-" + m.Message.GetKey().GetID())}, Text: proto.String(emoji)})
	return m
}

func TestIngestHistorySyncAndNames(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	c.handleEvent(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_INITIAL_BOOTSTRAP.Enum(),
		Progress: proto.Uint32(40),
		Conversations: []*waHistorySync.Conversation{
			{ID: proto.String(carol.String()), UnreadCount: proto.Uint32(1), Messages: []*waHistorySync.HistorySyncMsg{
				web(carol, "H1", false, 1, "vana sõnum"), withReaction(web(carol, "H2", true, 2, "vastus"), carol, false, "😂"),
			}},
			{ID: proto.String(types.StatusBroadcastJID.String()), Messages: []*waHistorySync.HistorySyncMsg{web(types.StatusBroadcastJID, "S", false, 1, "x")}},
		},
		Pushnames: []*waHistorySync.Pushname{{ID: proto.String(carol.String()), Pushname: proto.String("Carol P")}},
	}})

	conv, err := c.msgs.GetConversation(ctx, cid(carol))
	if err != nil {
		t.Fatal(err)
	}
	if conv.Name != "Carol P" || conv.UnreadCount != 1 {
		t.Errorf("history conversation = %+v", conv)
	}
	ms := messages(t, c, cid(carol))
	if len(ms) != 2 || !ms[0].FromMe || ms[0].SenderID != cid(me) {
		t.Fatalf("history messages = %+v", ms)
	}
	if r := ms[0].Reactions; len(r) != 1 || r[0].Emoji != "😂" || r[0].SenderID != cid(carol) || r[0].FromMe {
		t.Errorf("history reactions = %+v", r)
	}
	if _, sy := c.Snapshot(); sy.Chunks != 1 || sy.Messages != 2 || sy.Conversations != 1 || sy.Progress != 40 {
		t.Errorf("sync stats = %+v", sy)
	}

	// Address-book name wins over push name and is not overwritten by it.
	c.handleEvent(&events.Contact{JID: carol, Action: &waSyncAction.ContactAction{FullName: proto.String("Carol Demo")}})
	c.handleEvent(&events.PushName{JID: carol, NewPushName: "carolyn"})
	if conv, _ := c.msgs.GetConversation(ctx, cid(carol)); conv.Name != "Carol Demo" {
		t.Errorf("name = %q, want contact name", conv.Name)
	}

	// Group name and members.
	c.handleEvent(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: team, GroupName: types.GroupName{Name: "Tiim"},
		Participants: []types.GroupParticipant{{JID: alice, IsAdmin: true}, {JID: bob}}}})
	c.handleEvent(&events.GroupInfo{JID: team, Name: &types.GroupName{Name: "Tiim 2026"}})
	g, _ := c.msgs.GetConversation(ctx, cid(team))
	ps, _ := c.msgs.Participants(ctx, cid(team))
	if g.Name != "Tiim 2026" || len(ps) != 2 {
		t.Errorf("group = %+v, participants = %+v", g, ps)
	}

	// Sync stats survive a restart via the store.
	c2 := New()
	c2.msgs = c.msgs
	c2.loadSyncStats(ctx)
	if _, sy := c2.Snapshot(); sy.Messages != 2 {
		t.Errorf("reloaded sync stats = %+v", sy)
	}
}

func TestHistoryChats(t *testing.T) {
	ctx := context.Background()
	c := newTestConnector(t)
	c.client.Store.LIDs = c.sessions.LIDMap
	migrated := types.NewJID("12025550168", types.DefaultUserServer)
	lid := types.NewJID("277330417164328", types.HiddenUserServer)
	if err := c.client.Store.LIDs.PutLIDMapping(ctx, lid, migrated); err != nil {
		t.Fatal(err)
	}
	group := types.NewJID("120363409099485513", types.GroupServer)
	for _, tc := range []struct {
		chat types.JID
		want []types.JID
	}{
		{migrated, []types.JID{lid, migrated}},
		{types.NewJID("37129518603", types.DefaultUserServer), []types.JID{types.NewJID("37129518603", types.DefaultUserServer)}},
		{group, []types.JID{group}},
	} {
		if got := c.historyChats(ctx, tc.chat); !slices.Equal(got, tc.want) {
			t.Errorf("historyChats(%s) = %v, want %v", tc.chat, got, tc.want)
		}
	}
}

func TestOnDemandHistory(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	c.handleEvent(&events.HistorySync{Data: &waHistorySync.HistorySync{
		SyncType: waHistorySync.HistorySync_FULL.Enum(), Progress: proto.Uint32(100),
		Conversations: []*waHistorySync.Conversation{{ID: proto.String(carol.String()), UnreadCount: proto.Uint32(2), Archived: proto.Bool(true),
			Messages: []*waHistorySync.HistorySyncMsg{web(carol, "H2", false, 20, "uuem")}}},
	}})

	// A disconnected client cannot ask the phone.
	if _, err := c.backfill(ctx, cid(carol)); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("backfill while disconnected: err = %v", err)
	}

	// The phone's answer adds older messages, wakes the waiting request and
	// leaves the chat's current state alone.
	onDemand := func(convs ...*waHistorySync.Conversation) {
		c.handleEvent(&events.HistorySync{Data: &waHistorySync.HistorySync{SyncType: waHistorySync.HistorySync_ON_DEMAND.Enum(), Conversations: convs}})
	}
	answered := c.awaitOnDemand(carol)
	// A late answer for another chat is not this request's answer.
	onDemand(&waHistorySync.Conversation{ID: proto.String(bob.String())})
	select {
	case a := <-answered:
		t.Errorf("an answer for another chat woke the request: %v", a)
	default:
	}
	onDemand(&waHistorySync.Conversation{ID: proto.String(carol.String()),
		Messages: []*waHistorySync.HistorySyncMsg{web(carol, "H1", true, 10, "vanem")}})
	select {
	case a := <-answered:
		if a != answerNamed {
			t.Errorf("answer = %v, want named", a)
		}
	default:
		t.Error("ON_DEMAND chunk did not wake the waiting request")
	}
	// An answer naming no chat wakes the request, but only as empty.
	answered = c.awaitOnDemand(carol)
	onDemand()
	if a := <-answered; a != answerEmpty {
		t.Errorf("empty answer = %v, want empty", a)
	}
	c.stopAwaiting()
	conv, _ := c.msgs.GetConversation(ctx, cid(carol))
	if conv.UnreadCount != 2 || !conv.Archived {
		t.Errorf("conversation after on-demand chunk = %+v, want unread and archived kept", conv)
	}
	if oldest, err := c.msgs.OldestMessage(ctx, cid(carol)); err != nil || messaging.NativeID(oldest.ID) != "H1" {
		t.Errorf("oldest = %+v, %v", oldest, err)
	}

	// A chat without messages has nothing to ask before: complete at once.
	c.handleEvent(&events.Connected{})
	empty := cid(bob)
	if err := c.msgs.Batch(ctx, func(b *messaging.Batch) error {
		return b.EnsureConversation(ctx, messaging.Conversation{ID: empty, Type: messaging.Direct}, messaging.RankChat)
	}); err != nil {
		t.Fatal(err)
	}
	if n, err := c.backfill(ctx, empty); n != 0 || err != nil {
		t.Errorf("empty chat backfill = %d, %v", n, err)
	}
	if done, _ := c.msgs.Meta(ctx, metaHistoryDone+empty); done == "" {
		t.Error("empty chat not marked complete")
	}
}

func TestHealthStates(t *testing.T) {
	c := New()
	if h := c.Health(context.Background()); h.Status != connector.StatusDown || !strings.Contains(h.Detail, "link") {
		t.Errorf("unlinked health = %+v", h)
	}
	c = newTestConnector(t)
	if h := c.Health(context.Background()); h.Status != connector.StatusDegraded {
		t.Errorf("linked, not connected = %+v", h)
	}
	c.handleEvent(&events.Connected{})
	if h := c.Health(context.Background()); h.Status != connector.StatusOK {
		t.Errorf("connected = %+v", h)
	}
	c.handleEvent(&events.LoggedOut{})
	if h := c.Health(context.Background()); h.Status != connector.StatusDown {
		t.Errorf("logged out = %+v", h)
	}
}

// TestNetwork exercises what the inbox tools reach of WhatsApp (reading a
// conversation, the account status) and the index they search, against a
// seeded index.
func TestNetwork(t *testing.T) {
	c := newTestConnector(t)
	for i, s := range []string{"Tere! Kas homme sobib?", "Lähme kohvikusse", "Kohvik on kinni"} {
		c.handleEvent(message(alice, alice, "A"+string(rune('0'+i)), i, textMsg(s)))
	}
	c.handleEvent(message(team, bob, "G1", 10, textMsg("Uus kohvik avati")))
	c.handleEvent(&events.JoinedGroup{GroupInfo: types.GroupInfo{JID: team, GroupName: types.GroupName{Name: "Tiim"}, Participants: []types.GroupParticipant{{JID: bob}}}})
	c.handleEvent(&events.Connected{})

	ctx := context.Background()
	n, ok := messaging.Networks.Lookup(ID)
	if !ok {
		t.Fatal("not registered for the inbox tools")
	}

	lc, err := c.msgs.ListConversations(ctx, messaging.ConversationQuery{Networks: []string{ID}})
	if err != nil || len(lc) != 2 || lc[0].ID != cid(team) || lc[1].Name != "Alice" || lc[1].UnreadCount != 3 {
		t.Fatalf("conversations = %+v %v", lc, err)
	}

	gm, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: cid(alice)})
	if err != nil || len(gm.Messages) != 3 || gm.Messages[0].Text != "Kohvik on kinni" || gm.Conversation.ResourceURI == "" || gm.Participants != nil {
		t.Fatalf("messages = %+v %v", gm, err)
	}
	if _, err := n.Messages(ctx, messaging.MessagesRequest{ConversationID: "whatsapp:nobody@s.whatsapp.net"}); err == nil {
		t.Error("unknown conversation accepted")
	}
	if gm, err = n.Messages(ctx, messaging.MessagesRequest{ConversationID: cid(team)}); err != nil || gm.Conversation.Name != "Tiim" || len(gm.Messages) != 1 || len(gm.Participants) != 1 {
		t.Errorf("group = %+v %v", gm, err)
	}

	hits, _, err := c.msgs.Search(ctx, messaging.SearchQuery{Conversations: messaging.ConversationFilter{Networks: []string{ID}}, Query: "kohvik"})
	if err != nil || len(hits) != 3 {
		t.Fatalf("search = %+v %v", hits, err)
	}

	_, cur, _, err := c.msgs.Updates(ctx, messaging.UpdatesQuery{Conversations: messaging.ConversationFilter{Networks: []string{ID}}})
	if err != nil || cur == "" {
		t.Fatalf("first updates call = %q %v", cur, err)
	}
	c.handleEvent(message(alice, alice, "A9", 20, textMsg("Uus sõnum")))
	up, _, more, err := c.msgs.Updates(ctx, messaging.UpdatesQuery{Conversations: messaging.ConversationFilter{Networks: []string{ID}}, Cursor: cur})
	if err != nil || len(up) != 1 || up[0].Text != "Uus sõnum" || more {
		t.Fatalf("updates = %+v %v", up, err)
	}

	as, err := n.Accounts(ctx)
	if err != nil || len(as) != 1 || as[0].State != "ok" || as[0].Index.Messages != 5 || as[0].Index.Conversations != 2 || as[0].Handle != cid(me) || as[0].ID != ID {
		t.Fatalf("accounts = %+v %v", as, err)
	}
}

func TestNewClientUnpairedDevice(t *testing.T) {
	c := New()
	c.log = slog.New(slog.DiscardHandler)
	if err := c.open(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	defer c.release()
	c.newClient(c.sessions.NewDevice()) // must not panic before pairing
	if h := c.Health(context.Background()); h.Status != connector.StatusDown {
		t.Errorf("unpaired health = %+v", h)
	}
	c.handleEvent(&events.PairSuccess{ID: types.JID{User: me.User, Server: me.Server, Device: 3}})
	if h := c.Health(context.Background()); h.Status != connector.StatusDegraded {
		t.Errorf("paired, not connected health = %+v", h)
	}
}

func TestPhoneNumberFallbackName(t *testing.T) {
	c := newTestConnector(t)
	stranger := types.NewJID("12025550165", types.DefaultUserServer)
	m := message(stranger, stranger, "Z1", 1, textMsg("hi"))
	m.Info.PushName = ""
	c.handleEvent(m)
	conv, err := c.msgs.GetConversation(context.Background(), cid(stranger))
	if err != nil || conv.Name != "+12025550165" {
		t.Fatalf("fallback conversation name = %q, %v", conv.Name, err)
	}
	if ms := messages(t, c, cid(stranger)); ms[0].SenderName != "+12025550165" {
		t.Errorf("fallback sender name = %q", ms[0].SenderName)
	}
	if addressName("whatsapp:123@lid") != "" || addressName("whatsapp:1@g.us") != "" {
		t.Error("LID and group IDs must not get a phone-number name")
	}
}

func TestSendIDsAndOffline(t *testing.T) {
	c := newTestConnector(t)
	a, b := messageIDFor(c.client, "retry-key"), messageIDFor(c.client, "retry-key")
	if a != b || !strings.HasPrefix(a, "3EB0") || len(a) != 22 {
		t.Errorf("idempotent IDs %q, %q", a, b)
	}
	if r1, r2 := messageIDFor(c.client, ""), messageIDFor(c.client, ""); r1 == r2 {
		t.Error("random IDs repeat")
	}
	// The test client never connects.
	_, err := c.sendMessage(context.Background(), messaging.SendRequest{Conversation: messaging.Conversation{ID: cid(alice)}, Text: "hi"})
	if err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("offline send err = %v", err)
	}
	if got := c.write.SelfConversationID(); got != cid(me) {
		t.Errorf("self conversation = %q", got)
	}
}

func TestMediaRef(t *testing.T) {
	m := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{DirectPath: proto.String("/v/t62"), MediaKey: []byte("k"), JPEGThumbnail: []byte("thumb"),
		ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("q")}}}
	var ref waE2E.Message
	if err := proto.Unmarshal(mediaRef(m), &ref); err != nil {
		t.Fatal(err)
	}
	if x := ref.GetImageMessage(); x.GetDirectPath() != "/v/t62" || string(x.GetMediaKey()) != "k" || x.JPEGThumbnail != nil || x.ContextInfo != nil {
		t.Errorf("ref = %v", &ref)
	}
	if m.GetImageMessage().JPEGThumbnail == nil {
		t.Error("mediaRef changed the message")
	}
	if mediaRef(&waE2E.Message{Conversation: proto.String("hi")}) != nil {
		t.Error("text message has a media ref")
	}
}

func TestMessageIDFromKey(t *testing.T) {
	// A retried send must derive the same ID, or WhatsApp sends it twice.
	if got := messageIDFor(nil, "k1"); got != "3EB07628144CD89ADD991C" {
		t.Errorf("messageIDFor = %s", got)
	}
}
